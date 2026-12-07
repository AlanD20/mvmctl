package env

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestApplyCapturedImageBuilderRemoval(t *testing.T) {
	const (
		imageID     = "captured-base"
		builderData = "configured builder rootfs"
	)
	for _, name := range []string{
		"capture and reapply", "failed capture", "live policy", "transitive live policy",
		"other import predecessor", "interrupted cleanup",
	} {
		t.Run(name, func(t *testing.T) {
			spec := `version: "1"
vm:
  builder:
    name: builder
  consumer:
    image: "@image_import:base"
    depends_on: ["@image_import:base"]
`
			declarations := `"@vm:builder"`
			if name == "other import predecessor" {
				spec += `  helper:
    depends_on: ["@vm:builder"]
`
				declarations += `, "@vm:helper"`
			}
			spec += fmt.Sprintf(`image_import:
  base:
    source: "@vm:builder"
    depends_on: [%s]
    removes: [%s]
`, declarations, declarations)
			if name == "live policy" || name == "transitive live policy" {
				policyDependency := "@vm:builder"
				if name == "transitive live policy" {
					spec += `ready:
  reuse-verified:
    target: "@vm:builder"
    cmd: "true"
    depends_on: ["@vm:consumer"]
`
					policyDependency = "@ready:reuse-verified"
				}
				spec += fmt.Sprintf(`traffic_policy:
  access:
    source_vm: "@vm:builder"
    destination_host: true
    protocol: tcp
    port: "5432"
    depends_on: [%q]
`, policyDependency)
			}
			path := writeApplySpec(t, spec)
			t.Cleanup(func() { cleanupState(t, path) })

			assets := t.TempDir()
			imagePath := filepath.Join(assets, "base.img")
			stateDir := infra.GetWorkflowsStateDirByID(crypto.WorkflowID(path))
			backupPath := filepath.Join(stateDir, "state.yaml.backup")
			vms := make(map[string]*model.VMItem)
			var builder, consumer *model.VMItem
			creation := 0
			captureErr := errors.New("builder capture failed")
			op := &testutil.MockOperation{}
			op.VMGetFunc = func(_ context.Context, in inputs.VMInput) (*model.VMItem, error) {
				if in.ExactID != "" {
					return vms[string(in.ExactID)], nil
				}
				for _, item := range vms {
					if len(in.Identifiers) == 1 && (item.Name == in.Identifiers[0] || item.ID == in.Identifiers[0]) {
						return item, nil
					}
				}
				return nil, nil
			}
			op.VMCreateFunc = func(_ context.Context, in inputs.VMCreateInput, _ event.OnProgressCallback) ([]*model.VMItem, error) {
				creation++
				id := fmt.Sprintf("%032x", creation)
				item := &model.VMItem{ID: id, Name: in.Name, RootfsPath: filepath.Join(assets, id)}
				body := []byte(builderData)
				if in.Name == "consumer" {
					if string(in.ExactImageID) != imageID {
						return nil, fmt.Errorf("consumer did not select the captured image")
					}
					var err error
					body, err = os.ReadFile(imagePath)
					if err != nil {
						return nil, err
					}
					consumer = item
				} else if in.Name == "builder" {
					if builder != nil {
						body = []byte("replacement builder rootfs")
					}
					builder = item
				}
				if err := os.WriteFile(item.RootfsPath, body, 0600); err != nil {
					return nil, err
				}
				vms[id] = item
				return []*model.VMItem{item}, nil
			}
			op.ImageImportWithResultFunc = func(_ context.Context, in inputs.ImageImportInput, _ event.OnProgressCallback) (*results.ImageImportResult, error) {
				if name == "failed capture" {
					return nil, captureErr
				}
				source := vms[string(in.ExactSourceVMID)]
				if source == nil {
					return nil, fmt.Errorf("capture source is unavailable")
				}
				body, err := os.ReadFile(source.RootfsPath)
				if err != nil {
					return nil, err
				}
				if err := os.WriteFile(imagePath, body, 0600); err != nil {
					return nil, err
				}
				return &results.ImageImportResult{
					Image:   &model.ImageItem{ID: imageID, Path: imagePath},
					Created: true,
				}, nil
			}
			op.ImageGetFunc = func(_ context.Context, in inputs.ImageInput) (*model.ImageItem, error) {
				if string(in.ExactID) != imageID {
					return nil, nil
				}
				if _, err := os.Stat(imagePath); err != nil {
					return nil, err
				}
				return &model.ImageItem{ID: imageID, Path: imagePath}, nil
			}
			op.VMToHostTrafficPolicyEnsureFunc = func(context.Context, inputs.VMToHostTrafficPolicyCreateInput,
				inputs.EnvironmentPolicyOwnershipInput) (*results.EnvironmentPolicyReceipt, error) {
				return &results.EnvironmentPolicyReceipt{
					PolicyID:    "host-access",
					Incarnation: "current",
					WasCreated:  true,
				}, nil
			}
			op.ExecReadyFunc = func(context.Context, inputs.ReadyInput) (*results.ExecResult, error) {
				return &results.ExecResult{}, nil
			}
			interruptCleanup := name == "interrupted cleanup"
			op.VMRemoveFunc = func(_ context.Context, in inputs.VMInput) *errs.BatchResult {
				id := string(in.ExactID)
				if item := vms[id]; item != nil {
					assert.NoError(t, os.Remove(item.RootfsPath))
					delete(vms, id)
				}
				if interruptCleanup {
					interruptCleanup = false
					assert.NoError(t, os.Remove(backupPath))
					assert.NoError(t, os.Mkdir(backupPath, 0700))
				}
				return &errs.BatchResult{Items: []errs.OperationResult{{Status: "success"}}}
			}

			err := Apply(t.Context(), op, path, nil, nil)
			require.NotNil(t, builder)
			switch name {
			case "failed capture":
				assert.ErrorIs(t, err, captureErr)
				assert.Contains(t, vms, builder.ID, "the failed capture leaves the source available")
				saved := readStateFile(t, path)
				require.Len(t, saved.Resources, 1)
				assert.Equal(t, builder.ID, saved.Resources[0].State.Output.GetString("vm_id"))
				return
			case "live policy", "transitive live policy":
				assert.ErrorContains(t, err, "cannot remove vm:builder while dependent traffic_policy:access remains")
				assert.Contains(t, vms, builder.ID)
				return
			case "other import predecessor":
				assert.ErrorContains(t, err, "cannot remove vm:helper while dependent image_import:base remains")
				assert.Contains(t, vms, builder.ID)
				return
			case "interrupted cleanup":
				assert.ErrorContains(t, err, "backup state file")
				require.NoError(t, os.Remove(backupPath))
				assert.NotContains(t, vms, builder.ID, "the exact removal effect already occurred")
				replacement := &model.VMItem{ID: "replacement-id", Name: builder.Name}
				vms[replacement.ID] = replacement
				assert.ErrorContains(t, Apply(t.Context(), op, path, nil, nil), "refusing replacement")
				require.NoError(t, Destroy(t.Context(), op, path, nil))
				assert.Contains(t, vms, replacement.ID, "cleanup retries only the saved identity")
				body, err := os.ReadFile(imagePath)
				require.NoError(t, err)
				assert.Equal(t, builderData, string(body))
				return
			}

			require.NoError(t, err)
			require.NotNil(t, consumer)
			firstConsumer := consumer.ID
			for i := range 2 {
				assert.NotContains(t, vms, builder.ID)
				assert.Contains(t, vms, firstConsumer)
				body, err := os.ReadFile(consumer.RootfsPath)
				require.NoError(t, err)
				assert.Equal(t, builderData, string(body))
				saved := readStateFile(t, path)
				outputs := make(map[string]model.ResourceMap)
				for _, res := range saved.Resources {
					outputs[res.Name] = res.State.Output
				}
				assert.Len(t, outputs, 2)
				assert.Equal(t, imageID, outputs["image_import:base"].GetString("image_id"))
				assert.Equal(t, firstConsumer, outputs["vm:consumer"].GetString("vm_id"))
				if i == 0 {
					require.NoError(t, Apply(t.Context(), op, path, nil, nil))
				}
			}
			body, err := os.ReadFile(imagePath)
			require.NoError(t, err)
			assert.Equal(t, builderData, string(body))
		})
	}
}
