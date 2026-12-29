package notify

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Each way an event can end is counted once, under the route it took.
func TestOutbox_CountsHowEventsEnd(t *testing.T) {
	sent := func(o *Outbox, via, outcome string) float64 {
		return testutil.ToFloat64(o.sent.WithLabelValues(via, outcome))
	}

	t.Run("the app's own channel", func(t *testing.T) {
		o, local := outboxWithLocal(t, nil)
		o.Instrument(prometheus.NewRegistry())
		o.Publish(ev())
		waitFor(t, "local send", func() bool { return local.count() == 1 })
		waitFor(t, "counted", func() bool { return sent(o, "app", "sent") == 1 })
		if sent(o, "pulse", "sent") != 0 || sent(o, "app", "failed") != 0 {
			t.Error("a send through the app's own channel was counted elsewhere too")
		}
	})

	t.Run("through Pulse", func(t *testing.T) {
		hub := &fakeHub{up: true, channels: 2}
		o, _ := outboxWithLocal(t, hub)
		o.Instrument(prometheus.NewRegistry())
		o.Publish(ev())
		waitFor(t, "counted", func() bool { return sent(o, "pulse", "sent") == 1 })
		if sent(o, "app", "sent") != 0 {
			t.Error("an event Pulse took was also counted as sent by the app")
		}
	})

	t.Run("Pulse gone and no channel of its own", func(t *testing.T) {
		hub := &fakeHub{up: true, channels: 1}
		allowLocal(t)
		o := &Outbox{App: "Haul", Store: newStore(t), Hub: func() Hub { return hub }, HoldFor: time.Millisecond}
		reg := prometheus.NewRegistry()
		o.Instrument(reg)
		o.Route(context.Background())
		hub.mu.Lock()
		hub.up = false
		hub.mu.Unlock()
		o.Publish(Event{Type: TypeDownloadProblem, Title: "Stalled: x"})
		waitFor(t, "held", func() bool { return o.Held() == 1 })
		if n, err := testutil.GatherAndCount(reg, "beacon_notifications_held"); err != nil || n != 1 {
			t.Errorf("beacon_notifications_held: %d series, %v", n, err)
		}
		time.Sleep(5 * time.Millisecond)
		o.retry(context.Background())
		if sent(o, "pulse", "dropped") != 1 || sent(o, "pulse", "failed") < 1 {
			t.Errorf("dropped=%v failed=%v; want 1 and at least 1", sent(o, "pulse", "dropped"), sent(o, "pulse", "failed"))
		}
	})

	t.Run("not instrumented", func(t *testing.T) {
		o, local := outboxWithLocal(t, nil)
		o.Publish(ev())
		waitFor(t, "local send", func() bool { return local.count() == 1 })
	})
}
