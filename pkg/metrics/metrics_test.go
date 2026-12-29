package metrics_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	_ "modernc.org/sqlite"

	"github.com/beacon-stack/pulse/pkg/metrics"
)

func newRegistry() *metrics.Registry {
	return metrics.New(metrics.Options{App: "prism", Version: "1.2.3", BuildTime: "2026-12-28T00:00:00Z"})
}

// scrape reads /metrics the way Prometheus does.
func scrape(t *testing.T, m *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics answered %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type %q; want the Prometheus text format", ct)
	}
	return rec.Body.String()
}

// has fails unless every line is in the scrape, whole.
func has(t *testing.T, body string, lines ...string) {
	t.Helper()
	for _, want := range lines {
		found := false
		for _, line := range strings.Split(body, "\n") {
			if line == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("the scrape has no line\n  %s\nlines about it:\n%s", want, about(body, want))
		}
	}
}

// about returns the scrape's lines for the metric a wanted line names.
func about(body, want string) string {
	name, _, _ := strings.Cut(want, "{")
	name, _, _ = strings.Cut(name, " ")
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, name) {
			out = append(out, "  "+line)
		}
	}
	return strings.Join(out, "\n")
}

func TestCore_EveryAppExposesTheSameThings(t *testing.T) {
	body := scrape(t, newRegistry())
	has(t, body,
		`beacon_http_requests_in_flight{app="prism"} 0`,
		`beacon_log_messages_total{app="prism",level="error"} 0`,
		`beacon_log_messages_total{app="prism",level="warn"} 0`,
	)
	for _, name := range []string{
		`beacon_build_info{app="prism",build_time="2026-12-28T00:00:00Z",go_version="go`,
		`go_goroutines{app="prism"}`,
		`go_memstats_alloc_bytes{app="prism"}`,
		`process_start_time_seconds{app="prism"}`,
		`process_resident_memory_bytes{app="prism"}`,
		`process_open_fds{app="prism"}`,
	} {
		if !strings.Contains(body, "\n"+name) {
			t.Errorf("the scrape has nothing starting %s", name)
		}
	}
	if !strings.Contains(body, `version="1.2.3"`) {
		t.Error("the build's version is not in the scrape")
	}
}

func TestMiddleware_CountsByRoutePatternNotPath(t *testing.T) {
	m := newRegistry()
	r := chi.NewRouter()
	r.Use(m.Middleware)
	r.Get("/api/v1/movies/{id}", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("12345")) })
	r.Post("/api/v1/movies", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	r.Get("/broken", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	r.Get("/silent", func(http.ResponseWriter, *http.Request) {})

	for _, req := range []struct{ method, path string }{
		{"GET", "/api/v1/movies/one"}, {"GET", "/api/v1/movies/two"}, {"GET", "/api/v1/movies/three"},
		{"POST", "/api/v1/movies"}, {"GET", "/broken"}, {"GET", "/silent"},
		{"GET", "/no/such/page"}, {"BREW", "/api/v1/movies/one"},
	} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(req.method, req.path, nil))
	}

	body := scrape(t, m)
	has(t, body,
		// Three ids, one series.
		`beacon_http_requests_total{app="prism",method="GET",route="/api/v1/movies/{id}",status="200"} 3`,
		`beacon_http_requests_total{app="prism",method="POST",route="/api/v1/movies",status="201"} 1`,
		`beacon_http_requests_total{app="prism",method="GET",route="/broken",status="500"} 1`,
		// A handler that writes nothing has answered 200.
		`beacon_http_requests_total{app="prism",method="GET",route="/silent",status="200"} 1`,
		// A path nobody serves does not become a label, nor does a made-up method.
		`beacon_http_requests_total{app="prism",method="GET",route="unmatched",status="404"} 1`,
		`beacon_http_requests_total{app="prism",method="other",route="unmatched",status="405"} 1`,
		`beacon_http_response_bytes_total{app="prism",method="GET",route="/api/v1/movies/{id}"} 15`,
		`beacon_http_request_duration_seconds_count{app="prism",method="GET",route="/api/v1/movies/{id}"} 3`,
		`beacon_http_requests_in_flight{app="prism"} 0`,
	)
	for _, leaked := range []string{"movies/one", "no/such/page", "BREW"} {
		if strings.Contains(body, leaked) {
			t.Errorf("%q from a request reached a label", leaked)
		}
	}
}

