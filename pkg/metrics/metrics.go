// Package metrics is what every Beacon app serves at /metrics: the
// app's internal counts and timings in the Prometheus text format, for
// Prometheus or anything else that reads it.
//
// Every app exposes the same core, under the same names, so one
// dashboard or alert works for all of them:
//
//   - beacon_build_info: version, build time and Go version
//   - beacon_http_*: requests by method, route and status, how long they
//     took, how many are in progress, bytes answered
//   - beacon_log_messages_total: log lines by level, so a rise in errors
//     can be alerted on without reading the log
//   - beacon_db_*: the database connection pool
//   - beacon_metrics_collect_*: whether the app's own figures could be
//     read at the last scrape
//   - go_* and process_*: memory, goroutines, garbage collection, CPU,
//     open files, start time
//
// Each app adds its own figures, named after the app (prism_movies,
// haul_torrents). Every metric carries the label app="<name>". That
// label is taken: a metric of an app's own cannot have a label called
// app.
//
// A nil *Registry is usable and does nothing, so code that takes one
// needs no "is metrics on" check and tests can leave it out.
package metrics

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Options says whose metrics these are.
type Options struct {
	// App is the app's name in lower case ("prism"). It becomes the app
	// label on every metric.
	App string
	// Version and BuildTime are the ones the System page shows.
	Version   string
	BuildTime string
}

// Registry holds an app's metrics.
type Registry struct {
	gatherer *prometheus.Registry
	reg      prometheus.Registerer
	logger   *slog.Logger

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	size     *prometheus.CounterVec
	inFlight prometheus.Gauge
	logged   *prometheus.CounterVec
}

// New creates the registry for an app, with the core every app shares.
func New(opts Options) *Registry {
	gatherer := prometheus.NewRegistry()
	reg := prometheus.WrapRegistererWith(prometheus.Labels{"app": opts.App}, gatherer)
	m := &Registry{gatherer: gatherer, reg: reg}

	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "beacon_build_info",
		Help: "Always 1; the labels say which build is running.",
	}, []string{"version", "build_time", "go_version"})
	build.WithLabelValues(opts.Version, opts.BuildTime, runtime.Version()).Set(1)

	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "beacon_http_requests_total",
		Help: "HTTP requests answered, by method, route and status code.",
	}, []string{"method", "route", "status"})
	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "beacon_http_request_duration_seconds",
		Help:    "How long HTTP requests took to answer. Connections kept open on purpose (WebSockets, event streams) are left out.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	}, []string{"method", "route"})
	m.size = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "beacon_http_response_bytes_total",
		Help: "Bytes written in HTTP answers, by method and route.",
	}, []string{"method", "route"})
	m.inFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "beacon_http_requests_in_flight",
		Help: "HTTP requests being handled right now, open WebSockets and event streams included.",
	})
	m.logged = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "beacon_log_messages_total",
		Help: "Log lines written, by level.",
	}, []string{"level"})
	// Every level is present from the start, so "no errors yet" reads as
	// 0 rather than as a missing series.
	for _, level := range []string{"debug", "info", "warn", "error"} {
		m.logged.WithLabelValues(level)
	}

	reg.MustRegister(build, m.requests, m.duration, m.size, m.inFlight, m.logged)
	return m
}

// Registerer is where an app registers counters, gauges and histograms
// of its own that it updates as things happen. Each gets the app label.
func (m *Registry) Registerer() prometheus.Registerer {
	if m == nil {
		return prometheus.NewRegistry()
	}
	return m.reg
}

// Handler serves the metrics. It carries no access check of its own:
// mount it behind the app's, since the figures describe the library and
// what the app is doing.
func (m *Registry) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	opts := promhttp.HandlerOpts{
		// One figure that cannot be read does not take the rest away.
		ErrorHandling: promhttp.ContinueOnError,
		Timeout:       20 * time.Second,
	}
	if m.logger != nil {
		opts.ErrorLog = slog.NewLogLogger(m.logger.Handler(), slog.LevelWarn)
	}
	return promhttp.HandlerFor(m.gatherer, opts)
}

