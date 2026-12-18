package providerwrite

import (
	"context"
	"net/http"
	"testing"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

// The destination's delivery describes its main post. A thread sends each part
// as its own operation and a reply is a child write; neither may replace the
// post's identity or, for a reply, its outcome.

func destinationWriteInput(t *testing.T, subject, operation string) Input {
	t.Helper()
	input := providerWriteTestInput(t, "authorization:auth:"+subject+":"+operation)
	input.Operation = operation
	input.PublicationID, input.RenditionID, input.AuthorizationID = "post", "variant", "auth"
	return input
}

func acceptWrite(t *testing.T, service *Service, input Input, externalID string) {
	t.Helper()
	_, err := service.Execute(t.Context(), input, func(_ context.Context, control *Control) (platform.PublishResult, error) {
		require.NoError(t, control.Begin(platform.PublishResult{ProviderState: "create_post", RetrySafety: platform.PublishRetryNever}))
		result := platform.AcceptedPublishResult(externalID)
		result.ExternalURL = "https://social.example/posts/" + externalID
		return result, nil
	}, nil)
	require.NoError(t, err)
}

func rejectWrite(t *testing.T, service *Service, input Input) {
	t.Helper()
	_, err := service.Execute(t.Context(), input, func(_ context.Context, control *Control) (platform.PublishResult, error) {
		require.NoError(t, control.Begin(platform.PublishResult{ProviderState: "create_post", RetrySafety: platform.PublishRetryNever}))
		return platform.PublishResult{}, &platform.HTTPError{StatusCode: http.StatusBadRequest, Code: "invalid_reply"}
	}, nil)
	require.Error(t, err)
}

func destinationDelivery(t *testing.T, service *Service) models.ProviderDelivery {
	t.Helper()
	var deliveries []models.ProviderDelivery
	require.NoError(t, service.db.NewSelect().Model(&deliveries).Where("rendition_id = ?", "variant").Scan(t.Context()))
	require.Len(t, deliveries, 1)
	return deliveries[0]
}

func TestThreadPartsKeepTheRootPostIdentityOnTheDelivery(t *testing.T) {
	service := New(newProviderWriteTestDB(t))
	acceptWrite(t, service, destinationWriteInput(t, "segment-1", "publish"), "root")
	acceptWrite(t, service, destinationWriteInput(t, "segment-2", "publish"), "part-2")
	acceptWrite(t, service, destinationWriteInput(t, "segment-3", "publish"), "part-3")

	delivery := destinationDelivery(t, service)
	require.Equal(t, DeliveryLive, delivery.State)
	require.Equal(t, "root", delivery.ExternalID, "the delivery identifies the thread by its first post")
	require.Equal(t, "https://social.example/posts/root", delivery.ExternalURL)
	third := latestProviderWriteAttempt(t, service.db, "authorization:auth:segment-3:publish")
	require.Equal(t, third.ID, delivery.CurrentAttemptID, "the latest part still drives the delivery state")
	require.Equal(t, "part-3", third.ExternalID, "each part keeps its own identity on its attempt")
}

func TestLaterThreadPartFailureKeepsRootIdentityAndRetryState(t *testing.T) {
	service := New(newProviderWriteTestDB(t))
	acceptWrite(t, service, destinationWriteInput(t, "segment-1", "publish"), "root")
	rejectWrite(t, service, destinationWriteInput(t, "segment-2", "publish"))

	delivery := destinationDelivery(t, service)
	require.Equal(t, DeliveryRejected, delivery.State, "a failed part makes the destination retryable from that part")
	require.Equal(t, RecoveryRetry, DeliveryRecoveryAction(delivery))
	require.Equal(t, "root", delivery.ExternalID)
}

func TestRepliesNeverChangeThePostDelivery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(*testing.T, *Service, Input)
		state string
	}{
		{"accepted", func(t *testing.T, s *Service, in Input) { acceptWrite(t, s, in, "reply-1") }, StatusAccepted},
		{"rejected", rejectWrite, StatusDefiniteFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := New(newProviderWriteTestDB(t))
			acceptWrite(t, service, destinationWriteInput(t, "variant", "publish"), "root")
			before := destinationDelivery(t, service)

			replyInput := destinationWriteInput(t, "variant", "reply")
			tc.reply(t, service, replyInput)

			after := destinationDelivery(t, service)
			require.Equal(t, DeliveryLive, after.State)
			require.Equal(t, before.CurrentAttemptID, after.CurrentAttemptID)
			require.Equal(t, "root", after.ExternalID)
			require.Equal(t, "https://social.example/posts/root", after.ExternalURL)
			require.Empty(t, after.SafeErrorCode)

			reply := latestProviderWriteAttempt(t, service.db, replyInput.OperationID)
			require.Equal(t, tc.state, reply.Status, "the reply outcome stays inspectable on its own attempt")
		})
	}
}