func TestMiddleware_CountsRequestsInProgressAndLeavesStreamsUntimed(t *testing.T) {
	m := newRegistry()
	entered, release := make(chan struct{}), make(chan struct{})
	r := chi.NewRouter()
	r.Use(m.Middleware)
	r.Get("/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		close(entered)
		<-release
	})
	done := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/events", nil))
		close(done)
	}()
	<-entered
	has(t, scrape(t, m), `beacon_http_requests_in_flight{app="prism"} 1`)
	close(release)
	<-done

	body := scrape(t, m)
	has(t, body,
		`beacon_http_requests_in_flight{app="prism"} 0`,
		`beacon_http_requests_total{app="prism",method="GET",route="/events",status="200"} 1`,
	)
	if strings.Contains(body, `beacon_http_request_duration_seconds_count{app="prism",method="GET",route="/events"}`) {
		t.Error("an event stream was timed as if it were a slow request")
	}
}

func TestLogHandler_CountsWhatIsWrittenByLevel(t *testing.T) {
	m := newRegistry()
	var out strings.Builder
	logger := slog.New(m.LogHandler(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	logger.Debug("not written at this level")
	logger.Info("one")
	logger.With("k", "v").WithGroup("g").Warn("two")
	logger.Error("three")
	logger.Error("four")

	has(t, scrape(t, m),
		`beacon_log_messages_total{app="prism",level="debug"} 0`,
		`beacon_log_messages_total{app="prism",level="info"} 1`,
		`beacon_log_messages_total{app="prism",level="warn"} 1`,
		`beacon_log_messages_total{app="prism",level="error"} 2`,
	)
	if n := strings.Count(out.String(), "\n"); n != 4 {
		t.Errorf("%d lines reached the log; want 4", n)
	}
}

func TestSnapshot_FiguresAndWhatHappensWhenTheyCannotBeRead(t *testing.T) {
	m := newRegistry()
	movies, reads := 3.0, 0
	var fail error
	m.Snapshot("library", func(_ context.Context, s *metrics.Set) error {
		reads++
		s.Gauge("prism_movies", "Movies in the library.", movies, "monitored", "true")
		s.Gauge("prism_movies", "Movies in the library.", 1, "monitored", "false")
		s.Counter("prism_grabs_total", "Releases grabbed.", 40)
		return fail
	})

	body := scrape(t, m)
	has(t, body,
		`prism_movies{app="prism",monitored="true"} 3`,
		`prism_movies{app="prism",monitored="false"} 1`,
		`prism_grabs_total{app="prism"} 40`,
		`# TYPE prism_grabs_total counter`,
		`# TYPE prism_movies gauge`,
		`beacon_metrics_collect_success{app="prism",collector="library"} 1`,
		`beacon_metrics_collect_errors_total{app="prism",collector="library"} 0`,
	)

	// A second scraper a moment later gets the same answer without the
	// queries running again.
	movies = 99
	has(t, scrape(t, m), `prism_movies{app="prism",monitored="true"} 3`)
	if reads != 1 {
		t.Errorf("the figures were read %d times for two scrapes close together; want 1", reads)
	}
}

func TestSnapshot_AFailedReadShowsNothingStale(t *testing.T) {
	for name, read := range map[string]func(context.Context, *metrics.Set) error{
		"an error": func(_ context.Context, s *metrics.Set) error {
			s.Gauge("prism_movies", "Movies.", 3)
			return errors.New("database is locked")
		},
		"a panic": func(context.Context, *metrics.Set) error { panic("nil map") },
		"labels not in pairs": func(_ context.Context, s *metrics.Set) error {
			s.Gauge("prism_movies", "Movies.", 3, "monitored")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newRegistry()
			m.Snapshot("library", read)
			// The very first scrape already says the read failed.
			body := scrape(t, m)
			if !strings.Contains(body, `beacon_metrics_collect_duration_seconds{app="prism",collector="library"}`) {
				t.Error("the first scrape does not say how long the read took")
			}
			has(t, body,
				`beacon_metrics_collect_success{app="prism",collector="library"} 0`,
				`beacon_metrics_collect_errors_total{app="prism",collector="library"} 1`,
			)
			if strings.Contains(body, "prism_movies") {
				t.Error("a figure from a read that failed was shown")
			}
			// The rest of the scrape is still there.
			if !strings.Contains(body, "go_goroutines") {
				t.Error("one failed group took the whole scrape with it")
			}
		})
	}
}

// A read that hangs without heeding its context (a disk call on a dead
// network mount) must cost one scrape its figures, not hold every scrape
// up, and must not pile up one stuck goroutine per scrape.
func TestSnapshot_AReadThatHangsIsGivenUpOn(t *testing.T) {
	defer metrics.SetSnapshotTiming(20*time.Millisecond, 0)()
	m := newRegistry()
	release := make(chan struct{})
	var started atomic.Int32
	m.Snapshot("disk", func(_ context.Context, s *metrics.Set) error {
		if started.Add(1) == 1 {
			<-release // ignores ctx
		}
		s.Gauge("haul_disk_free_bytes", "Free space.", 5)
		return nil
	})

	begin := time.Now()
	body := scrape(t, m)
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("the scrape waited %s for a read that hangs", took)
	}
	has(t, body, `beacon_metrics_collect_success{app="prism",collector="disk"} 0`)
	if !strings.Contains(body, "go_goroutines") {
		t.Error("the hung read took the rest of the scrape with it")
	}

	// While it is still stuck, no second read is started.
	has(t, scrape(t, m), `beacon_metrics_collect_success{app="prism",collector="disk"} 0`)
	if n := started.Load(); n != 1 {
		t.Errorf("%d reads started while the first was still stuck; want 1", n)
	}

	// Once it returns, reading works again.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		body = scrape(t, m)
		if strings.Contains(body, `haul_disk_free_bytes{app="prism"} 5`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reading did not resume after the hung read returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
	has(t, body, `beacon_metrics_collect_success{app="prism",collector="disk"} 1`)
}

func TestGaugeAndRegisterer(t *testing.T) {
	m := newRegistry()
	n := 7.0
	m.Gauge("haul_peers", "Peers connected.", func() float64 { return n })
	has(t, scrape(t, m), `haul_peers{app="prism"} 7`)
	n = 8
	has(t, scrape(t, m), `haul_peers{app="prism"} 8`)
}

func TestDB_ExposesThePool(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(4)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	m := newRegistry()
	m.DB(db, "main")
	has(t, scrape(t, m),
		`beacon_db_max_open_connections{app="prism",db_name="main"} 4`,
		`beacon_db_open_connections{app="prism",db_name="main"} 1`,
		`beacon_db_in_use_connections{app="prism",db_name="main"} 0`,
		`beacon_db_wait_count_total{app="prism",db_name="main"} 0`,
	)
}

// Code that is handed no registry must still work: tests and tools build
// routers without one.
func TestNilRegistryDoesNothing(t *testing.T) {
	var m *metrics.Registry
	called := false
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	m.Middleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !called {
		t.Error("the nil registry's middleware swallowed the request")
	}
	m.DB(nil, "main")
	m.Gauge("x", "x", func() float64 { return 1 })
	m.Snapshot("x", func(context.Context, *metrics.Set) error { return nil })
	if m.Registerer() == nil {
		t.Error("no registerer")
	}
	slog.New(m.LogHandler(slog.NewTextHandler(io.Discard, nil))).Info("still logs")
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/metrics with no registry = %d; want 404", rec.Code)
	}
}