// Middleware counts and times HTTP requests. Mount it with r.Use on a
// chi router, before the middleware that turns a panic into a 500, so
// that answer is counted too.
//
// The route label is the pattern the request matched
// ("/api/v1/movies/{id}"), never the path, so the number of series stays
// fixed however many ids are asked for. A request no route matched is
// "unmatched".
func (m *Registry) Middleware(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := chimiddleware.NewWrapResponseWriter(w, r.ProtoMajor)
		m.inFlight.Inc()
		defer func() {
			m.inFlight.Dec()
			route := "unmatched"
			if rc := chi.RouteContext(r.Context()); rc != nil {
				if pattern := rc.RoutePattern(); pattern != "" {
					route = pattern
				}
			}
			method := knownMethod(r.Method)
			status := ww.Status()
			if status == 0 {
				// The handler wrote nothing: net/http answers 200.
				status = http.StatusOK
			}
			m.requests.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
			m.size.WithLabelValues(method, route).Add(float64(ww.BytesWritten()))
			if !keptOpen(r, ww, status) {
				m.duration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
			}
		}()
		next.ServeHTTP(ww, r)
	})
}

// knownMethod keeps the method label to the methods HTTP has: a client
// can send any word there, and each new one would be a new series.
func knownMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	}
	return "other"
}

// keptOpen reports a connection held open on purpose, whose length says
// nothing about how fast the app is.
func keptOpen(r *http.Request, w http.ResponseWriter, status int) bool {
	if status == http.StatusSwitchingProtocols || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return true
	}
	return strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")
}

// DB exposes a database's connection pool as beacon_db_*: connections
// open, in use and idle, and how often and how long callers waited for
// one. name tells two databases of one app apart ("main").
func (m *Registry) DB(db *sql.DB, name string) {
	if m == nil || db == nil {
		return
	}
	m.reg.MustRegister(&dbStats{db: db, name: name})
}

type dbStats struct {
	db   *sql.DB
	name string
}

// The pool's figures, in the order Collect sends them.
var dbDescs = []struct {
	desc *prometheus.Desc
	kind prometheus.ValueType
	read func(sql.DBStats) float64
}{
	{dbDesc("max_open_connections", "Most connections the pool may open; 0 is no limit."), prometheus.GaugeValue, func(s sql.DBStats) float64 { return float64(s.MaxOpenConnections) }},
	{dbDesc("open_connections", "Connections open, in use or idle."), prometheus.GaugeValue, func(s sql.DBStats) float64 { return float64(s.OpenConnections) }},
	{dbDesc("in_use_connections", "Connections running a query right now."), prometheus.GaugeValue, func(s sql.DBStats) float64 { return float64(s.InUse) }},
	{dbDesc("idle_connections", "Connections open and waiting for work."), prometheus.GaugeValue, func(s sql.DBStats) float64 { return float64(s.Idle) }},
	{dbDesc("wait_count_total", "Times a caller had to wait for a connection."), prometheus.CounterValue, func(s sql.DBStats) float64 { return float64(s.WaitCount) }},
	{dbDesc("wait_duration_seconds_total", "Time callers spent waiting for a connection."), prometheus.CounterValue, func(s sql.DBStats) float64 { return s.WaitDuration.Seconds() }},
	{dbDesc("closed_max_idle_total", "Connections closed because the idle limit was reached."), prometheus.CounterValue, func(s sql.DBStats) float64 { return float64(s.MaxIdleClosed) }},
	{dbDesc("closed_max_lifetime_total", "Connections closed because they reached their maximum age."), prometheus.CounterValue, func(s sql.DBStats) float64 { return float64(s.MaxLifetimeClosed) }},
}

func dbDesc(name, help string) *prometheus.Desc {
	return prometheus.NewDesc("beacon_db_"+name, help, []string{"db_name"}, nil)
}

func (d *dbStats) Describe(ch chan<- *prometheus.Desc) {
	for _, f := range dbDescs {
		ch <- f.desc
	}
}

