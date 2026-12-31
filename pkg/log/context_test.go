package log

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

// newCaptured builds a logger the way New does and returns what it
// writes, one decoded JSON object per line.
func newCaptured(t *testing.T) (*slog.Logger, func() []map[string]any) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	logger, _ := New(Config{Service: "prism", Level: "debug", Output: f})
	return logger, func() []map[string]any {
		raw, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		var out []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			m := map[string]any{}
			if err := json.Unmarshal(line, &m); err != nil {
				t.Fatalf("not JSON: %s", line)
			}
			out = append(out, m)
		}
		return out
	}
}

func TestWith_FieldsReachEveryLineLoggedWithTheContext(t *testing.T) {
	logger, lines := newCaptured(t)
	ctx := With(context.Background(), "grab_id", "g1", "task", "rss_sync")
	ctx = With(ctx, "task", "manual") // given again: replaces

	Component(logger, "importer").InfoContext(ctx, "import started", "movie_id", 7)
	logger.Info("no context")
	logger.InfoContext(ctx, "own value wins", "grab_id", "other")

	got := lines()
	if len(got) != 3 {
		t.Fatalf("lines = %d, want 3", len(got))
	}
	first := got[0]
	for k, want := range map[string]any{"service": "prism", "component": "importer", "grab_id": "g1", "task": "manual", "movie_id": float64(7)} {
		if first[k] != want {
			t.Errorf("%s = %v, want %v", k, first[k], want)
		}
	}
	if _, ok := got[1]["grab_id"]; ok {
		t.Error("a line logged without the context carries its fields")
	}
	if got[2]["grab_id"] != "other" {
		t.Errorf("grab_id = %v, want the line's own value", got[2]["grab_id"])
	}
}

func TestDetach_KeepsTheFieldsAndDropsTheDeadline(t *testing.T) {
	parent, cancel := context.WithCancel(With(context.Background(), "request_id", "r1"))
	cancel()
	ctx := Detach(parent)
	if ctx.Err() != nil {
		t.Error("the detached context is cancelled with its parent")
	}
	if f := Fields(ctx); len(f) != 1 || f[0].Key != "request_id" {
		t.Errorf("fields = %v, want request_id", f)
	}
	if Detach(context.Background()).Err() != nil {
		t.Error("detaching a bare context failed")
	}
}

// What a handler logs while serving a request can be found by the
// request's id.
func TestRequestLogger_HandlerLinesCarryTheRequestID(t *testing.T) {
	logger, lines := newCaptured(t)
	handler := chimiddleware.RequestID(RequestLogger(logger, RequestOptions{})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logger.InfoContext(r.Context(), "movie added")
			w.WriteHeader(http.StatusCreated)
		})))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/movies", nil))

	got := lines()
	if len(got) != 2 {
		t.Fatalf("lines = %d, want 2", len(got))
	}
	id, _ := got[0]["request_id"].(string)
	if id == "" || got[1]["request_id"] != id {
		t.Errorf("request ids = %v and %v, want the same non-empty id", got[0]["request_id"], got[1]["request_id"])
	}
}

func TestRequestLogger_ChangesAreLoggedAtInfoWhenAsked(t *testing.T) {
	run := func(opts RequestOptions, method string) slog.Level {
		h := &lineHandler{min: slog.LevelDebug}
		mw := RequestLogger(slog.New(h), opts)(status(http.StatusOK))
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/api/v1/movies/1", nil))
		if len(h.lines) != 1 {
			t.Fatalf("lines = %d, want 1", len(h.lines))
		}
		return h.lines[0].Level
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if got := run(RequestOptions{Changes: true}, m); got != slog.LevelInfo {
			t.Errorf("%s with Changes: level %v, want INFO", m, got)
		}
		if got := run(RequestOptions{}, m); got != slog.LevelDebug {
			t.Errorf("%s without Changes: level %v, want DEBUG", m, got)
		}
	}
	if got := run(RequestOptions{Changes: true}, http.MethodGet); got != slog.LevelDebug {
		t.Errorf("GET with Changes: level %v, want DEBUG", got)
	}
}

func TestRepeats_SaysAFailureOnceThenWhenItEnds(t *testing.T) {
	h := &lineHandler{min: slog.LevelDebug}
	r := NewRepeats(slog.New(h), time.Hour)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	ctx := context.Background()

	r.OK(ctx, "a", "indexer answering again") // never failed: nothing
	r.Failed(ctx, "a", "indexer search failed", "indexer", "A")
	now = now.Add(30 * time.Minute)
	r.Failed(ctx, "a", "indexer search failed", "indexer", "A")
	r.Failed(ctx, "b", "indexer search failed", "indexer", "B") // another key: its own first
	now = now.Add(31 * time.Minute)
	r.Failed(ctx, "a", "indexer search failed", "indexer", "A") // an hour on: said again
	if !r.Failing("a") {
		t.Error("a is not reported as failing")
	}
	now = now.Add(time.Minute)
	r.OK(ctx, "a", "indexer answering again", "indexer", "A")
	r.OK(ctx, "a", "indexer answering again", "indexer", "A") // still fine: nothing

	var got []string
	for _, l := range h.lines {
		got = append(got, l.Level.String()+" "+l.Message)
	}
	want := []string{
		"WARN indexer search failed",
		"DEBUG indexer search failed",
		"WARN indexer search failed",
		"WARN indexer search failed",
		"INFO indexer answering again",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines:\n got %v\nwant %v", got, want)
	}
	end := fieldsOf(h.lines[4])
	if end["failures"] != int64(3) || end["failed_for"] != "1h2m0s" || end["indexer"] != "A" {
		t.Errorf("recovery fields = %v", end)
	}
	if r.Failing("a") {
		t.Error("a is still reported as failing")
	}
	var none *Repeats
	none.Failed(ctx, "a", "x")
	none.OK(ctx, "a", "x")
}
