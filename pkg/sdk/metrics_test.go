package sdk

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestClient_ReportsItsConnectionToPulse(t *testing.T) {
	ts := setupTestServer(t)
	c, err := New(Config{
		PulseURL: ts.URL, APIKey: testAPIKey, ServiceName: "prism", ServiceType: "media-manager",
		APIURL: "http://prism:8282", Version: "1.0.0", HeartbeatInterval: time.Hour, Logger: slog.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Before Instrument a heartbeat is simply not counted.
	if err := c.sendHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}

	reg := prometheus.NewRegistry()
	c.Instrument(reg)
	connected := func() string {
		t.Helper()
		const want = `# HELP beacon_pulse_connected 1 while Pulse took the app's latest heartbeat, 0 after one failed.
# TYPE beacon_pulse_connected gauge
beacon_pulse_connected %s
`
		for _, v := range []string{"0", "1"} {
			if testutil.GatherAndCompare(reg, strings.NewReader(strings.Replace(want, "%s", v, 1)), "beacon_pulse_connected") == nil {
				return v
			}
		}
		t.Fatal("beacon_pulse_connected is neither 0 nor 1")
		return ""
	}
	// Registering counted as the first heartbeat.
	if connected() != "1" {
		t.Error("just registered, but not connected")
	}

	if err := c.sendHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := c.beats.Load()
	if got := testutil.ToFloat64(m.total.WithLabelValues("ok")); got != 1 {
		t.Errorf("%v heartbeats counted ok; want 1", got)
	}

	// Pulse goes away.
	ts.Close()
	if err := c.sendHeartbeat(context.Background()); err == nil {
		t.Fatal("a heartbeat to a closed Pulse succeeded")
	}
	if connected() != "0" || testutil.ToFloat64(m.total.WithLabelValues("failed")) != 1 {
		t.Error("a failed heartbeat left the app looking connected")
	}

	// Shutting down is not Pulse failing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = c.sendHeartbeat(ctx)
	if got := testutil.ToFloat64(m.total.WithLabelValues("failed")); got != 1 {
		t.Errorf("a heartbeat cut short by shutdown was counted as a failure (%v)", got)
	}
}