func (d *dbStats) Collect(ch chan<- prometheus.Metric) {
	stats := d.db.Stats()
	for _, f := range dbDescs {
		ch <- prometheus.MustNewConstMetric(f.desc, f.kind, f.read(stats), d.name)
	}
}

// WrapLogger returns the app's logger with every line it writes counted
// by level, and from then on tells that logger when figures cannot be
// read. Call it once, as soon as the logger exists, and use what it
// returns everywhere.
func (m *Registry) WrapLogger(logger *slog.Logger) *slog.Logger {
	if m == nil || logger == nil {
		return logger
	}
	counted := slog.New(m.LogHandler(logger.Handler()))
	m.logger = counted
	return counted
}

// LogHandler counts the log lines that pass through, by level, and
// hands each on unchanged. Most apps want WrapLogger.
func (m *Registry) LogHandler(next slog.Handler) slog.Handler {
	if m == nil {
		return next
	}
	return &countingHandler{next: next, logged: m.logged}
}

type countingHandler struct {
	next   slog.Handler
	logged *prometheus.CounterVec
}

func (h *countingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *countingHandler) Handle(ctx context.Context, r slog.Record) error {
	h.logged.WithLabelValues(levelName(r.Level)).Inc()
	return h.next.Handle(ctx, r)
}

func (h *countingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &countingHandler{next: h.next.WithAttrs(attrs), logged: h.logged}
}

func (h *countingHandler) WithGroup(name string) slog.Handler {
	return &countingHandler{next: h.next.WithGroup(name), logged: h.logged}
}

func levelName(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "error"
	case level >= slog.LevelWarn:
		return "warn"
	case level >= slog.LevelInfo:
		return "info"
	}
	return "debug"
}

// Gauge exposes one figure read when the metrics are asked for. read
// must be quick and safe to call from any goroutine.
func (m *Registry) Gauge(name, help string, read func() float64) {
	if m == nil {
		return
	}
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, read))
}

// Set is what a Snapshot fills in.
type Set struct {
	metrics []prometheus.Metric
	err     error
}

// Gauge adds a figure that can go up and down. labels are name, value
// pairs: s.Gauge("prism_movies", "Movies in the library.", 12, "monitored", "true").
func (s *Set) Gauge(name, help string, value float64, labels ...string) {
	s.add(prometheus.GaugeValue, name, help, value, labels)
}

// Counter adds a figure that only ever grows while the app runs (or for
// good, when it is read from the database).
func (s *Set) Counter(name, help string, value float64, labels ...string) {
	s.add(prometheus.CounterValue, name, help, value, labels)
}

func (s *Set) add(kind prometheus.ValueType, name, help string, value float64, labels []string) {
	if len(labels)%2 != 0 {
		s.fail(name + ": labels must be name, value pairs")
		return
	}
	names := make([]string, 0, len(labels)/2)
	values := make([]string, 0, len(labels)/2)
	for i := 0; i < len(labels); i += 2 {
		names = append(names, labels[i])
		values = append(values, labels[i+1])
	}
	metric, err := prometheus.NewConstMetric(prometheus.NewDesc(name, help, names, nil), kind, value, values...)
	if err != nil {
		s.fail(name + ": " + err.Error())
		return
	}
	s.metrics = append(s.metrics, metric)
}

func (s *Set) fail(text string) {
	if s.err == nil {
		s.err = errText(text)
	}
}

type errText string

func (e errText) Error() string { return string(e) }

// How a Snapshot is read: not for longer than snapshotTimeout, and not
// more often than snapshotEvery however many scrapers ask.
var (
	snapshotTimeout = 10 * time.Second
	snapshotEvery   = 10 * time.Second
)

