package queue

import (
	"testing"
	"time"

	"github.com/openpost/backend/internal/deliveryfailure"
	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/publisher"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func seedRetryingDestinations(t *testing.T, db *bun.DB, shownRetryAt time.Time) {
	t.Helper()
	seedTerminalJobPublication(t, db)
	now := time.Now().UTC()
	_, err := db.NewInsert().Model(&models.PublicationSegment{ID: "source-segment", PublicationID: "publication-terminal", CreatedAt: now, UpdatedAt: now}).Exec(t.Context())
	require.NoError(t, err)
	for _, id := range []string{"rendition-a", "rendition-b"} {
		_, err = db.NewInsert().Model(&models.Rendition{
			ID: id, PublicationID: "publication-terminal", SocialAccountID: "account-" + id, TargetKey: id,
			Platform: "bluesky", Profile: "post", Status: models.RenditionStatusFailed,
			ErrorRetryable: true, ErrorRetryAt: shownRetryAt, CreatedAt: now, UpdatedAt: now,
		}).Exec(t.Context())
		require.NoError(t, err)
		_, err = db.NewInsert().Model(&models.RenditionSegment{
			ID: "segment-" + id, RenditionID: id, PublicationSegmentID: "source-segment",
			Status: models.RenditionStatusFailed, ErrorRetryable: true, ErrorRetryAt: shownRetryAt,
			CreatedAt: now, UpdatedAt: now,
		}).Exec(t.Context())
		require.NoError(t, err)
	}
}

func retryableProviderError() error {
	return &publisher.RetryableError{Failure: deliveryfailure.Classify(platform.NewHTTPError(503, nil, []byte(`{}`)))}
}

func shownRetryTimes(t *testing.T, db *bun.DB) map[string]time.Time {
	t.Helper()
	shown := map[string]time.Time{}
	var renditions []models.Rendition
	require.NoError(t, db.NewSelect().Model(&renditions).Scan(t.Context()))
	for _, rendition := range renditions {
		shown[rendition.ID] = rendition.ErrorRetryAt
	}
	var segments []models.RenditionSegment
	require.NoError(t, db.NewSelect().Model(&segments).Scan(t.Context()))
	for _, segment := range segments {
		shown[segment.ID] = segment.ErrorRetryAt
	}
	return shown
}

func TestLostLeaseDoesNotRewriteShownRetryTime(t *testing.T) {
	t.Parallel()
	db := createTestDB(t)
	shownRetryAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	seedRetryingDestinations(t, db, shownRetryAt)
	worker := NewWorker(db, "retry-worker", time.Second, Services{Publisher: publisher.NewService(db, nil), Storage: stubStorage{}})
	job := &models.Job{
		ID: "publish-a", Type: jobregistry.TypePublishPublication, ScopeID: "publication-terminal",
		Payload: `{"publication_id":"publication-terminal","rendition_id":"rendition-a"}`,
		Status:  jobStatusProcessing, LockedBy: worker.workerID, LeaseGeneration: 2, MaxAttempts: 3, RunAt: time.Now().UTC(),
	}
	_, err := db.NewInsert().Model(job).Exec(t.Context())
	require.NoError(t, err)

	// Another worker recovered and re-acquired the job; this attempt's lease is gone.
	stale := *job
	stale.LeaseGeneration = 1
	worker.finishFailedJob(t.Context(), &stale, retryableProviderError())

	for id, retryAt := range shownRetryTimes(t, db) {
		require.True(t, retryAt.Equal(shownRetryAt), "%s retry time changed after the lease was lost", id)
	}
}

// pendingBesideRateLimit is a publication job result the way the publisher
// reports it: destination A waits for its provider receipt while destination
// B was rate limited and sent again.
func pendingBesideRateLimit(t *testing.T) error {
	t.Helper()
	pending := &publisher.RetryableError{RenditionID: "rendition-a", Failure: deliveryfailure.Failure{
		Kind: deliveryfailure.KindProviderProcessing, Code: "provider_submission_pending", Retryable: true, RetryAfter: time.Minute,
	}}
	limited := &publisher.RetryableError{RenditionID: "rendition-b", Failure: deliveryfailure.Classify(&platform.HTTPError{StatusCode: 429})}
	return publisher.JoinPendingWithRetry(pending, limited)
}

