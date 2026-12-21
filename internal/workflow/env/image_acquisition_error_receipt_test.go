package env

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
)

func TestImageAcquisitionErrorPreservesReceipt(t *testing.T) {
	// Rationale: a post-publication failure must not erase the identity needed for recovery.
	// This owns workflow persistence; it does not prove the API's publication transaction.
	for _, kind := range []string{"pull", "import"} {
		for _, created := range []bool{false, true} {
			name := kind + "/reused"
			if created {
				name = kind + "/created"
			}
			t.Run(name, func(t *testing.T) {
				acquisitionErr := errors.New("post-publication effect failed")
				persistenceErr := errors.New("state write failed")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				op := &testutil.MockOperation{}
				op.ImageGetFunc = func(context.Context, inputs.ImageInput) (*model.ImageItem, error) { return nil, nil }
				op.ImagePullWithResultFunc = func(context.Context, inputs.ImagePullInput, event.OnProgressCallback) (*results.ImagePullResult, error) {
					cancel()
					return &results.ImagePullResult{
						Image:   &model.ImageItem{ID: "published-image"},
						Created: created,
					}, acquisitionErr
				}
				op.ImageImportWithResultFunc = func(context.Context, inputs.ImageImportInput, event.OnProgressCallback) (*results.ImageImportResult, error) {
					cancel()
					return &results.ImageImportResult{
						Image:   &model.ImageItem{ID: "published-image"},
						Created: created,
					}, acquisitionErr
				}
				var step workflow.Step = NewImageStep(op, "base", inputs.ImagePullInput{Type: "alpine"})
				if kind == "import" {
					step = NewImageImportStep(op, "base", inputs.ImageImportInput{Name: "base", Source: "/image.raw"})
				}
				var persisted model.ResourceState
				write := func(writeCtx context.Context, saved model.ResourceState) error {
					require.NoError(
						t,
						writeCtx.Err(),
						"committed receipt persistence must survive acquisition cancellation",
					)
					persisted = saved
					if created {
						return persistenceErr
					}
					return nil
				}
				err := step.Apply(ctx, workflow.NewSharedState(), model.ResourceState{}, write, func(event.Progress) {})
				assert.ErrorIs(t, err, acquisitionErr)
				if created {
					assert.ErrorIs(t, err, persistenceErr)
				}
				assert.Equal(t, "published-image", persisted.Output.GetString("image_id"))
				assert.Equal(t, created, persisted.Meta.WasCreated)
				assert.Equal(t, "published-image", step.StateData().Output.GetString("image_id"))
			})
		}
	}
}

