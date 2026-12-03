package optimizationcampaign

import (
	"testing"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
)

func TestSameTargetModelAcceptsOnlyTheExactPinnedModel(t *testing.T) {
	entry, ok := curatedrecipe.Get("qwen3-8b")
	if !ok || entry.Revision == "" {
		t.Fatalf("catalog entry qwen3-8b = %#v, %v", entry, ok)
	}
	pinned := entry.Model + "@" + entry.Revision
	for _, tc := range []struct {
		deployment, run string
		want            bool
	}{
		// 3 Dec 2026: the dashboard sent "qwen3-8b" for a deployment of
		// Qwen/Qwen3-8B@b968826d…, and the run was refused as a storage error.
		{pinned, "qwen3-8b", true},
		{pinned, pinned, true},
		{entry.Model + "@0000000000000000000000000000000000000000", "qwen3-8b", false},
		{entry.Model, "qwen3-8b", false},
		{pinned, entry.Model, false},
		{pinned, "mistral-7b-instruct", false},
		{pinned, "", false},
		{"", "qwen3-8b", false},
	} {
		if got := SameTargetModel(tc.deployment, tc.run); got != tc.want {
			t.Fatalf("SameTargetModel(%q, %q) = %v, want %v", tc.deployment, tc.run, got, tc.want)
		}
	}
}
