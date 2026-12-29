package appmetrics_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/beacon-stack/pulse/internal/api"
	"github.com/beacon-stack/pulse/internal/api/ws"
	"github.com/beacon-stack/pulse/internal/appmetrics"
	appconfig "github.com/beacon-stack/pulse/internal/config"
	"github.com/beacon-stack/pulse/internal/core/indexer"
	"github.com/beacon-stack/pulse/internal/core/registry"
	"github.com/beacon-stack/pulse/internal/core/tag"
	"github.com/beacon-stack/pulse/internal/db"
	dbgen "github.com/beacon-stack/pulse/internal/db/generated"
	"github.com/beacon-stack/pulse/internal/events"
	"github.com/beacon-stack/pulse/pkg/metrics"
)

const apiKey = "test-api-key-12345"

// server is Pulse with a database holding two registered apps, two
// indexers and a download client, served the way main wires it.
func server(t *testing.T) (*httptest.Server, *indexer.Manager) {
	t.Helper()
	database, err := db.Open(appconfig.DatabaseConfig{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := db.Migrate(database.SQL); err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, stmt := range []string{
		`INSERT INTO services (id, name, type, api_url, status, last_seen, version) VALUES
			('s1', 'prism', 'media-manager', 'http://prism:8282', 'online', '` + seen.Format(time.RFC3339) + `', '1.4.0'),
			('s2', 'pilot', 'media-manager', 'http://pilot:8383', 'offline', '', '1.3.0'),
			('s3', 'haul', 'download-client', 'http://haul:8484', 'online', '', '0.9.0')`,
		`INSERT INTO indexers (id, name, kind, enabled, url, created_at, updated_at) VALUES
			('i1', 'Alpha', 'torznab', TRUE, 'http://a', '', ''),
			('i2', 'Beta', 'torznab', FALSE, 'http://b', '', '')`,
		`INSERT INTO download_clients (id, name, kind, protocol, enabled, host, port, created_at, updated_at) VALUES
			('d1', 'Haul', 'haul', 'torrent', TRUE, 'haul', 8484, '', '')`,
	} {
		if _, err := database.SQL.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New(metrics.Options{App: "pulse", Version: "test", BuildTime: "now"})
	logger = m.WrapLogger(logger)
	bus := events.New(logger)
	queries := dbgen.New(database.SQL)
	hub := ws.NewHub(logger)
	mgr := indexer.NewManager(queries, bus, logger)
	mgr.Stats().Instrument(m.Registerer())
	m.DB(database.SQL, "main")
	appmetrics.Register(m, appmetrics.Deps{
		DB:             database.SQL,
		WSClients:      hub.Clients,
		SolverBusy:     func() bool { return true },
		SitesInTrouble: func() int { return 2 },
	})

	ts := httptest.NewServer(api.NewRouter(api.RouterConfig{
		Auth:            appconfig.Secret(apiKey),
		Logger:          logger,
		StartTime:       time.Now(),
		RegistryService: registry.NewService(queries, bus, logger),
		IndexerManager:  mgr,
		TagService:      tag.NewService(queries),
		WSHub:           hub,
		Metrics:         m,
	}))
	t.Cleanup(ts.Close)
	return ts, mgr
}

func get(t *testing.T, url string, hdr ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func has(t *testing.T, body string, lines ...string) {
	t.Helper()
	have := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		have[line] = true
	}
	for _, want := range lines {
		if !have[want] {
			name, _, _ := strings.Cut(want, "{")
			var near []string
			for line := range have {
				if strings.HasPrefix(line, name) {
					near = append(near, "  "+line)
				}
			}
			t.Errorf("the scrape has no line\n  %s\nlines about it:\n%s", want, strings.Join(near, "\n"))
		}
	}
}

func TestMetrics_PulseFigures(t *testing.T) {
	ts, mgr := server(t)
	mgr.Stats().RecordSearch(context.Background(), indexer.SearchEvent{IndexerID: "i1", At: time.Now(), Duration: 300 * time.Millisecond, Seeders: []int{5, 0, 9}})
	mgr.Stats().RecordSearch(context.Background(), indexer.SearchEvent{IndexerID: "i1", At: time.Now(), Duration: 40 * time.Second, ErrorKind: "timeout", Challenged: true})
	// A request, so the shared HTTP figures have something to show.
	get(t, ts.URL+"/health")

	code, body := get(t, ts.URL+"/metrics", "X-Api-Key", apiKey)
	if code != http.StatusOK {
		t.Fatalf("/metrics = %d %s", code, body)
	}
	has(t, body,
		`pulse_services{app="pulse",status="online",type="media-manager"} 1`,
		`pulse_services{app="pulse",status="offline",type="media-manager"} 1`,
		`pulse_services{app="pulse",status="online",type="download-client"} 1`,
		`pulse_service_up{app="pulse",service="prism",type="media-manager"} 1`,
		`pulse_service_up{app="pulse",service="pilot",type="media-manager"} 0`,
		`pulse_service_info{app="pulse",service="prism",status="online",type="media-manager",version="1.4.0"} 1`,
		`pulse_service_last_seen_timestamp_seconds{app="pulse",service="prism",type="media-manager"} 1.7984592e+09`,
		`pulse_indexers{app="pulse",enabled="true",kind="torznab"} 1`,
		`pulse_indexers{app="pulse",enabled="false",kind="torznab"} 1`,
		`pulse_indexer_info{app="pulse",enabled="true",indexer="Alpha",indexer_id="i1",kind="torznab"} 1`,
		`pulse_download_clients{app="pulse",enabled="true",kind="haul",protocol="torrent"} 1`,
		`pulse_quality_profiles{app="pulse"} 0`,
		`pulse_indexer_searches_total{app="pulse",indexer_id="i1",outcome="ok"} 1`,
		`pulse_indexer_searches_total{app="pulse",indexer_id="i1",outcome="timeout"} 1`,
		`pulse_indexer_search_results_total{app="pulse",indexer_id="i1"} 3`,
		`pulse_indexer_search_duration_seconds_count{app="pulse",indexer_id="i1"} 2`,
		`pulse_indexer_challenges_total{app="pulse",indexer_id="i1",solved="false"} 1`,
		`pulse_websocket_clients{app="pulse"} 0`,
		`pulse_flaresolverr_busy{app="pulse"} 1`,
		`pulse_sites_failing_challenges{app="pulse"} 2`,
		`beacon_metrics_collect_success{app="pulse",collector="registry"} 1`,
		`beacon_metrics_collect_success{app="pulse",collector="shared"} 1`,
		`beacon_http_requests_total{app="pulse",method="GET",route="/health",status="200"} 1`,
		`beacon_db_open_connections{app="pulse",db_name="main"} 1`,
	)
	// No VPN was configured, so nothing claims to know its state.
	if strings.Contains(body, "pulse_vpn_") {
		t.Error("VPN figures are shown with no VPN configured")
	}
	// The scrape names apps and indexers; it must never carry a secret.
	if strings.Contains(body, apiKey) {
		t.Error("the API key is in the scrape")
	}
}

// /metrics names the apps and indexers in use, so it is behind the gate
// like the rest of the API: an address that is not local gets nothing
// without the key.
func TestMetrics_NeedsTheSameAccessAsTheAPI(t *testing.T) {
	ts, _ := server(t)
	outside := []string{"X-Forwarded-For", "203.0.113.9"}
	if code, body := get(t, ts.URL+"/metrics", outside...); code != http.StatusUnauthorized || strings.Contains(body, "pulse_") {
		t.Errorf("a stranger got %d from /metrics: %.80s", code, body)
	}
	if code, _ := get(t, ts.URL+"/metrics", append(outside, "X-Api-Key", "wrong")...); code != http.StatusUnauthorized {
		t.Errorf("a wrong key got %d from /metrics", code)
	}
	if code, _ := get(t, ts.URL+"/metrics", append(outside, "X-Api-Key", apiKey)...); code != http.StatusOK {
		t.Errorf("the right key got %d from /metrics", code)
	}
	// What Prometheus can send without custom headers: params: {apikey: [...]}.
	if code, _ := get(t, ts.URL+"/metrics?apikey="+apiKey, outside...); code != http.StatusOK {
		t.Errorf("?apikey= got %d from /metrics", code)
	}
	// A scraper on the same machine or network needs no key.
	if code, _ := get(t, ts.URL+"/metrics"); code != http.StatusOK {
		t.Errorf("a local scraper got %d from /metrics", code)
	}
}
