package log

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

// RequestOptions adjusts RequestLogger. The zero value is what every
// Beacon app uses.
type RequestOptions struct {
	// Quiet lists paths whose successful requests are not logged at all:
	// probes that arrive every few seconds and say nothing when they
	// pass. Nil means "/health". A request to one of them that fails is
	// logged like any other.
	Quiet []string

	// Slow is how long a successful request may take before it is logged
	// at INFO rather than DEBUG. Zero means one second.
	Slow time.Duration
}

// RequestLogger returns middleware that logs one line per HTTP request,
// at a level that follows the outcome, so that a log at INFO holds only
// the requests worth reading:
//
//   - ERROR: the answer was 5xx, or the handler panicked
//   - WARN:  the answer was 4xx
//   - INFO:  the request succeeded but took longer than opts.Slow
//   - DEBUG: every other request
//
// The message carries the facts ("GET /api/v1/libraries 200 in 12ms"),
// because a viewer shows the message first; the same values are in the
// fields method, path, status, duration_ms and bytes, and request_id
// when chi's RequestID middleware runs before this one. The query
// string is left out: it can hold an API key.
//
// A connection that is taken over or kept open on purpose (a WebSocket,
// an event stream) is never "slow".
//
// The response is wrapped with chi's writer, which still lets a handler
// take over the connection; a plain wrapper would break the WebSocket
// upgrade.
func RequestLogger(logger *slog.Logger, opts RequestOptions) func(http.Handler) http.Handler {
	quiet := opts.Quiet
	if quiet == nil {
		quiet = []string{"/health"}
	}
	slow := opts.Slow
	if slow <= 0 {
		slow = time.Second
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := chimiddleware.NewWrapResponseWriter(w, r.ProtoMajor)

			defer func() {
				// A panic that reaches here was not turned into an answer
				// by a recovery middleware further in. It is logged as a
				// failure and passed on unchanged.
				panicked := recover()
				took := time.Since(start)
				status := ww.Status()
				switch {
				case panicked != nil && ww.BytesWritten() == 0:
					status = http.StatusInternalServerError
				case status == 0:
					// The handler wrote nothing: net/http answers 200.
					status = http.StatusOK
				}

				level := slog.LevelDebug
				switch {
				case status >= 500 || panicked != nil:
					level = slog.LevelError
				case status >= 400:
					level = slog.LevelWarn
				case took >= slow && !keptOpen(status, ww.Header()):
					level = slog.LevelInfo
				}

				ctx := r.Context()
				skip := level < slog.LevelWarn && slices.Contains(quiet, r.URL.Path)
				if !skip && logger.Enabled(ctx, level) {
					attrs := []slog.Attr{
						slog.String("method", r.Method),
						slog.String("path", r.URL.Path),
						slog.Int("status", status),
						slog.Int64("duration_ms", took.Milliseconds()),
						slog.Int("bytes", ww.BytesWritten()),
					}
					if id := chimiddleware.GetReqID(ctx); id != "" {
						attrs = append(attrs, slog.String("request_id", id))
					}
					msg := fmt.Sprintf("%s %s %d in %s", r.Method, r.URL.Path, status, roundDuration(took))
					logger.LogAttrs(ctx, level, msg, attrs...)
				}

				if panicked != nil {
					panic(panicked)
				}
			}()

			next.ServeHTTP(ww, r)
		})
	}
}

// keptOpen reports whether an answer is one that stays open for as long
// as the client wants: a switch of protocols (WebSocket) or an event
// stream.
func keptOpen(status int, h http.Header) bool {
	return status == http.StatusSwitchingProtocols ||
		strings.HasPrefix(h.Get("Content-Type"), "text/event-stream")
}

// roundDuration shortens a duration for reading: "12ms", "1.4s".
func roundDuration(d time.Duration) time.Duration {
	switch {
	case d >= time.Second:
		return d.Round(100 * time.Millisecond)
	case d >= time.Millisecond:
		return d.Round(time.Millisecond)
	default:
		return d.Round(time.Microsecond)
	}
}
