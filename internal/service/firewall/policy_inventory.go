package firewall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

const (
	LabelTrafficPolicyListAction = "traffic-policy-label-list"
	VMExecPolicyListAction       = "exec-policy-list"
	maxPolicyInventoryRecords    = 128
)

// PolicyInventoryRequest starts an observation or resumes at a boundary of the same owner view.
type PolicyInventoryRequest struct {
	AfterID string `json:"after_id,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

func (request PolicyInventoryRequest) Validate() error {
	if request.AfterID == "" && request.Digest == "" {
		return nil
	}
	if validateGenerationID(request.AfterID) != nil || validateGenerationID(request.Digest) != nil {
		return errs.New(errs.CodeValidationFailed, "invalid policy inventory continuation")
	}
	return nil
}

type inventoryPolicy interface {
	LabelTrafficPolicy | ExecPolicyIntent
	inventoryID() string
	inventoryOwner() uint32
	inventoryIncarnation() string
	validateInventoryOwner(uint32) error
}

// PolicyInventoryPage carries full, ordered records from one authenticated owner's intent.
type PolicyInventoryPage[T inventoryPolicy] struct {
	Policies []T    `json:"policies"`
	Digest   string `json:"digest"`
	More     bool   `json:"more"`
}

func policyInventoryChanged() error {
	return errs.New(errs.CodePolicyListFailed, "policy inventory changed during observation; retry",
		errs.WithClass(errs.ClassConflict))
}

func invalidPolicyInventoryPage(message string) error {
	return errs.New(errs.CodePolicyListFailed, message)
}

// ReadPolicyInventory returns all records only after every page and the final digest have been verified.
func ReadPolicyInventory[T inventoryPolicy](
	ctx context.Context, ownerUID uint32,
	observe func(context.Context, PolicyInventoryRequest) (PolicyInventoryPage[T], error),
) ([]T, error) {
	if ctx == nil {
		return nil, errs.New(errs.CodeValidationFailed, "policy inventory context is required")
	}
	policies := make([]T, 0)
	digest := sha256.New()
	request := PolicyInventoryRequest{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := observe(ctx, request)
		if err != nil {
			return nil, err
		}
		if validateGenerationID(page.Digest) != nil || page.Policies == nil ||
			len(page.Policies) > maxPolicyInventoryRecords ||
			len(page.Policies) == 0 && (page.More || request.AfterID != "") {
			return nil, invalidPolicyInventoryPage("invalid policy inventory page")
		}
		if request.Digest != "" && page.Digest != request.Digest {
			return nil, policyInventoryChanged()
		}
		previous := request.AfterID
		for _, policy := range page.Policies {
			if err := policy.validateInventoryOwner(ownerUID); err != nil {
				return nil, err
			}
			id := policy.inventoryID()
			if id <= previous {
				return nil, invalidPolicyInventoryPage("policy inventory IDs are not strictly advancing")
			}
			if _, err := hashPolicyInventoryRecord(digest, policy); err != nil {
				return nil, err
			}
			previous = id
		}
		policies = append(policies, page.Policies...)
		if !page.More {
			if hex.EncodeToString(digest.Sum(nil)) != page.Digest {
				return nil, invalidPolicyInventoryPage("policy inventory response is incomplete")
			}
			return policies, nil
		}
		request = PolicyInventoryRequest{AfterID: previous, Digest: page.Digest}
	}
}

func hashPolicyInventoryRecord[T inventoryPolicy](digest io.Writer, policy T) (int, error) {
	encoded, err := json.Marshal(policy)
	if err != nil {
		return 0, errs.WrapMsg(errs.CodePolicyListFailed, "encode policy inventory record", err)
	}
	// Canonical JSON escapes newlines within records, making the record delimiter unambiguous.
	_, _ = digest.Write(encoded)
	_, _ = io.WriteString(digest, "\n")
	return len(encoded), nil
}

func newPolicyInventoryPage[T inventoryPolicy](
	ctx context.Context, action string, request PolicyInventoryRequest, policies []T,
) (PolicyInventoryPage[T], error) {
	var zero PolicyInventoryPage[T]
	digest := sha256.New()
	lengths := make([]int, 0, len(policies))
	for _, policy := range policies {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		length, err := hashPolicyInventoryRecord(digest, policy)
		if err != nil {
			return zero, err
		}
		lengths = append(lengths, length)
	}
	page := PolicyInventoryPage[T]{Policies: []T{}, Digest: hex.EncodeToString(digest.Sum(nil))}
	if request.Digest != "" && page.Digest != request.Digest {
		return zero, policyInventoryChanged()
	}
	if len(policies) == 0 {
		if request.AfterID != "" {
			return zero, invalidPolicyInventoryPage("policy inventory cursor is not a page boundary")
		}
		return page, nil
	}
	var frame bytes.Buffer
	if err := privilegedwire.EncodeSuccess(ctx, &frame, action, page); err != nil {
		return zero, err
	}
	// The empty terminal response includes every envelope byte, including the longer boolean spelling.
	budget := privilegedwire.MaxResponseFrameBytes - frame.Len()
	for start := 0; start < len(policies); {
		end := start
		remaining := budget
		for end < len(policies) && end-start < maxPolicyInventoryRecords {
			size := lengths[end]
			if end > start {
				size++ // Comma between records.
			}
			if size > remaining {
				break
			}
			remaining -= size
			end++
		}
		if end == start {
			return zero, invalidPolicyInventoryPage("a policy cannot fit in a privileged inventory page")
		}
		if start == 0 && request.AfterID == "" || start > 0 && policies[start-1].inventoryID() == request.AfterID {
			page.Policies = policies[start:end]
			page.More = end < len(policies)
			return page, nil
		}
		start = end
	}
	return zero, invalidPolicyInventoryPage("policy inventory cursor is not a page boundary")
}

// requirePolicyInventoryRepresentable checks the worst-case one-record page before opening mutation authority.
func requirePolicyInventoryRepresentable[T inventoryPolicy](ctx context.Context, action string, policy T) error {
	page := PolicyInventoryPage[T]{Policies: []T{policy}, Digest: hex.EncodeToString(make([]byte, sha256.Size))}
	return privilegedwire.EncodeSuccess(ctx, io.Discard, action, page)
}

func (policy LabelTrafficPolicy) inventoryID() string          { return policy.ID }
func (policy LabelTrafficPolicy) inventoryOwner() uint32       { return policy.OwnerUID }
func (policy LabelTrafficPolicy) inventoryIncarnation() string { return policy.Incarnation }

func (policy LabelTrafficPolicy) validateInventoryOwner(ownerUID uint32) error {
	id, err := policy.identity()
	if err != nil {
		return err
	}
	if policy.OwnerUID != ownerUID || policy.ID != id || policy.Incarnation == "" ||
		!validPolicyOwnership(policy.ClaimID, policy.Incarnation) {
		return invalidPolicyInventoryPage("label traffic policy owner or revision is invalid")
	}
	if policy.Source.VMID != "" && policy.Destination.VMID != "" {
		return invalidPolicyInventoryPage("label traffic policy requires a selector")
	}
	for _, endpoint := range []VMPolicyEndpoint{policy.Source, policy.Destination} {
		if err := validateLabelPolicyEndpoint(endpoint, ownerUID); err != nil {
			return err
		}
	}
	return validateGrantBase(id, protocol(policy.Protocol),
		portInterval{first: policy.Ports.First, last: policy.Ports.Last}, make(map[string]struct{}))
}

func (policy ExecPolicyIntent) inventoryID() string          { return policy.ID }
func (policy ExecPolicyIntent) inventoryOwner() uint32       { return policy.OwnerUID }
func (policy ExecPolicyIntent) inventoryIncarnation() string { return policy.Incarnation }

func (policy ExecPolicyIntent) validateInventoryOwner(ownerUID uint32) error {
	if policy.OwnerUID != ownerUID {
		return invalidPolicyInventoryPage("exec policy owner is invalid")
	}
	return policy.validateIdentity()
}

func ownerPolicyInventory[T inventoryPolicy](policies []T, ownerUID uint32) []T {
	owned := make([]T, 0)
	for _, policy := range policies {
		if policy.inventoryOwner() == ownerUID {
			owned = append(owned, policy)
		}
	}
	return sortedCopy(owned, func(policy T) string { return policy.inventoryID() })
}
