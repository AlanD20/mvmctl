package jailer

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

func TestVMLabelUpdateWireRequiresExplicitRevision(t *testing.T) {
	tests := map[string]struct {
		field string
		valid bool
	}{
		"enrollment": {field: `,"expected_revision":0`, valid: true},
		"null":       {field: `,"expected_revision":null`},
		"missing":    {},
		"wrong type": {field: `,"expected_revision":"0"`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			body := json.RawMessage(`{"vm_id":"` + testVMID + `","cache_root":"cache","labels":{}` + tc.field + "}")
			var encoded bytes.Buffer
			require.NoError(t, privilegedwire.EncodeRequest(t.Context(), &encoded, VMLabelUpdateAction, body, 0))

			request, err := privilegedwire.DecodeRequest[VMLabelUpdateRequest](
				t.Context(), &encoded, VMLabelUpdateAction, 0,
			)

			if !tc.valid {
				domainErr := errs.AsDomainError(err)
				require.NotNil(t, domainErr)
				assert.Equal(t, errs.CodeValidationFailed, domainErr.Code)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testVMID, request.Body.VMID)
			assert.Equal(t, "cache", request.Body.CacheRoot)
			assert.Zero(t, request.Body.ExpectedRevision)
			assert.NotNil(t, request.Body.Labels)
			assert.Empty(t, request.Body.Labels)
			assert.Zero(t, request.PayloadLength)
		})
	}
}

func TestExecPolicyApplyWireRequiresExplicitCreationStatus(t *testing.T) {
	const policy = `"policy":{"id":"policy-id","owner_uid":1000,"source":{"vm_id":"source"},` +
		`"destination":{"vm_id":"destination"},"target_user":"alice","claim_id":"","incarnation":"incarnation"}`
	tests := map[string]struct {
		field   string
		created bool
		valid   bool
	}{
		"created":    {field: `,"was_created":true`, created: true, valid: true},
		"reused":     {field: `,"was_created":false`, valid: true},
		"null":       {field: `,"was_created":null`},
		"missing":    {},
		"wrong type": {field: `,"was_created":0`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			body := json.RawMessage("{" + policy + tc.field + "}")
			encoded := encodeTrustedReleaseClientSuccess(t, VMExecPolicyApplyAction, body)

			response, err := privilegedwire.DecodeResponse[VMExecPolicyApplyResult](
				t.Context(), bytes.NewReader(encoded), VMExecPolicyApplyAction,
			)

			if !tc.valid {
				domainErr := errs.AsDomainError(err)
				require.NotNil(t, domainErr)
				assert.Equal(t, errs.CodeValidationFailed, domainErr.Code)
				return
			}
			require.NoError(t, err)
			assert.Nil(t, response.OperationError())
			assert.Equal(t, tc.created, response.Result().WasCreated)
			assert.Equal(t, "policy-id", response.Result().Policy.ID)
		})
	}
}
