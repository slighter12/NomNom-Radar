package middleware

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"radar/config"
	"radar/internal/delivery/api/response"
	"radar/internal/platform/observability"

	"github.com/labstack/echo/v5"
	"github.com/slighter12/go-lib/errors/stack"
)

const sourceErrorLogContextKey = "source_error_for_log"

type sourceErrorLog struct {
	Type    string
	Message string
	Stack   stack.Provider
	// AfterCommit marks an error raised after the response was committed, so
	// the response status cannot reflect it.
	AfterCommit bool
}

// RequestLoggerMiddleware logs one request lifecycle entry after the response is finalized.
type RequestLoggerMiddleware struct {
	logger *slog.Logger
	debug  bool
}

func NewRequestLoggerMiddleware(logger *slog.Logger, cfg *config.Config) *RequestLoggerMiddleware {
	return &RequestLoggerMiddleware{
		logger: logger,
		debug:  cfg.Env.Debug,
	}
}

func (m *RequestLoggerMiddleware) Log(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) (err error) {
		start := time.Now()
		defer func() {
			m.logRequest(c, start)
		}()

		return next(c)
	}
}

func (m *RequestLoggerMiddleware) logRequest(c *echo.Context, start time.Time) {
	status, _ := responseState(c)
	if status == 0 {
		status = http.StatusOK
	}
	sourceErr, hasSourceErr := c.Get(sourceErrorLogContextKey).(sourceErrorLog)
	failedAfterCommit := hasSourceErr && sourceErr.AfterCommit
	if status < http.StatusBadRequest && !m.debug && !failedAfterCommit {
		return
	}

	req := c.Request()
	attrs := []slog.Attr{
		slog.String("request_id", requestIDForLog(c)),
		slog.String("method", req.Method),
		slog.String("path", req.URL.Path),
		slog.Int("status", status),
		slog.Duration("latency", time.Since(start)),
		slog.String("remote_ip", c.RealIP()),
		slog.String("user_agent", req.UserAgent()),
	}
	attrs = append(attrs, deliveryIDLogAttrs(c)...)

	level := slog.LevelInfo
	if status >= http.StatusBadRequest || failedAfterCommit {
		level = slog.LevelWarn
		attrs = append(attrs, failureLogAttrs(c, status, sourceErr, hasSourceErr)...)
	}
	if status >= http.StatusInternalServerError || failedAfterCommit {
		level = slog.LevelError
		attrs = append(attrs, slog.String("stack", stackForInternalServerError(c)))
	}

	m.logger.LogAttrs(c.Request().Context(), level, "HTTP request", attrs...)
}

// failureLogAttrs returns the sanitized request, response error, and source
// error fields logged for a failed request.
func failureLogAttrs(c *echo.Context, status int, sourceErr sourceErrorLog, hasSourceErr bool) []slog.Attr {
	attrs := []slog.Attr{slog.Any("request", buildSanitizedRequestLog(c))}
	if status >= http.StatusBadRequest {
		attrs = append(attrs, slog.Any("response_error", responseErrorLogFromContext(c, status)))
	}
	if hasSourceErr {
		attrs = append(attrs, slog.String("source_error_type", sourceErr.Type))
		if sourceErr.Message != "" {
			attrs = append(attrs, slog.String("source_error_message", sourceErr.Message))
		}
	}

	return attrs
}

func requestIDForLog(c *echo.Context) string {
	if id := observability.CorrelationIDFromContext(c.Request().Context()); id != "" {
		return id
	}

	return ""
}

// deliveryIDLogAttrs returns the delivery_id field when the request context
// carries one, as worker push deliveries do; other requests log no such field.
func deliveryIDLogAttrs(c *echo.Context) []slog.Attr {
	if deliveryID := observability.DeliveryIDFromContext(c.Request().Context()); deliveryID != "" {
		return []slog.Attr{slog.String("delivery_id", deliveryID)}
	}

	return nil
}

func setSourceErrorLog(c *echo.Context, err error) {
	if err == nil {
		return
	}

	logErr := err
	sourceErr := sourceErrorLog{}

	if stackProvider, ok := errors.AsType[stack.Provider](err); ok {
		sourceErr.Stack = stackProvider
		if wrappedErr := errors.Unwrap(stackProvider); wrappedErr != nil {
			logErr = wrappedErr
		}
	}
	sourceErr.Type = fmt.Sprintf("%T", logErr)
	sourceErr.Message = sanitizeFreeTextLogValue(logErr.Error())
	sourceErr.AfterCommit = responseCommitted(c)

	c.Set(sourceErrorLogContextKey, sourceErr)
}

func stackForInternalServerError(c *echo.Context) string {
	if sourceErr, ok := c.Get(sourceErrorLogContextKey).(sourceErrorLog); ok && sourceErr.Stack != nil {
		if stack := sourceErr.Stack.Stack(); stack != "" {
			return stack
		}
	}

	return stack.Capture(0)
}

func responseErrorLogFromContext(c *echo.Context, status int) responseErrorLog {
	if payload, ok := c.Get(response.ErrorLogContextKey).(response.ErrorLogInfo); ok {
		return buildResponseErrorLog(payload.StatusCode, payload.Code, payload.Message, payload.Details)
	}

	return buildResponseErrorLog(status, "HTTP_ERROR", http.StatusText(status), nil)
}

func buildResponseErrorLog(status int, code string, message string, details any) responseErrorLog {
	if status >= http.StatusInternalServerError || status == http.StatusUnauthorized || status == http.StatusForbidden {
		details = nil
	}

	return responseErrorLog{
		Status:  status,
		Code:    code,
		Message: message,
		Details: sanitizeLogValue(details, ""),
	}
}
