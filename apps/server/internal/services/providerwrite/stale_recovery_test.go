package providerwrite

import (
	"context"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

// sendingAttemptUnderJob enters the write fence for an operation owned by a job
// in the given status, then leaves the attempt as an interrupted owner would:
// still sending, last touched before the stale cutoff.
func sendingAttemptUnderJob(t *testing.T, service *Service, operationID, jobStatus string, begin platform.PublishResult, age time.Duration) Input {
	t.Helper()
	jobID := "job-" + operationID
	_, err := service.db.NewInsert().Model(&models.Job{
		ID: jobID, Type: "publish_publication", ScopeID: "post", Payload: `{"publication_id":"post"}`,
		Status: jobStatus, RunAt: time.Now().UTC(),
	}).Exec(t.Context())
	require.NoError(t, err)
	input := providerWriteTestInput(t, operationID)
	input.JobID = jobID
	input.PublicationID, input.RenditionID, input.AuthorizationID = "post", "variant-"+operationID, "auth"
	attempt, err := service.loadOrCreateAttempt(t.Context(), input)
	require.NoError(t, err)
	control := &Control{service: service, attempt: attempt, ctx: t.Context()}
	require.NoError(t, control.Begin(begin))
	if begin.SubmissionState == platform.PublishSubmissionPending {
		require.NoError(t, control.Checkpoint(begin))
	}
	_, err = service.db.NewUpdate().Model((*models.ProviderWriteAttempt)(nil)).
		Set("updated_at = ?", time.Now().UTC().Add(-age)).Where("id = ?", attempt.ID).Exec(t.Context())
	require.NoError(t, err)
	return input
}

func attemptDelivery(t *testing.T, service *Service, input Input) models.ProviderDelivery {
	t.Helper()
	var delivery models.ProviderDelivery
	require.NoError(t, service.db.NewSelect().Model(&delivery).Where("rendition_id = ?", input.RenditionID).Scan(t.Context()))
	return delivery
}

// A send whose result could not be saved leaves its attempt sending after the
// job has already finished. No lease recovery reaches that job, so the sweep
// must still turn the write into an inspectable, never-replayed outcome.
func TestStaleSweepResolvesSendingAttemptOfAFinishedJob(t *testing.T) {
	service := New(newProviderWriteTestDB(t))
	unknown := platform.PublishResult{ProviderState: "create_post", RetrySafety: platform.PublishRetryNever}
	for _, jobStatus := range []string{"failed", "pending", "completed"} {
		sendingAttemptUnderJob(t, service, "stuck-"+jobStatus, jobStatus, unknown, time.Hour)
	}
	fresh := sendingAttemptUnderJob(t, service, "fresh-failed", "failed", unknown, 0)
	live := sendingAttemptUnderJob(t, service, "live-processing", "processing", unknown, time.Hour)
	reconciling := sendingAttemptUnderJob(t, service, "reconciling", "pending", platform.PublishResult{
		SubmissionState: platform.PublishSubmissionPending, ProviderState: "processing",
		ProviderReference: "receipt-1", RetrySafety: platform.PublishRetryReconcileOnly,
	}, time.Hour)
	// The processing job's lease is fresh: the stale lease rule must not apply.
	_, err := service.db.NewUpdate().Model((*models.Job)(nil)).Set("locked_at = ?", time.Now().UTC()).
		Where("id = ?", live.JobID).Exec(t.Context())
	require.NoError(t, err)

	affected, err := service.MarkStaleJobAttempts(t.Context(), time.Now().UTC().Add(-15*time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(3), affected)

	for _, jobStatus := range []string{"failed", "pending", "completed"} {
		attempt := latestProviderWriteAttempt(t, service.db, "stuck-"+jobStatus)
		require.Equal(t, StatusAmbiguous, attempt.Status, jobStatus)
		require.Equal(t, "worker_interrupted", attempt.SafeErrorClass)
		delivery := attemptDelivery(t, service, providerWriteTestInputForRendition(attempt))
		require.Equal(t, DeliveryManualResolution, delivery.State, "an interrupted send asks for a provider check, never a resend")
		require.Equal(t, RecoveryManualResolution, DeliveryRecoveryAction(delivery))
	}
	require.Equal(t, StatusSending, latestProviderWriteAttempt(t, service.db, fresh.OperationID).Status, "a recent write may still be settling")
	require.Equal(t, StatusSending, latestProviderWriteAttempt(t, service.db, live.OperationID).Status, "a live owner keeps its write")
	stillReconciling := latestProviderWriteAttempt(t, service.db, reconciling.OperationID)
	require.Equal(t, StatusSending, stillReconciling.Status, "a pending receipt reconciles through its continuation")
	require.Equal(t, DeliveryProcessing, attemptDelivery(t, service, reconciling).State)

	// The resolved write is never sent again by a repeated job.
	stuck := providerWriteTestInput(t, "stuck-failed")
	stuck.JobID, stuck.PublicationID, stuck.RenditionID, stuck.AuthorizationID = "job-stuck-failed", "post", "variant-stuck-failed", "auth"
	_, err = service.Execute(t.Context(), stuck, func(context.Context, *Control) (platform.PublishResult, error) {
		t.Fatal("an interrupted write must not be replayed")
		return platform.PublishResult{}, nil
	}, nil)
	require.True(t, IsAmbiguous(err))
}

func providerWriteTestInputForRendition(attempt models.ProviderWriteAttempt) Input {
	return Input{RenditionID: attempt.RenditionID}
}
