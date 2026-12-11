package log

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

// lineHandler keeps every record it is given.
type lineHandler struct {
	mu    sync.Mutex
	min   slog.Level
	lines []slog.Record
}

func (h *lineHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.min }
func (h *lineHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, r)
	return nil
}
func (h *lineHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *lineHandler) WithGroup(_ string) slog.Handler      { return h }

func fieldsOf(r slog.Record) map[string]any {
	out := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		out[a.Key] = a.Value.Any()
		return true
	})
	return out
}

// serve runs one request through the logger at DEBUG and returns what
// was logged.
func serve(t *testing.T, opts RequestOptions, target string, handler http.HandlerFunc) []slog.Record {
	t.Helper()
	h := &lineHandler{min: slog.LevelDebug}
	mw := RequestLogger(slog.New(h), opts)(handler)
	mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
	return h.lines
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func TestRequestLogger_LevelFollowsTheOutcome(t *testing.T) {
	slowly := func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(15 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}
	stream := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(15 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}
	silent := func(http.ResponseWriter, *http.Request) {}

	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    slog.Level
	}{
		{"a quick success", status(http.StatusOK), slog.LevelDebug},
		{"a handler that writes nothing answers 200", silent, slog.LevelDebug},
		{"a redirect", status(http.StatusFound), slog.LevelDebug},
		{"a slow success", slowly, slog.LevelInfo},
		{"an event stream is not slow", stream, slog.LevelDebug},
		{"not found", status(http.StatusNotFound), slog.LevelWarn},
		{"unauthorized", status(http.StatusUnauthorized), slog.LevelWarn},
		{"a server error", status(http.StatusBadGateway), slog.LevelError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines := serve(t, RequestOptions{Slow: 10 * time.Millisecond}, "/api/v1/things", c.handler)
			if len(lines) != 1 {
				t.Fatalf("logged %d lines; want 1", len(lines))
			}
			if lines[0].Level != c.want {
				t.Errorf("level = %s; want %s", lines[0].Level, c.want)
			}
		})
	}
}

func TestRequestLogger_MessageSaysWhatHappened(t *testing.T) {
	h := &lineHandler{min: slog.LevelDebug}
	handler := chimiddleware.RequestID(RequestLogger(slog.New(h), RequestOptions{})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("gone"))
		})))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/api/v1/things/7?apikey=secret", nil))

	if len(h.lines) != 1 {
		t.Fatalf("logged %d lines; want 1", len(h.lines))
	}
	line := h.lines[0]
	if !regexp.MustCompile(`^DELETE /api/v1/things/7 404 in \S+$`).MatchString(line.Message) {
		t.Errorf("message = %q", line.Message)
	}
	f := fieldsOf(line)
	if f["method"] != "DELETE" || f["path"] != "/api/v1/things/7" || f["status"] != int64(404) || f["bytes"] != int64(4) {
		t.Errorf("fields = %v", f)
	}
	if id, _ := f["request_id"].(string); id == "" {
		t.Errorf("no request_id in %v", f)
	}
}

func TestRequestLogger_HealthProbeIsLoggedOnlyWhenItFails(t *testing.T) {
	if lines := serve(t, RequestOptions{}, "/health", status(http.StatusOK)); len(lines) != 0 {
		t.Errorf("a passing probe logged %d lines; want none", len(lines))
	}
	lines := serve(t, RequestOptions{}, "/health", status(http.StatusServiceUnavailable))
	if len(lines) != 1 || lines[0].Level != slog.LevelError {
		t.Errorf("a failing probe logged %v; want one ERROR line", lines)
	}
	// Only the listed paths are quiet, and the list can be replaced.
	if lines := serve(t, RequestOptions{}, "/api/v1/health", status(http.StatusOK)); len(lines) != 1 {
		t.Errorf("another path logged %d lines; want 1", len(lines))
	}
	if lines := serve(t, RequestOptions{Quiet: []string{}}, "/health", status(http.StatusOK)); len(lines) != 1 {
		t.Errorf("with an empty quiet list the probe logged %d lines; want 1", len(lines))
	}
}

func TestRequestLogger_AtInfoASuccessIsNotLogged(t *testing.T) {
	h := &lineHandler{min: slog.LevelInfo}
	mw := RequestLogger(slog.New(h), RequestOptions{})
	for _, code := range []int{http.StatusOK, http.StatusNotFound} {
		mw(status(code)).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	}
	if len(h.lines) != 1 || h.lines[0].Level != slog.LevelWarn {
		t.Errorf("logged %d lines; want only the 404", len(h.lines))
	}
}

func TestRequestLogger_PanicIsLoggedAndPassedOn(t *testing.T) {
	h := &lineHandler{min: slog.LevelDebug}
	mw := RequestLogger(slog.New(h), RequestOptions{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	func() {
		defer func() {
			if got := recover(); got != "boom" {
				t.Errorf("recovered %v; want the handler's panic", got)
			}
		}()
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	}()
	if len(h.lines) != 1 || h.lines[0].Level != slog.LevelError || fieldsOf(h.lines[0])["status"] != int64(500) {
		t.Errorf("logged %v; want one ERROR line with status 500", h.lines)
	}
}

// A handler must still be able to take over the connection, as the
// WebSocket upgrade does.
func TestRequestLogger_HandlerCanTakeOverTheConnection(t *testing.T) {
	h := &lineHandler{min: slog.LevelDebug}
	srv := httptest.NewServer(RequestLogger(slog.New(h), RequestOptions{})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the response writer cannot be taken over")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"))
			_ = conn.Close()
		})))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d; want the handler's own answer", resp.StatusCode)
	}
}