func TestRetriedDestinationBesidePendingReceiptReachesItsAttemptLimit(t *testing.T) {
	t.Parallel()
	db := createTestDB(t)
	seedRetryingDestinations(t, db, time.Now().UTC())
	_, err := db.NewUpdate().Model((*models.Rendition)(nil)).Set("status = ?", models.RenditionStatusPublishing).
		Set("error_retryable = false").Where("id = ?", "rendition-a").Exec(t.Context())
	require.NoError(t, err)
	worker := NewWorker(db, "retry-worker", time.Second, Services{Publisher: publisher.NewService(db, nil), Storage: stubStorage{}})
	job := &models.Job{
		ID: "publish-both", Type: jobregistry.TypePublishPublication, ScopeID: "publication-terminal",
		Payload: `{"publication_id":"publication-terminal","rendition_id":"rendition-b"}`,
		Status:  jobStatusProcessing, LockedBy: worker.workerID, LeaseGeneration: 1, MaxAttempts: 3, RunAt: time.Now().UTC(),
	}
	_, err = db.NewInsert().Model(job).Exec(t.Context())
	require.NoError(t, err)

	pass := func(processErr error) models.Job {
		t.Helper()
		worker.finishFailedJob(t.Context(), job, processErr)
		var persisted models.Job
		require.NoError(t, db.NewSelect().Model(&persisted).Where("id = ?", job.ID).Scan(t.Context()))
		// The next execution claims the job again.
		_, err := db.NewUpdate().Model((*models.Job)(nil)).Set("status = ?", jobStatusProcessing).
			Set("locked_by = ?", worker.workerID).Set("lease_generation = lease_generation + 1").Where("id = ?", job.ID).Exec(t.Context())
		require.NoError(t, err)
		require.NoError(t, db.NewSelect().Model(job).Where("id = ?", job.ID).Scan(t.Context()))
		return persisted
	}
	retryable := func(id string) bool {
		var rendition models.Rendition
		require.NoError(t, db.NewSelect().Model(&rendition).Where("id = ?", id).Scan(t.Context()))
		return rendition.ErrorRetryable
	}

	for attempt := 1; attempt <= 3; attempt++ {
		persisted := pass(pendingBesideRateLimit(t))
		require.Equal(t, jobStatusPending, persisted.Status, "the pending receipt keeps the job alive")
		require.Equal(t, attempt, persisted.Attempts, "each pass that retried B spends an attempt")
		require.Equal(t, attempt < 3, retryable("rendition-b"), "B stops retrying once the budget is spent")
	}

	// Later passes only reconcile A's receipt and spend nothing.
	persisted := pass(&publisher.RetryableError{RenditionID: "rendition-a", Failure: deliveryfailure.Failure{
		Code: "provider_submission_pending", Retryable: true, RetryAfter: time.Minute,
	}})
	require.Equal(t, jobStatusPending, persisted.Status)
	require.Equal(t, 3, persisted.Attempts)
	var a models.Rendition
	require.NoError(t, db.NewSelect().Model(&a).Where("id = ?", "rendition-a").Scan(t.Context()))
	require.Equal(t, models.RenditionStatusPublishing, a.Status, "the pending destination is untouched")
}

func TestRetryTimeChangesOnlyTheRetriedDestination(t *testing.T) {
	t.Parallel()
	db := createTestDB(t)
	shownRetryAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	seedRetryingDestinations(t, db, shownRetryAt)
	worker := NewWorker(db, "retry-worker", time.Second, Services{Publisher: publisher.NewService(db, nil), Storage: stubStorage{}})
	job := &models.Job{
		ID: "publish-a", Type: jobregistry.TypePublishPublication, ScopeID: "publication-terminal",
		Payload: `{"publication_id":"publication-terminal","rendition_id":"rendition-a"}`,
		Status:  jobStatusProcessing, LockedBy: worker.workerID, LeaseGeneration: 1, MaxAttempts: 3, RunAt: time.Now().UTC(),
	}
	_, err := db.NewInsert().Model(job).Exec(t.Context())
	require.NoError(t, err)

	worker.finishFailedJob(t.Context(), job, retryableProviderError())

	var persisted models.Job
	require.NoError(t, db.NewSelect().Model(&persisted).Where("id = ?", job.ID).Scan(t.Context()))
	require.Equal(t, jobStatusPending, persisted.Status)
	shown := shownRetryTimes(t, db)
	require.True(t, shown["rendition-a"].Equal(persisted.RunAt.UTC()), "retried destination shows the job retry time")
	require.True(t, shown["segment-rendition-a"].Equal(persisted.RunAt.UTC()), "retried segment shows the job retry time")
	require.True(t, shown["rendition-b"].Equal(shownRetryAt), "other destination keeps its own retry time")
	require.True(t, shown["segment-rendition-b"].Equal(shownRetryAt), "other destination's segment keeps its own retry time")
}
