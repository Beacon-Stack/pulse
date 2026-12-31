package log

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Repeats keeps a failure that comes back every cycle from filling the
// log. An indexer that is down fails every RSS sync; said the same way
// each time, it buries everything else and still does not say when it
// started or ended.
//
// For each key (one indexer, one download client):
//
//   - the first failure is logged at WARN;
//   - while it keeps failing, each failure is logged at DEBUG, and once
//     every Remind at WARN with how often and for how long;
//   - the first success after it is logged at INFO, with the same.
//
// A success that follows a success logs nothing.
type Repeats struct {
	logger *slog.Logger
	remind time.Duration
	now    func() time.Time

	mu    sync.Mutex
	state map[string]*repeat
}

type repeat struct {
	since    time.Time
	lastWarn time.Time
	failures int
}

// DefaultRemind is how often a failure that persists is said again at
// WARN.
const DefaultRemind = 6 * time.Hour

// NewRepeats returns a Repeats that logs to logger. remind of zero means
// DefaultRemind.
func NewRepeats(logger *slog.Logger, remind time.Duration) *Repeats {
	if logger == nil {
		logger = slog.Default()
	}
	if remind <= 0 {
		remind = DefaultRemind
	}
	return &Repeats{logger: logger, remind: remind, now: time.Now, state: map[string]*repeat{}}
}

// Failed records a failure of key and logs it at the level its history
// calls for. msg and args are those of the line: Failed(ctx, id,
// "indexer search failed", "indexer", name, "error", err).
func (r *Repeats) Failed(ctx context.Context, key, msg string, args ...any) {
	if r == nil {
		return
	}
	now := r.now()
	r.mu.Lock()
	st, failing := r.state[key]
	if !failing {
		st = &repeat{since: now, lastWarn: now}
		r.state[key] = st
	}
	st.failures++
	failures, since := st.failures, st.since
	level := slog.LevelDebug
	if !failing {
		level = slog.LevelWarn
	} else if now.Sub(st.lastWarn) >= r.remind {
		level = slog.LevelWarn
		st.lastWarn = now
	}
	r.mu.Unlock()

	if failing {
		args = append(args, "failures", failures, "failing_for", now.Sub(since).Round(time.Second).String())
	}
	r.logger.Log(ctx, level, msg, args...)
}

// OK records a success of key. If key was failing, the recovery is
// logged at INFO with msg and args, and how long it lasted.
func (r *Repeats) OK(ctx context.Context, key, msg string, args ...any) {
	if r == nil {
		return
	}
	now := r.now()
	r.mu.Lock()
	st, failing := r.state[key]
	delete(r.state, key)
	r.mu.Unlock()
	if !failing {
		return
	}
	args = append(args, "failures", st.failures, "failed_for", now.Sub(st.since).Round(time.Second).String())
	r.logger.Log(ctx, slog.LevelInfo, msg, args...)
}

// Failing reports whether key's latest outcome was a failure.
func (r *Repeats) Failing(key string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.state[key]
	return ok
}
