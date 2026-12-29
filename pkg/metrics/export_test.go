package metrics

import "time"

// SetSnapshotTiming shortens how long a snapshot read may take and how
// long its answer is kept, for tests; it returns a func that restores
// both.
func SetSnapshotTiming(timeout, every time.Duration) (restore func()) {
	oldTimeout, oldEvery := snapshotTimeout, snapshotEvery
	snapshotTimeout, snapshotEvery = timeout, every
	return func() { snapshotTimeout, snapshotEvery = oldTimeout, oldEvery }
}
