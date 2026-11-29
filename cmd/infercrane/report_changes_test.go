package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/changereport"
)

// changesFixture is a change report as the control plane serves it: one
// change refused with a measured number, one not known, one still measured.
func changesFixture(t *testing.T) []byte {
	t.Helper()
	until := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	decided := until.Add(-3 * time.Hour)
	change, floor := -8.0, 2.0
	run := changereport.Run{ID: "run-1", CandidateID: "setup-2", Purpose: "optimize", Source: "person"}
	report := changereport.Report{
		SchemaVersion: changereport.SchemaVersion, Window: changereport.Window{Since: until.Add(-24 * time.Hour), Until: until, Default: true}, StandingAsOf: until,
		Summary: changereport.Summary{Tried: 2, Refused: 1, NotKnown: 1, InProgress: 1, Headline: "2 tried: 1 refused, 1 not known. 1 still being measured."},
		Changes: []changereport.Change{
			{ID: "run:run-1/setup-2", Kind: changereport.KindSetup, Outcome: changereport.OutcomeRefused, OutcomeText: "Refused", DecidedAt: &decided, Model: "Qwen/Qwen3-8B", Endpoint: "support-bot", Label: "FP8 KV cache", Run: &run,
				Reason: changereport.Reason{Code: "measured_candidate_regressed", Text: "It measured worse than the current setup."},
				Measured: &changereport.Measured{Metric: "output_token_throughput", ChangePercent: &change, NoiseFloorPercent: &floor, Decision: "regressed", Basis: "interleaved_control", Confirmation: "not_applicable", Hardware: "NVIDIA-L4", HardwareClass: "gpu", ComparesRankingMetric: true,
					Caveats: []string{"Each setup ran on its own server, in the same window."}},
				Answers: &changereport.Answers{Verdict: "PASS", VerdictText: "held", Reason: "answers matched the reference 99% across 200 prompts"}, Evidence: []changereport.Evidence{{Kind: "run_report", ID: "run-1", Href: "/api/v1/optimization/campaigns/run-1/report"}}},
			{ID: "run:run-1/setup-3", Kind: changereport.KindSetup, Outcome: changereport.OutcomeNotKnown, OutcomeText: "Not known", DecidedAt: &decided, Endpoint: "support-bot", Label: "Larger batches", Run: &run,
				Reason: changereport.Reason{Code: "optimization_machine_lost_repeatedly", Text: "Its server was lost too often to finish measuring."}, Evidence: []changereport.Evidence{}},
		},
		InProgress: []changereport.Pending{{ID: "run:run-1/setup-4", Label: "More GPU memory", State: "measuring", StateText: "being measured", Endpoint: "support-bot", Run: run}},
		NotCovered: changereport.NotCovered,
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func serveChanges(t *testing.T, body []byte) *[]string {
	t.Helper()
	var mu sync.Mutex
	requests := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*requests = append(*requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if r.URL.Path != "/api/v1/changes" || r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","category":"client","message":"not found","retryable":false}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	t.Setenv("INFERCRANE_URL", server.URL)
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("INFERCRANE_CONTEXT", "")
	t.Setenv("NO_COLOR", "")
	return requests
}

func TestReportChangesPrintsTextAndJSON(t *testing.T) {
	served := changesFixture(t)
	requests := serveChanges(t, served)

	stdout, stderr, err := runCLI(t, "report", "changes")
	if err != nil {
		t.Fatalf("report changes: %v\n%s", err, stderr)
	}
	for _, want := range []string{
		"Changes tried, 28 Nov 2026 09:00 UTC to 29 Nov 2026 09:00 UTC",
		"2 tried: 1 refused, 1 not known. 1 still being measured.",
		"Refused (1)", "Not known (1)", "Still being measured (1)",
		"FP8 KV cache · support-bot · Qwen/Qwen3-8B",
		"It measured worse than the current setup. (29 Nov 2026 06:00 UTC)",
		"Measured: throughput changed -8.0% against a 2.0% noise floor (worse). Hardware: NVIDIA-L4. Each setup ran on its own server, in the same window.",
		"Answers: held · answers matched the reference 99% across 200 prompts",
		"being measured · infercrane optimize watch run-1",
		"Evidence: infercrane optimize report run-1",
		"Not in this report",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("text lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Kept (") {
		t.Fatalf("an outcome with no change is listed:\n%s", stdout)
	}

	// --json and --output json print the report the control plane served.
	for _, args := range [][]string{{"report", "changes", "--json"}, {"report", "changes", "--output", "json"}, {"--output", "json", "report", "changes"}} {
		stdout, stderr, err = runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stderr)
		}
		var printed, original any
		if json.Unmarshal([]byte(stdout), &printed) != nil || json.Unmarshal(served, &original) != nil {
			t.Fatalf("%v did not print JSON:\n%s", args, stdout)
		}
		left, _ := json.Marshal(printed)
		right, _ := json.Marshal(original)
		if string(left) != string(right) {
			t.Fatalf("%v changed the report:\n%s", args, stdout)
		}
	}

	// The window and the endpoint go to the control plane as typed.
	*requests = nil
	if _, stderr, err = runCLI(t, "report", "changes", "--since", "7d", "--until", "2026-11-29T09:00:00Z", "--endpoint", "support-bot"); err != nil {
		t.Fatalf("narrowed: %v\n%s", err, stderr)
	}
	if len(*requests) != 1 || (*requests)[0] != "GET /api/v1/changes?endpoint=support-bot&since=7d&until=2026-11-29T09%3A00%3A00Z" {
		t.Fatalf("requests = %v", *requests)
	}
}

func TestReportChangesRefusesWhatItCannotRead(t *testing.T) {
	requests := serveChanges(t, []byte(`{"schema_version":"something-else/v9"}`))
	if err := reportCommand(t.Context(), []string{"changes"}); err == nil || !strings.Contains(err.Error(), "unsupported change report") {
		t.Fatalf("unsupported report: %v", err)
	}
	// A mistyped flag is answered before anything is sent.
	*requests = nil
	for _, args := range [][]string{{"changes", "extra"}, {"changes", "--output", "html"}, {"changes", "--nope"}} {
		if err := reportCommand(t.Context(), args); err == nil || !strings.Contains(err.Error(), "usage: infercrane report changes") {
			t.Errorf("%q: %v", args, err)
		}
	}
	if err := reportCommand(t.Context(), []string{"changes", "--since", "yesterday"}); err == nil || !strings.Contains(err.Error(), "--since must be") {
		t.Fatalf("bad --since: %v", err)
	}
	if err := reportCommand(t.Context(), []string{"changes", "--until", "tomorrow"}); err == nil || !strings.Contains(err.Error(), "--until must be") {
		t.Fatalf("bad --until: %v", err)
	}
	if len(*requests) != 0 {
		t.Fatalf("a refused command reached the control plane: %v", *requests)
	}
}
