// Package appmetrics adds Pulse's own figures to what /metrics serves:
// the apps registered with it, the indexers and download clients it
// shares out, and the VPN. The figures every Beacon app has in common
// (requests, log lines, memory) come from pkg/metrics.
package appmetrics

import (
	"context"
	"database/sql"
	"time"

	"github.com/beacon-stack/pulse/internal/core/gluetun"
	"github.com/beacon-stack/pulse/pkg/metrics"
)

// Deps is where the figures are read from. Anything nil is left out.
type Deps struct {
	DB *sql.DB
	// WSClients is how many browsers hold a live-update connection.
	WSClients func() int
	// SolverBusy reports whether FlareSolverr is working on a challenge.
	SolverBusy func() bool
	// SitesInTrouble is how many indexer sites keep failing their
	// anti-bot challenge.
	SitesInTrouble func() int
	// VPN is the Gluetun control server; nil when no VPN is configured.
	VPN *gluetun.Client
}

// Register adds Pulse's figures to m.
func Register(m *metrics.Registry, d Deps) {
	if d.DB != nil {
		m.Snapshot("registry", func(ctx context.Context, s *metrics.Set) error { return registry(ctx, d.DB, s) })
		m.Snapshot("shared", func(ctx context.Context, s *metrics.Set) error { return shared(ctx, d.DB, s) })
	}
	if d.WSClients != nil {
		m.Gauge("pulse_websocket_clients", "Browsers holding a live-update connection.", func() float64 { return float64(d.WSClients()) })
	}
	if d.SolverBusy != nil {
		m.Gauge("pulse_flaresolverr_busy", "1 while FlareSolverr is solving a site's challenge.", func() float64 { return flag(d.SolverBusy()) })
	}
	if d.SitesInTrouble != nil {
		m.Gauge("pulse_sites_failing_challenges", "Indexer sites whose anti-bot challenge keeps failing.", func() float64 { return float64(d.SitesInTrouble()) })
	}
	if d.VPN != nil {
		m.Snapshot("vpn", func(ctx context.Context, s *metrics.Set) error {
			status, err := d.VPN.Status(ctx)
			if err != nil {
				return err
			}
			s.Gauge("pulse_vpn_reachable", "1 when the VPN's control server answers.", flag(status.Reachable))
			s.Gauge("pulse_vpn_connected", "1 when the VPN tunnel is up.", flag(status.Connected))
			s.Gauge("pulse_vpn_port_forwarded", "The port the VPN forwards, 0 when none.", float64(status.PortForwarded))
			return nil
		})
	}
}

func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

func yesNo(on bool) string {
	if on {
		return "true"
	}
	return "false"
}

// registry counts the apps registered with Pulse and says, one by one,
// whether each is answering.
func registry(ctx context.Context, db *sql.DB, s *metrics.Set) error {
	rows, err := db.QueryContext(ctx, `SELECT name, type, status, last_seen, version FROM services ORDER BY name, type`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type key struct{ kind, status string }
	counts := map[key]int{}
	for rows.Next() {
		var name, kind, status, lastSeen, version string
		if err := rows.Scan(&name, &kind, &status, &lastSeen, &version); err != nil {
			return err
		}
		counts[key{kind, status}]++
		s.Gauge("pulse_service_up", "1 when a registered app's last health check found it online.", flag(status == "online"), "service", name, "type", kind)
		s.Gauge("pulse_service_info", "Always 1; the labels give a registered app's status and version.", 1, "service", name, "type", kind, "status", status, "version", version)
		if t, err := time.Parse(time.RFC3339, lastSeen); err == nil {
			s.Gauge("pulse_service_last_seen_timestamp_seconds", "When a registered app last sent a heartbeat, in Unix time.", float64(t.Unix()), "service", name, "type", kind)
		}
	}
	for k, n := range counts {
		s.Gauge("pulse_services", "Apps registered with Pulse, by type and status.", float64(n), "type", k.kind, "status", k.status)
	}
	return rows.Err()
}

// shared counts what Pulse hands out to the apps.
func shared(ctx context.Context, db *sql.DB, s *metrics.Set) error {
	rows, err := db.QueryContext(ctx, `SELECT id, name, kind, enabled FROM indexers ORDER BY name`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type key struct {
		kind    string
		enabled bool
	}
	counts := map[key]int{}
	for rows.Next() {
		var id, name, kind string
		var enabled bool
		if err := rows.Scan(&id, &name, &kind, &enabled); err != nil {
			return err
		}
		counts[key{kind, enabled}]++
		// The search counters are labelled by id, which never changes;
		// this gives the id its name.
		s.Gauge("pulse_indexer_info", "Always 1; names the indexer behind an indexer_id.", 1, "indexer_id", id, "indexer", name, "kind", kind, "enabled", yesNo(enabled))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for k, n := range counts {
		s.Gauge("pulse_indexers", "Indexers set up, by kind and whether they are switched on.", float64(n), "kind", k.kind, "enabled", yesNo(k.enabled))
	}

	clients, err := db.QueryContext(ctx, `SELECT kind, protocol, enabled, COUNT(*) FROM download_clients GROUP BY kind, protocol, enabled`)
	if err != nil {
		return err
	}
	defer func() { _ = clients.Close() }()
	for clients.Next() {
		var kind, protocol string
		var enabled bool
		var n int
		if err := clients.Scan(&kind, &protocol, &enabled, &n); err != nil {
			return err
		}
		s.Gauge("pulse_download_clients", "Download clients set up, by kind, protocol and whether they are switched on.", float64(n), "kind", kind, "protocol", protocol, "enabled", yesNo(enabled))
	}
	if err := clients.Err(); err != nil {
		return err
	}

	for _, count := range []struct{ name, help, query string }{
		{"pulse_quality_profiles", "Quality profiles shared with the apps.", `SELECT COUNT(*) FROM quality_profiles`},
		{"pulse_indexer_assignments", "Indexers handed to apps, counted once per app.", `SELECT COUNT(*) FROM indexer_assignments`},
	} {
		var n int
		if err := db.QueryRowContext(ctx, count.query).Scan(&n); err != nil {
			return err
		}
		s.Gauge(count.name, count.help, float64(n))
	}
	return nil
}
