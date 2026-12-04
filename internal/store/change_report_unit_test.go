package store

import (
	"testing"
	"time"
)

// A state time is compared as a fixed-width text key, so that a malformed
// value can never fail a read. The key of a time sorts as the time does and
// reads back exactly; a key that has the shape of a time and is none does
// not read back.
func TestTimeKeySortsAndReadsBack(t *testing.T) {
	base := time.Date(2026, 11, 29, 9, 0, 5, 0, time.UTC)
	times := []time.Time{base.Add(-time.Hour), base, base.Add(time.Nanosecond), base.Add(100 * time.Millisecond), base.Add(time.Second), base.Add(24 * time.Hour)}
	previous := ""
	for _, at := range times {
		key := timeKey(at.In(time.FixedZone("x", 3600)))
		if len(key) != 28 || key <= previous {
			t.Fatalf("key %q of %v does not sort after %q", key, at, previous)
		}
		back, ok := parseTimeKey(key)
		if !ok || !back.Equal(at) {
			t.Fatalf("key %q reads back as %v, %v; want %v", key, back, ok, at)
		}
		previous = key
	}
	for _, key := range []string{"", "2026-02-30T10:00:00000000000", "2026-11-29T25:00:00000000000", "2026-11-29T09:00:05", "2026-11-29T09:00:0500000000x"} {
		if at, ok := parseTimeKey(key); ok {
			t.Fatalf("key %q read back as %v", key, at)
		}
	}
}
