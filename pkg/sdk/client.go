// Package sdk provides a Go client for ecosystem services to register with
// Pulse, send heartbeats, discover peers, and pull managed resources
// (indexers, download clients, quality profiles, shared settings).
//
// Usage:
//
//	client, err := sdk.New(sdk.Config{
//	    PulseURL: "http://pulse:9696",
//	    APIKey:         "your-api-key",
//	    ServiceName:    "prism",
//	    ServiceType:    "media-manager",
//	    APIURL:         "http://prism:8282",
//	    HealthURL:      "http://prism:8282/health",
//	    Version:        "0.1.0",
//	    Capabilities:   []string{"supports_torrent", "supports_usenet"},
//	})
//	defer client.Close()
//
// The client auto-registers on creation and sends heartbeats at a configurable
// interval. Call Discover/Config methods to query the control plane.
package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/beacon-stack/pulse/pkg/notify"
)

// Config holds the settings for connecting to Pulse.
type Config struct {
	// PulseURL is the base URL of the Pulse instance (e.g. "http://pulse:9696").
	PulseURL string

	// APIKey is the Pulse API key for authentication.
	APIKey string

	// ServiceName is the name this service registers under (e.g. "prism").
	ServiceName string

	// ServiceType categorizes the service (e.g. "media-manager", "download-client").
	ServiceType string

	// APIURL is the URL where this service's API is reachable.
	APIURL string

	// HealthURL is the URL for health checks. Optional.
	HealthURL string

	// Version is the service version string. Optional.
	Version string

	// Capabilities declares what this service supports. Optional.
	Capabilities []string

	// ServiceAPIKey is this service's own API key, shared during registration
	// so other services that discover it via Pulse can authenticate. Optional.
	ServiceAPIKey string

	// HeartbeatInterval controls how often heartbeats are sent. Default: 30s.
	HeartbeatInterval time.Duration

	// Logger is an optional structured logger. Falls back to slog.Default().
	Logger *slog.Logger

	// HTTPClient is an optional custom HTTP client. Falls back to http.DefaultClient.
	HTTPClient *http.Client
}

// Client is the Pulse SDK client. Create one with New().
type Client struct {
	cfg       Config
	serviceID string
	client    *http.Client
	logger    *slog.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup

	// beats is set by Instrument; the heartbeat loop reads it.
	beats atomic.Pointer[heartbeatMetrics]
}

type heartbeatMetrics struct {
	total *prometheus.CounterVec
	// last is when Pulse last took a heartbeat, in Unix seconds.
	last atomic.Int64
	// ok is 1 while the latest heartbeat was taken.
	ok atomic.Int32
}

// Instrument exposes the connection to Pulse as metrics, the same in
// every app: beacon_pulse_connected (1 while the latest heartbeat was
// taken), beacon_pulse_last_heartbeat_timestamp_seconds, and
// beacon_pulse_heartbeats_total by outcome. Call it once, right after
// the client is made; registering counts as the first heartbeat. reg is
// the app's metrics.Registry.Registerer().
func (c *Client) Instrument(reg prometheus.Registerer) {
	m := &heartbeatMetrics{total: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "beacon_pulse_heartbeats_total",
		Help: "Heartbeats sent to Pulse, by outcome (ok, failed).",
	}, []string{"outcome"})}
	m.total.WithLabelValues("ok")
	m.total.WithLabelValues("failed")
	m.ok.Store(1)
	m.last.Store(time.Now().Unix())
	reg.MustRegister(m.total,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "beacon_pulse_connected",
			Help: "1 while Pulse took the app's latest heartbeat, 0 after one failed.",
		}, func() float64 { return float64(m.ok.Load()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "beacon_pulse_last_heartbeat_timestamp_seconds",
			Help: "When Pulse last took a heartbeat from the app, in Unix time.",
		}, func() float64 { return float64(m.last.Load()) }),
	)
	c.beats.Store(m)
}