// Snapshot exposes figures that are worked out when the metrics are
// asked for, typically counted from the database: how many movies, how
// long the queue is. name says which group this is in
// beacon_metrics_collect_success and in the log.
//
// read fills the Set. If it returns an error, what the Set holds is
// dropped, the previous answer is not repeated (a stale count would
// look current), and beacon_metrics_collect_success{collector=name}
// reads 0. The answer is kept for ten seconds, so several scrapers do
// not each run the queries.
//
// A read gets ten seconds. One that takes longer is given up on, even
// if it ignores ctx, and no new read starts until it has returned.
func (m *Registry) Snapshot(name string, read func(ctx context.Context, s *Set) error) {
	if m == nil {
		return
	}
	m.reg.MustRegister(&snapshot{name: name, read: read, m: m, now: time.Now})
}

type snapshot struct {
	name string
	read func(ctx context.Context, s *Set) error
	m    *Registry
	now  func() time.Time

	mu      sync.Mutex
	at      time.Time
	metrics []prometheus.Metric
	// How the latest read went, and how many have failed.
	failed bool
	errors float64
	took   time.Duration
	// stuck is the read that outlived its time limit, until it returns.
	// No other is started meanwhile, so a dead network mount costs one
	// goroutine, not one per scrape.
	stuck chan struct{}
}

// A snapshot reports on itself in the same scrape as its figures, so a
// read that failed is never shown as working.
var (
	collectOK = prometheus.NewDesc("beacon_metrics_collect_success",
		"1 when a group of the app's own figures was read at the last scrape, 0 when reading it failed.", []string{"collector"}, nil)
	collectErrors = prometheus.NewDesc("beacon_metrics_collect_errors_total",
		"Times a group of the app's own figures could not be read.", []string{"collector"}, nil)
	collectTook = prometheus.NewDesc("beacon_metrics_collect_duration_seconds",
		"How long the last read of a group of the app's own figures took.", []string{"collector"}, nil)
)

// Describe sends nothing: what a snapshot holds is only known once it
// is read, which makes this an "unchecked" collector.
func (c *snapshot) Describe(chan<- *prometheus.Desc) {}

func (c *snapshot) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || c.now().Sub(c.at) >= snapshotEvery {
		c.refresh()
	}
	for _, metric := range c.metrics {
		ch <- metric
	}
	ok := 1.0
	if c.failed {
		ok = 0
	}
	ch <- prometheus.MustNewConstMetric(collectOK, prometheus.GaugeValue, ok, c.name)
	ch <- prometheus.MustNewConstMetric(collectErrors, prometheus.CounterValue, c.errors, c.name)
	ch <- prometheus.MustNewConstMetric(collectTook, prometheus.GaugeValue, c.took.Seconds(), c.name)
}

func (c *snapshot) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), snapshotTimeout)
	defer cancel()
	start := c.now()
	set, err := c.bounded(ctx)
	c.at = c.now()
	c.took = c.at.Sub(start)
	c.failed = err != nil
	if err != nil {
		c.metrics = nil
		c.errors++
		if c.m.logger != nil {
			c.m.logger.Warn("metrics: figures could not be read", "collector", c.name, "error", err)
		}
		return
	}
	c.metrics = set.metrics
}

// bounded runs the read and stops waiting for it when its time is up,
// whether or not the read heeds its context: a disk call on a mount that
// has gone away does not, and would otherwise hold up the whole scrape.
func (c *snapshot) bounded(ctx context.Context) (*Set, error) {
	if c.stuck != nil {
		select {
		case <-c.stuck:
			c.stuck = nil
		default:
			return nil, errText("the previous read has still not returned")
		}
	}
	type result struct {
		set *Set
		err error
	}
	done := make(chan struct{})
	out := make(chan result, 1)
	go func() {
		defer close(done)
		set := &Set{}
		err := c.run(ctx, set)
		if err == nil {
			err = set.err
		}
		out <- result{set, err}
	}()
	select {
	case r := <-out:
		return r.set, r.err
	case <-ctx.Done():
		c.stuck = done
		return nil, fmt.Errorf("gave up after %s", snapshotTimeout)
	}
}

// run calls read, turning a panic into an error: a scrape must not be
// able to take the app down.
func (c *snapshot) run(ctx context.Context, set *Set) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return c.read(ctx, set)
}
