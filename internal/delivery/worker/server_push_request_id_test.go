package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"radar/config"
	"radar/internal/delivery/worker/handler"
	mockRepo "radar/internal/mocks/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"
)

type pushRequestIDResult struct {
	rec        *httptest.ResponseRecorder
	lifecycle  map[string]any
	processing map[string]any
	logOutput  string
}

// servePushForRequestIDs sends one Pub/Sub push through the real worker
// server and returns the response with its lifecycle and processing error logs.
func servePushForRequestIDs(t *testing.T, headerID, attributeID, eventID string, repoFails func(*mockRepo.MockSubscriptionRepository_FindSubscriberAddressesByUserIDs_Call)) pushRequestIDResult {
	t.Helper()

	subscriptionRepo := mockRepo.NewMockSubscriptionRepository(t)
	repoFails(subscriptionRepo.EXPECT().FindSubscriberAddressesByUserIDs(mock.Anything, mock.Anything, mock.Anything))

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	srv, err := NewServer(ServerParams{
		Lc:     fxtest.NewLifecycle(t),
		Cfg:    &config.Config{},
		Logger: logger,
		PushHandler: handler.NewPushHandler(handler.PushHandlerParams{
			Logger:           logger,
			SubscriptionRepo: subscriptionRepo,
		}),
	})
	require.NoError(t, err)

	eventJSON, err := json.Marshal(map[string]any{
		"notification_id": uuid.NewString(),
		"merchant_id":     uuid.NewString(),
		"subscriber_ids":  []string{uuid.NewString()},
		"request_id":      eventID,
	})
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"data":       base64.StdEncoding.EncodeToString(eventJSON),
			"attributes": map[string]string{"request_id": attributeID},
			"messageId":  "m-1",
		},
		"subscription": "projects/p/subscriptions/s",
	})
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/push", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if headerID != "" {
		req.Header.Set("X-Request-Id", headerID)
	}
	rec := httptest.NewRecorder()
	srv.(*workerServer).server.ServeHTTP(rec, req)

	result := pushRequestIDResult{
		rec:       rec,
		lifecycle: findLifecycleLogRecord(t, logs.String()),
		logOutput: logs.String(),
	}
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["msg"] == "[Worker] Failed to process notification" {
			result.processing = record
		}
	}

	return result
}

func TestWorkerServer_PushLogsJoinRequestAndDeliveryIDs(t *testing.T) {
	const attributeID = "attr-req-1"

	t.Run("retryable 503", func(t *testing.T) {
		got := servePushForRequestIDs(t, "", attributeID, "event-req-1", func(call *mockRepo.MockSubscriptionRepository_FindSubscriberAddressesByUserIDs_Call) {
			call.Return(nil, errors.New("database unavailable"))
		})

		require.Equal(t, http.StatusServiceUnavailable, got.rec.Code)
		require.NotNil(t, got.processing, "no processing error log in:\n%s", got.logOutput)
		deliveryID, _ := got.lifecycle["delivery_id"].(string)
		_, err := uuid.Parse(deliveryID)
		assert.NoError(t, err, "lifecycle delivery_id %q is not the generated transport UUID", deliveryID)
		assert.NotEqual(t, attributeID, deliveryID)
		for name, record := range map[string]map[string]any{"lifecycle": got.lifecycle, "processing": got.processing} {
			assert.Equal(t, attributeID, record["request_id"], name)
			assert.Equal(t, deliveryID, record["delivery_id"], name)
		}
		assert.Equal(t, attributeID, got.rec.Header().Get("X-Request-Id"))
	})

	t.Run("panic 500 envelope", func(t *testing.T) {
		got := servePushForRequestIDs(t, "transport-1", attributeID, "", func(call *mockRepo.MockSubscriptionRepository_FindSubscriberAddressesByUserIDs_Call) {
			call.Run(func(context.Context, uuid.UUID, []uuid.UUID) { panic("repository exploded") })
		})

		require.Equal(t, http.StatusInternalServerError, got.rec.Code)
		var body struct {
			Meta struct {
				RequestID string `json:"request_id"`
			} `json:"meta"`
		}
		require.NoError(t, json.Unmarshal(got.rec.Body.Bytes(), &body))
		assert.Equal(t, attributeID, body.Meta.RequestID)
		assert.Equal(t, attributeID, got.rec.Header().Get("X-Request-Id"))
		assert.Equal(t, attributeID, got.lifecycle["request_id"])
		assert.Equal(t, "transport-1", got.lifecycle["delivery_id"])
	})
}

func TestWorkerServer_PushInvalidRequestIDsFallBackToTransportID(t *testing.T) {
	got := servePushForRequestIDs(t, "transport-1", "attr\nforged-attr", "event<forged-event>", func(call *mockRepo.MockSubscriptionRepository_FindSubscriberAddressesByUserIDs_Call) {
		call.Return(nil, errors.New("database unavailable"))
	})

	require.Equal(t, http.StatusServiceUnavailable, got.rec.Code)
	require.NotNil(t, got.processing, "no processing error log in:\n%s", got.logOutput)
	for name, record := range map[string]map[string]any{"lifecycle": got.lifecycle, "processing": got.processing} {
		assert.Equal(t, "transport-1", record["request_id"], name)
		assert.Equal(t, "transport-1", record["delivery_id"], name)
	}
	assert.Equal(t, "transport-1", got.rec.Header().Get("X-Request-Id"))
	assert.NotContains(t, got.logOutput, "forged")
}