// beat records how a heartbeat went.
func (c *Client) beat(err error) {
	m := c.beats.Load()
	if m == nil {
		return
	}
	if err != nil {
		m.total.WithLabelValues("failed").Inc()
		m.ok.Store(0)
		return
	}
	m.total.WithLabelValues("ok").Inc()
	m.ok.Store(1)
	m.last.Store(time.Now().Unix())
}

// New creates a new SDK client, registers the service with Pulse,
// and starts the heartbeat loop. Call Close() to stop the heartbeat and
// deregister (optional).
func New(cfg Config) (*Client, error) {
	if cfg.PulseURL == "" {
		return nil, fmt.Errorf("sdk: PulseURL is required")
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("sdk: APIKey is required")
	}
	if cfg.ServiceName == "" {
		return nil, fmt.Errorf("sdk: ServiceName is required")
	}
	if cfg.ServiceType == "" {
		return nil, fmt.Errorf("sdk: ServiceType is required")
	}
	if cfg.APIURL == "" {
		return nil, fmt.Errorf("sdk: APIURL is required")
	}

	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}

	c := &Client{
		cfg:    cfg,
		client: cfg.HTTPClient,
		logger: cfg.Logger,
	}

	// Register
	svc, err := c.register(context.Background())
	if err != nil {
		return nil, fmt.Errorf("sdk: registration failed: %w", err)
	}
	c.serviceID = svc.ID
	c.logger.Info("sdk: registered with pulse",
		"service_id", svc.ID,
		"name", svc.Name,
		"type", svc.Type,
	)

	// Start heartbeat
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.wg.Add(1)
	go c.heartbeatLoop(ctx)

	return c, nil
}

// NewWithRetry creates a client that retries registration with exponential
// backoff. It tries up to 6 times over ~2 minutes (2s, 4s, 8s, 16s, 32s,
// 32s). If Pulse is not configured (empty URL), returns nil immediately.
// If all attempts fail, returns nil and an error — the caller should
// continue in standalone mode.
func NewWithRetry(cfg Config) (*Client, error) {
	if cfg.PulseURL == "" {
		return nil, nil
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	const maxAttempts = 6
	wait := 2 * time.Second
	maxWait := 32 * time.Second

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		c, err := New(cfg)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if attempt < maxAttempts {
			cfg.Logger.Info("sdk: pulse unavailable, retrying",
				"attempt", attempt,
				"next_retry", wait,
				"error", err,
			)
			time.Sleep(wait)
			wait *= 2
			if wait > maxWait {
				wait = maxWait
			}
		}
	}

	cfg.Logger.Warn("sdk: pulse registration failed after retries, running standalone",
		"attempts", maxAttempts,
		"error", lastErr,
	)
	return nil, lastErr
}

// ServiceID returns the ID assigned by Pulse during registration.
func (c *Client) ServiceID() string {
	return c.serviceID
}

// Close stops the heartbeat loop. It does NOT deregister — the service
// remains registered so Pulse can track it went offline via health checks.
func (c *Client) Close() {
	c.cancel()
	c.wg.Wait()
}

// Deregister stops the heartbeat and removes this service from Pulse.
func (c *Client) Deregister(ctx context.Context) error {
	c.Close()
	return c.doRequest(ctx, "DELETE", fmt.Sprintf("/api/v1/services/%s", c.serviceID), nil, nil)
}

// Discovery

// Service represents a registered service returned by discovery queries.
type Service struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	APIURL       string   `json:"api_url"`
	HealthURL    string   `json:"health_url"`
	Version      string   `json:"version"`
	Status       string   `json:"status"`
	LastSeen     string   `json:"last_seen"`
	Registered   string   `json:"registered"`
	Capabilities []string `json:"capabilities"`
	// APIKey is the sibling's own API key, returned by Pulse's
	// discovery endpoints so a service holding a valid Pulse API
	// key can make authenticated server-to-server calls into peers
	// without each user wiring per-service credentials. Empty when
	// the service registered without ServiceAPIKey set.
	APIKey string `json:"api_key,omitempty"`
}

