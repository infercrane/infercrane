package controlapi

import (
	"context"
	"sync"
	"testing"
	"time"
)

type recordedTouch struct {
	id, version string
	at          time.Time
}

type touchRecorder struct {
	mu      sync.Mutex
	touches []recordedTouch
}

func (r *touchRecorder) TouchCLISession(_ context.Context, id, version string, at time.Time, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.touches = append(r.touches, recordedTouch{id: id, version: version, at: at})
	return nil
}

func TestCLISessionUseRecordsTheVersionThatUsedIt(t *testing.T) {
	recorder := &touchRecorder{}
	now := time.Date(2026, 11, 30, 3, 30, 0, 0, time.UTC)
	usage := &CLISessionUsage{Store: recorder, Now: func() time.Time { return now }}

	usage.Touch(context.Background(), "cli-1", "infercrane-cli/1.0.0-rc.4")
	usage.Touch(context.Background(), "cli-1", "infercrane-cli/1.0.0-rc.4")
	now = now.Add(10 * time.Second)
	// A changed User-Agent inside the gap writes nothing: one write per
	// session per minute, whatever the client sends.
	usage.Touch(context.Background(), "cli-1", "infercrane-cli/2.2.0")
	usage.Touch(context.Background(), "cli-1", "infercrane-cli/2.2.1")
	now = now.Add(time.Minute)
	usage.Touch(context.Background(), "cli-1", "infercrane-cli/2.2.0")
	// Not the CLI, or a version that is not a plain version string.
	usage.Touch(context.Background(), "cli-2", "curl/8.7.1")
	usage.Touch(context.Background(), "cli-3", "infercrane-cli/2.2.0<script>")

	want := []recordedTouch{
		{id: "cli-1", version: "infercrane 1.0.0-rc.4", at: now.Add(-70 * time.Second)},
		{id: "cli-1", version: "infercrane 2.2.0", at: now},
		{id: "cli-2", version: "", at: now},
		{id: "cli-3", version: "", at: now},
	}
	if len(recorder.touches) != len(want) {
		t.Fatalf("touches=%+v", recorder.touches)
	}
	for i := range want {
		if recorder.touches[i] != want[i] {
			t.Fatalf("touch %d=%+v want %+v", i, recorder.touches[i], want[i])
		}
	}
}
