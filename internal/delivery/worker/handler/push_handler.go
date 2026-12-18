package handler

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"radar/internal/domain/entity"
	"radar/internal/domain/policy"
	"radar/internal/domain/repository"
	"radar/internal/domain/service"
	"radar/internal/platform/observability"
	"radar/internal/usecase"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"go.uber.org/fx"
)

// PubSubMessage represents the structure of a Pub/Sub push message
type PubSubMessage struct {
	Message struct {
		Data        string            `json:"data"`
		Attributes  map[string]string `json:"attributes,omitempty"`
		MessageID   string            `json:"messageId"`
		PublishTime string            `json:"publishTime"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// retryableError wraps an error to indicate it should trigger a Pub/Sub retry
type retryableError struct {
	err error
}

func (e *retryableError) Error() string {
	return fmt.Sprintf("retryable: %v", e.err)
}

func (e *retryableError) Unwrap() error {
	return e.err
}

// newRetryableError wraps an error as retryable
func newRetryableError(err error) error {
	return &retryableError{err: err}
}

// isRetryableError checks if an error is retryable
func isRetryableError(err error) bool {
	_, ok := errors.AsType[*retryableError](err)

	return ok
}

// PushHandler handles Pub/Sub push messages for geo processing
type PushHandler struct {
	logger           *slog.Logger
	routingSvc       usecase.RoutingUsecase
	notificationSvc  service.NotificationService
	subscriptionRepo repository.SubscriptionRepository
	deviceRepo       repository.DeviceRepository
	notificationRepo repository.NotificationRepository
}

// PushHandlerParams holds dependencies for the PushHandler
type PushHandlerParams struct {
	fx.In

	Logger           *slog.Logger
	RoutingSvc       usecase.RoutingUsecase
	NotificationSvc  service.NotificationService
	SubscriptionRepo repository.SubscriptionRepository
	DeviceRepo       repository.DeviceRepository
	NotificationRepo repository.NotificationRepository
}

// NewPushHandler creates a new Pub/Sub push handler
func NewPushHandler(params PushHandlerParams) *PushHandler {
	return &PushHandler{
		logger:           params.Logger,
		routingSvc:       params.RoutingSvc,
		notificationSvc:  params.NotificationSvc,
		subscriptionRepo: params.SubscriptionRepo,
		deviceRepo:       params.DeviceRepo,
		notificationRepo: params.NotificationRepo,
	}
}

// HandlePush handles incoming Pub/Sub push messages
func (h *PushHandler) HandlePush(c *echo.Context) error {
	ctx := c.Request().Context()

	// The transport ID chosen by RequestIDMiddleware identifies this delivery attempt.
	deliveryID := observability.CorrelationIDFromContext(ctx)
	if deliveryID == "" {
		deliveryID = uuid.New().String()
	}
	ctx = observability.WithDeliveryID(ctx, deliveryID)
	c.SetRequest(c.Request().WithContext(ctx))

	// Parse Pub/Sub message
	var pushMsg PubSubMessage
	if err := c.Bind(&pushMsg); err != nil {
		h.logger.Error("[Worker] Failed to parse push message", slog.String("error", err.Error()))

		return c.NoContent(http.StatusBadRequest)
	}

	// Decode base64 message data
	data, err := base64.StdEncoding.DecodeString(pushMsg.Message.Data)
	if err != nil {
		h.logger.Error("[Worker] Failed to decode message data", slog.String("error", err.Error()))

		return c.NoContent(http.StatusBadRequest)
	}

	// Parse notification event
	var event service.NotificationEvent
	if err := json.Unmarshal(data, &event); err != nil {
		h.logger.Error("[Worker] Failed to parse notification event", slog.String("error", err.Error()))

		return c.NoContent(http.StatusBadRequest)
	}

	// Extract request ID for distributed tracing
	// Priority: message attributes > event field > delivery ID
	requestID := h.extractRequestID(&pushMsg, &event, deliveryID)

	// Create request-scoped logger with both IDs
	reqLogger := h.logger.With(slog.String("request_id", requestID), slog.String("delivery_id", deliveryID))

	// Expose the chain-wide request ID to processing, the lifecycle log, error
	// envelopes, and the response header.
	ctx = observability.WithCorrelationID(ctx, requestID)
	ctx = observability.WithLogger(ctx, reqLogger)
	c.SetRequest(c.Request().WithContext(ctx))
	c.Response().Header().Set(observability.HeaderXRequestID, requestID)

	reqLogger.Info("[Worker] Processing notification event",
		slog.String("notification_id", event.NotificationID),
		slog.String("merchant_id", event.MerchantID),
		slog.Int("subscriber_count", len(event.SubscriberIDs)),
	)

	// Process the notification
	if err := h.processNotification(ctx, &event); err != nil {
		reqLogger.Error("[Worker] Failed to process notification",
			slog.String("notification_id", event.NotificationID),
			slog.String("error", err.Error()),
			slog.Bool("retryable", isRetryableError(err)),
		)
		// Return 503 for retryable errors to trigger Pub/Sub retry
		// Return 200 for non-retryable errors to prevent infinite retries
		if isRetryableError(err) {
			return c.NoContent(http.StatusServiceUnavailable)
		}

		return c.NoContent(http.StatusOK)
	}

	reqLogger.Info("[Worker] Notification processed successfully",
		slog.String("notification_id", event.NotificationID),
	)

	return c.NoContent(http.StatusOK)
}

// extractRequestID extracts request ID from message attributes or event, or falls back to the delivery ID.
// Message and event IDs are used only when they pass the shared request ID format rule.
func (h *PushHandler) extractRequestID(pushMsg *PubSubMessage, event *service.NotificationEvent, deliveryID string) string {
	// 1. Try message attribute request_id (from Pub/Sub)
	if requestID := pushMsg.Message.Attributes["request_id"]; observability.IsAcceptableRequestID(requestID) {
		return requestID
	}

	// 2. Try event field (from JSON payload)
	if observability.IsAcceptableRequestID(event.RequestID) {
		return event.RequestID
	}

	// 3. Fall back to the transport ID of this delivery
	return deliveryID
}

// processNotification processes a notification event
func (h *PushHandler) processNotification(ctx context.Context, event *service.NotificationEvent) error {
	// Parse IDs
	notificationID, merchantID, subscriberIDs, err := h.parseEventIDs(event)
	if err != nil {
		return err
	}

	if len(subscriberIDs) == 0 {
		h.logger.Info("[Worker] No subscribers to notify",
			slog.String("notification_id", event.NotificationID),
		)

		return nil
	}

	// Filter subscribers by distance
	validUserIDs, err := h.filterSubscribersByDistance(ctx, merchantID, subscriberIDs, event)
	if err != nil {
		return err
	}

	if len(validUserIDs) == 0 {
		return nil
	}

	// Get devices for valid users
	devices, deviceMap, err := h.getDevicesForUsers(ctx, validUserIDs, event.NotificationID)
	if err != nil {
		return err
	}

	if len(devices) == 0 {
		return nil
	}

	// Prepare and send notifications
	title, body, notificationData := h.prepareNotificationContent(event)
	tokens := h.collectTokens(devices)

	totalSent, totalFailed, invalidTokens, notificationLogs := h.sendBatchedNotifications(
		ctx, tokens, deviceMap, title, body, notificationData, notificationID,
	)

	// Cleanup tokens confirmed unregistered by FCM.
	h.cleanupInvalidTokens(ctx, invalidTokens, deviceMap)

	// Save results
	h.saveNotificationResults(ctx, notificationID, notificationLogs, totalSent, totalFailed, len(invalidTokens), event.NotificationID)

	return nil
}

// parseEventIDs parses and validates all IDs from the event
func (h *PushHandler) parseEventIDs(event *service.NotificationEvent) (notificationID, merchantID uuid.UUID, subscriberIDs []uuid.UUID, err error) {
	notificationID, err = uuid.Parse(event.NotificationID)
	if err != nil {
		return uuid.Nil, uuid.Nil, nil, fmt.Errorf("parse notification id: %w", err)
	}

	merchantID, err = uuid.Parse(event.MerchantID)
	if err != nil {
		return uuid.Nil, uuid.Nil, nil, fmt.Errorf("parse merchant id: %w", err)
	}

	subscriberIDs = make([]uuid.UUID, 0, len(event.SubscriberIDs))
	for _, idStr := range event.SubscriberIDs {
		id, parseErr := uuid.Parse(idStr)
		if parseErr == nil {
			subscriberIDs = append(subscriberIDs, id)
		}
	}

	return notificationID, merchantID, subscriberIDs, nil
}

// filterSubscribersByDistance filters subscribers based on road network distance
func (h *PushHandler) filterSubscribersByDistance(ctx context.Context, merchantID uuid.UUID, subscriberIDs []uuid.UUID, event *service.NotificationEvent) ([]uuid.UUID, error) {
	addresses, err := h.subscriptionRepo.FindSubscriberAddressesByUserIDs(ctx, merchantID, subscriberIDs)
	if err != nil {
		return nil, newRetryableError(fmt.Errorf("find subscriber addresses by user ids: %w", err))
	}

	if len(addresses) == 0 {
		h.logger.Info("[Worker] No addresses found for subscribers",
			slog.String("notification_id", event.NotificationID),
		)

		return nil, nil
	}

	source := usecase.Coordinate{Lat: event.Latitude, Lng: event.Longitude}
	targets := make([]usecase.Coordinate, len(addresses))
	for idx, addr := range addresses {
		targets[idx] = usecase.Coordinate{Lat: addr.Latitude, Lng: addr.Longitude}
	}

	routeResults, err := h.routingSvc.OneToMany(ctx, source, targets)
	if err != nil {
		return nil, newRetryableError(fmt.Errorf("filter subscribers by distance: %w", err))
	}

	validUserIDs := make([]uuid.UUID, 0)
	for idx, result := range routeResults.Results {
		distanceMeters := result.DistanceKm * 1000.0
		if result.IsReachable && distanceMeters <= addresses[idx].NotificationRadius {
			validUserIDs = append(validUserIDs, addresses[idx].OwnerID)
		}
	}

	h.logger.Info("[Worker] Filtered subscribers by road distance",
		slog.String("notification_id", event.NotificationID),
		slog.Int("original_count", len(addresses)),
		slog.Int("valid_count", len(validUserIDs)),
	)

	return validUserIDs, nil
}

// getDevicesForUsers retrieves devices for the given user IDs
func (h *PushHandler) getDevicesForUsers(ctx context.Context, userIDs []uuid.UUID, notificationID string) ([]*entity.UserDevice, map[string]*entity.UserDevice, error) {
	devices, err := h.subscriptionRepo.FindDevicesForUsers(ctx, userIDs, policy.DefaultDevicePolicy().HealthyWindowDays)
	if err != nil {
		return nil, nil, newRetryableError(fmt.Errorf("find devices for users: %w", err))
	}

	if len(devices) == 0 {
		h.logger.Info("[Worker] No devices found for valid subscribers",
			slog.String("notification_id", notificationID),
		)

		return nil, nil, nil
	}

	deviceMap := make(map[string]*entity.UserDevice, len(devices))
	for _, device := range devices {
		deviceMap[device.FCMToken] = device
	}

	return devices, deviceMap, nil
}

// collectTokens extracts FCM tokens from devices
func (h *PushHandler) collectTokens(devices []*entity.UserDevice) []string {
	tokens := make([]string, 0, len(devices))
	for _, device := range devices {
		tokens = append(tokens, device.FCMToken)
	}

	return tokens
}

// prepareNotificationContent creates the notification title, body, and data
func (h *PushHandler) prepareNotificationContent(event *service.NotificationEvent) (title, body string, data map[string]string) {
	title = "商戶位置通知"
	body = fmt.Sprintf("%s 已在 %s 開始營業", event.LocationName, event.FullAddress)
	if event.HintMessage != "" {
		body = fmt.Sprintf("%s - %s", body, event.HintMessage)
	}

	data = map[string]string{
		"notification_id": event.NotificationID,
		"merchant_id":     event.MerchantID,
		"latitude":        fmt.Sprintf("%f", event.Latitude),
		"longitude":       fmt.Sprintf("%f", event.Longitude),
		"location_name":   event.LocationName,
		"full_address":    event.FullAddress,
	}

	return title, body, data
}

// sendBatchedNotifications sends notifications in batches and collects results
func (h *PushHandler) sendBatchedNotifications(ctx context.Context, tokens []string, deviceMap map[string]*entity.UserDevice, title, body string, data map[string]string, notificationID uuid.UUID) (sent, failed int, invalidTokens []string, logs []*entity.NotificationLog) {
	const batchSize = 500

	totalSent := 0
	totalFailed := 0
	var allInvalidTokens []string
	var notificationLogs []*entity.NotificationLog

	for idx := 0; idx < len(tokens); idx += batchSize {
		end := min(idx+batchSize, len(tokens))
		batch := tokens[idx:end]

		successCount, failureCount, batchInvalidTokens, sendErr := h.notificationSvc.SendBatchNotification(
			ctx, batch, title, body, data,
		)

		if sendErr != nil {
			h.logger.Error("[Worker] Failed to send batch",
				slog.Int("batch_start", idx),
				slog.Int("batch_size", len(batch)),
				slog.String("error", sendErr.Error()),
			)
			totalFailed += len(batch)

			// Create failure logs for all tokens in this batch
			for _, token := range batch {
				device, ok := deviceMap[token]
				if !ok || device == nil {
					h.logger.Warn("[Worker] Device not found for token during batch failure",
						slog.String("token_prefix", token[:min(10, len(token))]),
					)

					continue
				}

				notificationLogs = append(notificationLogs, &entity.NotificationLog{
					ID:             uuid.New(),
					NotificationID: notificationID,
					UserID:         device.UserID,
					DeviceID:       device.ID,
					Status:         "failed",
					ErrorMessage:   fmt.Sprintf("batch send error: %v", sendErr),
					SentAt:         time.Now(),
				})
			}

			continue
		}

		totalSent += successCount
		totalFailed += failureCount
		allInvalidTokens = append(allInvalidTokens, batchInvalidTokens...)

		// Create logs for this batch
		for _, token := range batch {
			device, ok := deviceMap[token]
			if !ok || device == nil {
				h.logger.Warn("[Worker] Device not found for token",
					slog.String("token_prefix", token[:min(10, len(token))]),
				)

				continue
			}

			status := "sent"
			errorMsg := ""
			if slices.Contains(batchInvalidTokens, token) {
				status = "failed"
				errorMsg = "unregistered token"
			}

			notificationLogs = append(notificationLogs, &entity.NotificationLog{
				ID:             uuid.New(),
				NotificationID: notificationID,
				UserID:         device.UserID,
				DeviceID:       device.ID,
				Status:         status,
				ErrorMessage:   errorMsg,
				SentAt:         time.Now(),
			})
		}
	}

	return totalSent, totalFailed, allInvalidTokens, notificationLogs
}

// cleanupInvalidTokens removes devices with tokens confirmed unregistered by FCM.
func (h *PushHandler) cleanupInvalidTokens(ctx context.Context, invalidTokens []string, deviceMap map[string]*entity.UserDevice) {
	for _, token := range invalidTokens {
		if device, ok := deviceMap[token]; ok {
			if err := h.deviceRepo.DeleteDevice(ctx, device.ID); err != nil {
				h.logger.Warn("[Worker] Failed to delete invalid device",
					slog.String("device_id", device.ID.String()),
					slog.String("error", err.Error()),
				)
			}
		}
	}
}

// saveNotificationResults saves notification logs and updates status
func (h *PushHandler) saveNotificationResults(ctx context.Context, notificationID uuid.UUID, logs []*entity.NotificationLog, sent, failed, invalidTokensCount int, eventID string) {
	if len(logs) > 0 {
		if err := h.notificationRepo.BatchCreateNotificationLogs(ctx, logs); err != nil {
			h.logger.Error("[Worker] Failed to create notification logs", slog.String("error", err.Error()))
		}
	}

	if err := h.notificationRepo.UpdateNotificationStatus(ctx, notificationID, sent, failed); err != nil {
		h.logger.Error("[Worker] Failed to update notification status", slog.String("error", err.Error()))
	}

	h.logger.Info("[Worker] Notification sending completed",
		slog.String("notification_id", eventID),
		slog.Int("total_sent", sent),
		slog.Int("total_failed", failed),
		slog.Int("invalid_tokens", invalidTokensCount),
	)
}