// DiscoverByType returns all services of a given type (e.g. "download-client").
func (c *Client) DiscoverByType(ctx context.Context, serviceType string) ([]Service, error) {
	var out []Service
	err := c.doRequest(ctx, "GET", "/api/v1/services/discover?type="+url.QueryEscape(serviceType), nil, &out)
	return out, err
}

// DiscoverByCapability returns all services declaring a given capability.
func (c *Client) DiscoverByCapability(ctx context.Context, capability string) ([]Service, error) {
	var out []Service
	err := c.doRequest(ctx, "GET", "/api/v1/services/discover?capability="+url.QueryEscape(capability), nil, &out)
	return out, err
}

// DiscoverAll returns all registered services.
func (c *Client) DiscoverAll(ctx context.Context) ([]Service, error) {
	var out []Service
	err := c.doRequest(ctx, "GET", "/api/v1/services", nil, &out)
	return out, err
}

// Indexers

// Indexer represents an indexer assigned to this service.
type Indexer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Enabled   bool   `json:"enabled"`
	Priority  int    `json:"priority"`
	URL       string `json:"url"`
	Settings  string `json:"settings"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// MyIndexers returns the indexers assigned to this service by Pulse.
func (c *Client) MyIndexers(ctx context.Context) ([]Indexer, error) {
	var out []Indexer
	err := c.doRequest(ctx, "GET", fmt.Sprintf("/api/v1/services/%s/indexers", c.serviceID), nil, &out)
	return out, err
}

// Download Clients

// DownloadClient represents a centrally managed download client.
type DownloadClient struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`     // qbittorrent, deluge, transmission, sabnzbd, nzbget
	Protocol string `json:"protocol"` // torrent, usenet
	Enabled  bool   `json:"enabled"`
	Priority int    `json:"priority"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	UseSSL   bool   `json:"use_ssl"`
	Username string `json:"username"`
	// Password and APIKey are what the client needs to let the app in.
	// Pulse sends them only to callers using its API key. APIKey is set
	// for download clients that are themselves registered with Pulse
	// (Haul): it is the key they registered.
	Password  string `json:"password,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
	Category  string `json:"category"`
	Directory string `json:"directory"`
	Settings  string `json:"settings"`
}

// MyDownloadClients returns download clients available to this service.
func (c *Client) MyDownloadClients(ctx context.Context) ([]DownloadClient, error) {
	var out []DownloadClient
	err := c.doRequest(ctx, "GET", "/api/v1/download-clients", nil, &out)
	return out, err
}

// Quality Profiles

// QualityProfile represents a centrally managed quality profile pushed from Pulse.
// The JSON blob fields (CutoffJSON, QualitiesJSON, UpgradeUntilJSON) are opaque
// to Pulse — consumers parse them into their own domain types.
type QualityProfile struct {
	ID                   string  `json:"id"`
	Name                 string  `json:"name"`
	CutoffJSON           string  `json:"cutoff_json"`
	QualitiesJSON        string  `json:"qualities_json"`
	UpgradeAllowed       bool    `json:"upgrade_allowed"`
	UpgradeUntilJSON     *string `json:"upgrade_until_json,omitempty"`
	MinCustomFormatScore int     `json:"min_custom_format_score"`
	UpgradeUntilCFScore  int     `json:"upgrade_until_cf_score"`
	CreatedAt            string  `json:"created_at"`
	UpdatedAt            string  `json:"updated_at"`
}

// MyQualityProfiles returns quality profiles available to this service.
// Services call this on their sync loop to receive centrally managed profiles.
func (c *Client) MyQualityProfiles(ctx context.Context) ([]QualityProfile, error) {
	var out []QualityProfile
	err := c.doRequest(ctx, "GET", "/api/v1/quality-profiles", nil, &out)
	return out, err
}

// Shared Media Handling Settings

// SharedSettings is the filesystem/handling settings that apply uniformly
// across all media-manager services. Services overlay these onto their local
// media_management row on every sync tick.
type SharedSettings struct {
	ColonReplacement    string `json:"colon_replacement"`
	ImportExtraFiles    bool   `json:"import_extra_files"`
	ExtraFileExtensions string `json:"extra_file_extensions"`
	RenameFiles         bool   `json:"rename_files"`
	UpdatedAt           string `json:"updated_at"`
}