func TestImageDefaultReplayUsesTheSavedImage(t *testing.T) {
	// Rationale: ownership survives failed selection, while a completed workflow
	// must leave a later operator default alone.
	for name, tc := range map[string]struct {
		isImport       bool
		created        bool
		cancel         bool
		inherited      bool
		failCompletion bool
	}{
		"pull_created_write_failure":   {created: true},
		"pull_existing_canceled":       {cancel: true},
		"import_created_canceled":      {isImport: true, created: true, cancel: true},
		"import_reused_write_failure":  {isImport: true},
		"pull_inherited_write_failure": {created: true, inherited: true},
		"import_inherited_failure":     {isImport: true, created: true, inherited: true},
		"import_completion_write_lost": {isImport: true, created: true, failCompletion: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := testutil.NewInMemoryDB(t)
			repo := image.NewRepository(db)
			op := &api.Operation{Repos: api.Repos{Image: repo}, AuditLog: &logging.AuditLog{}}
			target := &model.ImageItem{
				ID: "selected-image", Name: "selected", Type: "alpine", IsPresent: true,
			}
			previous := &model.ImageItem{
				ID: "operator-image", Name: target.ID, Type: "operator", IsPresent: true, IsDefault: true,
			}
			require.NoError(t, repo.Upsert(ctx, previous))
			if !tc.created {
				require.NoError(t, repo.Upsert(ctx, target))
			}
			rejectSelection := func() {
				t.Helper()
				_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_workflow_default
					BEFORE UPDATE OF is_default ON images WHEN NEW.is_default = 1
					BEGIN SELECT RAISE(ABORT, 'default write rejected'); END`)
				require.NoError(t, err)
			}
			if !tc.cancel && !tc.failCompletion {
				rejectSelection()
			}
			mock := &testutil.MockImageAPI{ImageGetFunc: op.ImageGet, ImageSetDefaultFunc: op.ImageSetDefault}
			originalUnavailable := false
			acquisitionErr := errors.New("acquisition could not transfer the existing default")
			acquire := func(ctx context.Context, setDefault bool) error {
				require.False(t, setDefault, "acquisition must defer the workflow's explicit default")
				if originalUnavailable {
					return errors.New("original image source is no longer available")
				}
				if tc.created {
					if err := repo.Upsert(ctx, target); err != nil {
						return err
					}
				}
				if tc.inherited {
					return acquisitionErr
				}
				return nil
			}
			mock.ImagePullWithResultFunc = func(
				ctx context.Context,
				in inputs.ImagePullInput,
				_ event.OnProgressCallback,
			) (*results.ImagePullResult, error) {
				err := acquire(ctx, in.SetDefault)
				return &results.ImagePullResult{
					Image: target, Created: tc.created, DefaultPending: tc.inherited,
				}, err
			}
			mock.ImageImportWithResultFunc = func(
				ctx context.Context,
				in inputs.ImageImportInput,
				_ event.OnProgressCallback,
			) (*results.ImageImportResult, error) {
				err := acquire(ctx, in.SetDefault)
				return &results.ImageImportResult{
					Image: target, Created: tc.created, DefaultPending: tc.inherited,
				}, err
			}
			newStep := func() workflow.Step {
				if tc.isImport {
					return NewImageImportStep(mock, "base", inputs.ImageImportInput{
						Name: "base", Source: "/original.raw", SetDefault: !tc.inherited,
					})
				}
				return NewImageStep(mock, "base", inputs.ImagePullInput{Type: target.Type, SetDefault: !tc.inherited})
			}
			checkDefault := func(wantID string) {
				t.Helper()
				item, err := repo.GetDefault(ctx)
				require.NoError(t, err)
				require.NotNil(t, item)
				assert.Equal(t, wantID, item.ID)
			}

			applyCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var saved model.ResourceState
			cancelAfterReceipt := tc.cancel
			failCompletion := tc.failCompletion
			completionErr := errors.New("image default completion state could not be written")
			write := func(ctx context.Context, state model.ResourceState) error {
				require.NoError(t, ctx.Err())
				if failCompletion && !state.Output.GetBool("default_pending") {
					failCompletion = false
					return completionErr
				}
				saved = state
				if cancelAfterReceipt {
					cancelAfterReceipt = false
					cancel()
				}
				return nil
			}
			progress := func(event.Progress) {}

			err := newStep().Apply(applyCtx, workflow.NewSharedState(), model.ResourceState{}, write, progress)
			switch {
			case tc.failCompletion:
				require.ErrorIs(t, err, completionErr)
			case tc.cancel:
				require.ErrorIs(t, err, context.Canceled)
			case tc.inherited:
				require.ErrorIs(t, err, acquisitionErr)
			default:
				require.ErrorContains(t, err, "default write rejected")
			}
			if tc.failCompletion {
				checkDefault(target.ID)
			} else {
				checkDefault(previous.ID)
			}
			assert.Equal(t, target.ID, saved.Output.GetString("image_id"))
			assert.Equal(t, tc.created, saved.Meta.WasCreated)
			assert.True(t, saved.Output.GetBool("default_pending"))

			originalUnavailable = true
			// A pull by the original selector now finds a different image.
			require.NoError(t, repo.Upsert(ctx, &model.ImageItem{
				ID: "newer-image", Name: target.Type, Type: target.Type,
				IsPresent: true, CreatedAt: "2099-01-01",
			}))
			if tc.failCompletion {
				// Retry can prove that the selected image already became the default.
				rejectSelection()
			} else if !tc.cancel {
				_, err := db.ExecContext(ctx, "DROP TRIGGER reject_workflow_default")
				require.NoError(t, err)
			}
			require.NoError(t, newStep().Apply(ctx, workflow.NewSharedState(), saved, write, progress))
			if tc.failCompletion {
				_, err := db.ExecContext(ctx, "DROP TRIGGER reject_workflow_default")
				require.NoError(t, err)
			}
			checkDefault(target.ID)
			assert.Equal(t, target.ID, saved.Output.GetString("image_id"))
			assert.Equal(t, tc.created, saved.Meta.WasCreated)
			assert.False(t, saved.Output.GetBool("default_pending"))

			require.NoError(t, repo.SetDefault(ctx, previous.ID))
			require.NoError(t, newStep().Apply(ctx, workflow.NewSharedState(), saved, write, progress))
			checkDefault(previous.ID)
			assert.Equal(t, target.ID, saved.Output.GetString("image_id"))
			assert.Equal(t, tc.created, saved.Meta.WasCreated)
		})
	}
}
