package curatedrecipe

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Every starting setup says where its command comes from in a form a person
// can check, and a measured one links a receipt and evidence that exist in
// the docs.
func TestStartingSetupsSayWhereTheirCommandComesFrom(t *testing.T) {
	setups := StartingSetups()
	if len(setups) != 10 {
		t.Fatalf("%d starting setups", len(setups))
	}
	ids, measured := map[string]bool{}, 0
	for _, setup := range setups {
		if err := setup.Validate(time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if ids[setup.ID()] {
			t.Fatalf("duplicate id %s", setup.ID())
		}
		ids[setup.ID()] = true
		source := setup.Profile.Starting.Source
		if source.Kind != SourceMeasuredByInferCrane {
			continue
		}
		measured++
		for _, link := range []string{source.ReceiptURL, source.EvidenceURL} {
			path := "../../docs/" + strings.TrimPrefix(link, "https://github.com/infercrane/infercrane/blob/main/docs/")
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("%s: %s is not in the docs: %v", setup.ID(), link, err)
			}
		}
	}
	if measured != 2 || !ids["qwen3-8b-l4"] || !ids["qwen3.8-27b-fp8-h100"] {
		t.Fatalf("measured setups: %d %v", measured, ids)
	}
	// The Qwen3.8 setup pins the commit its receipt ran, not the catalog's.
	for _, setup := range setups {
		if setup.ID() == "qwen3.8-27b-fp8-h100" && (setup.Entry.Revision != "c3a462cc3d38cf351f3b26cbd763469eeb74ef81" || !strings.Contains(setup.Entry.LicenseURL, "c3a462cc")) {
			t.Fatalf("Qwen3.8 setup pin: %+v", setup.Entry)
		}
	}
	if entry, _ := Get("qwen3.8-27b-fp8"); entry.Revision != "017b9c7af6b5689d5dd426a76e0bc077eb5ca20a" || !StartingPin("Qwen/Qwen3.8-27B-FP8", "c3a462cc3d38cf351f3b26cbd763469eeb74ef81") || StartingPin("Qwen/Qwen3.8-27B-FP8", entry.Revision) {
		t.Fatal("a starting setup's pin changed the catalog entry")
	}
	// A setup whose source is unclear is refused.
	broken := setups[0]
	profile := broken.Profile
	setup := *profile.Starting
	setup.Source.Kind, setup.Source.PublisherCommandURL = "estimated", "http://example.com"
	profile.Starting = &setup
	broken.Profile = profile
	if err := broken.Validate(time.Now()); err == nil || !strings.Contains(err.Error(), "unknown source kind") || !strings.Contains(err.Error(), "https") {
		t.Fatalf("unclear source: %v", err)
	}
	// A starting setup's copy cannot change the catalog's.
	first := StartingSetups()[0]
	first.Profile.Starting.Source.Differences = append(first.Profile.Starting.Source.Differences, "changed.")
	first.Profile.RuntimeEnv["X"] = "1"
	if again := StartingSetups()[0]; len(again.Profile.Starting.Source.Differences) == len(first.Profile.Starting.Source.Differences) || again.Profile.RuntimeEnv["X"] != "" {
		t.Fatal("a caller changed the catalog's starting setup")
	}
}

// Popular models come first: Mistral 7B is not, and the first text models
// are from the Qwen, GLM, and DeepSeek families the order was read for.
func TestCatalogListsPopularModelsFirst(t *testing.T) {
	entries := All()
	if entries[0].Name == "mistral-7b-instruct" {
		t.Fatal("Mistral 7B is still first")
	}
	for _, entry := range entries[:4] {
		if entry.Publisher != "Qwen" && entry.Publisher != "Z.ai" && entry.Publisher != "DeepSeek" {
			t.Fatalf("%s is ahead of the popular families", entry.Name)
		}
	}
	if last := entries[len(entries)-1]; !contains(last.Tasks, "embeddings") {
		t.Fatalf("embedding models come after text models, not %s", last.Name)
	}
}