// MySharedSettings returns the shared media handling settings from Pulse.
func (c *Client) MySharedSettings(ctx context.Context) (*SharedSettings, error) {
	var out SharedSettings
	if err := c.doRequest(ctx, "GET", "/api/v1/shared-settings", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Internal

func (c *Client) register(ctx context.Context) (*Service, error) {
	body := map[string]any{
		"name":         c.cfg.ServiceName,
		"type":         c.cfg.ServiceType,
		"api_url":      c.cfg.APIURL,
		"health_url":   c.cfg.HealthURL,
		"version":      c.cfg.Version,
		"capabilities": c.cfg.Capabilities,
	}
	if c.cfg.ServiceAPIKey != "" {
		body["api_key"] = c.cfg.ServiceAPIKey
	}
	var svc Service
	if err := c.doRequest(ctx, "POST", "/api/v1/services/register", body, &svc); err != nil {
		return nil, err
	}
	return &svc, nil
}

func (c *Client) heartbeatLoop(ctx context.Context) {
	defer c.wg.Done()

	interval := c.cfg.HeartbeatInterval
	maxInterval := 5 * time.Minute
	consecutiveFailures := 0

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.sendHeartbeat(ctx); err != nil {
				consecutiveFailures++
				c.logger.Warn("sdk: heartbeat failed",
					"error", err,
					"consecutive_failures", consecutiveFailures,
					"next_interval", interval,
				)

				// After 5 consecutive failures, try re-registering in case
				// Pulse restarted and lost our registration.
				if consecutiveFailures == 5 {
					c.logger.Info("sdk: attempting re-registration after persistent heartbeat failures")
					if svc, rerr := c.register(ctx); rerr == nil {
						c.serviceID = svc.ID
						c.logger.Info("sdk: re-registered with pulse", "service_id", svc.ID)
						consecutiveFailures = 0
						interval = c.cfg.HeartbeatInterval
						ticker.Reset(interval)
						continue
					}
				}

				// Exponential backoff: 30s → 45s → 67s → ... → 5m cap
				interval = time.Duration(float64(interval) * 1.5)
				if interval > maxInterval {
					interval = maxInterval
				}
				ticker.Reset(interval)
			} else {
				if consecutiveFailures > 0 {
					c.logger.Info("sdk: heartbeat recovered",
						"after_failures", consecutiveFailures,
					)
				}
				consecutiveFailures = 0
				if interval != c.cfg.HeartbeatInterval {
					interval = c.cfg.HeartbeatInterval
					ticker.Reset(interval)
				}
			}
		}
	}
}

func (c *Client) sendHeartbeat(ctx context.Context) error {
	err := c.doRequest(ctx, "PUT", fmt.Sprintf("/api/v1/services/%s/heartbeat", c.serviceID), nil, nil)
	if ctx.Err() == nil {
		// A heartbeat cut short by shutdown says nothing about Pulse.
		c.beat(err)
	}
	return err
}

func (c *Client) doRequest(ctx context.Context, method, path string, body any, result any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.cfg.PulseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("X-Api-Key", c.cfg.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == 204 {
		return nil
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	if result != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, result); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}

	return nil
}

// Notifications

// NotifyHub returns Pulse as a notify.Hub, for an app's notify.Outbox:
// events handed to it are broadcast on Pulse's channels.
func (c *Client) NotifyHub() notify.Hub { return notifyHub{c} }

type notifyHub struct{ c *Client }

func (h notifyHub) Notify(ctx context.Context, e notify.Event) error {
	return h.c.doRequest(ctx, http.MethodPost, "/api/v1/notifications/send", e, nil)
}

func (h notifyHub) Channels(ctx context.Context) (int, error) {
	var st struct {
		Enabled int `json:"enabled"`
	}
	if err := h.c.doRequest(ctx, http.MethodGet, "/api/v1/notifications/status", nil, &st); err != nil {
		return 0, err
	}
	return st.Enabled, nil
}
