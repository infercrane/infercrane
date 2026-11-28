package optimizer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"context"

	"github.com/infercrane/infercrane/internal/resultprior"
	"github.com/infercrane/infercrane/internal/resultstore"
)

// priorGymRecords are the measured results the gym's prior reads: the
// committed gym file's cells and the synthetic runs of
// internal/resultstore/testdata/synthetic.
func priorGymRecords(t *testing.T) []resultstore.Record {
	t.Helper()
	vllm := "sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484"
	imports := []struct {
		file    string
		options resultstore.ImportOptions
	}{
		{gymCasesFile, resultstore.ImportOptions{Model: resultstore.Model{Architecture: resultstore.ArchitectureHybrid, ParamsB: 27, Checkpoint: "fp8"}, RecordedAt: time.Date(2026, 11, 23, 16, 17, 0, 0, time.UTC), ImageDigest: vllm}},
		// Synthetic runs (internal/resultstore/testdata/synthetic/generate.py): every number is made up.
		{"../resultstore/testdata/synthetic/screen-dense.json", resultstore.ImportOptions{Model: resultstore.Model{Architecture: resultstore.ArchitectureDense, ParamsB: 8.2, Checkpoint: "bf16"}, RecordedAt: time.Date(2001, 1, 3, 3, 0, 0, 0, time.UTC), Set: "synthetic-screen"}},
		{"../resultstore/testdata/synthetic/confirm-dense.json", resultstore.ImportOptions{}},
		{"../resultstore/testdata/synthetic/two-engines-hybrid.json", resultstore.ImportOptions{}},
	}
	var records []resultstore.Record
	for _, item := range imports {
		body, err := os.ReadFile(item.file)
		if err != nil {
			t.Fatal(err)
		}
		imported, err := resultstore.Import(filepath.Base(item.file), body, item.options)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, imported...)
	}
	return records
}

// TestPlannerGymWithPrior asks the planner every gym case with the results
// store's prior bound to this week's records, never reading the cell asked
// about (same model, GPU, traffic kind and load), and scores it by the gym's
// judge beside the rules alone. INFERCRANE_PLANNER_GYM_CASES scores another
// cases file.
func TestPlannerGymWithPrior(t *testing.T) {
	records := priorGymRecords(t)
	file := loadGym(t)
	if other := os.Getenv("INFERCRANE_PLANNER_GYM_CASES"); other != "" {
		file = loadGymFile(t, other)
	}
	var lines []string
	for _, column := range gymColumns(file) {
		rules, prior := gymSummary{}, gymSummary{}
		for _, item := range gymCases(t, file) {
			if item.table != "map window" {
				continue
			}
			kind := strings.Split(item.name, "/")[0]
			if strings.HasSuffix(item.name, "/reasoning") {
				kind += "-reasoning"
			}
			kept := make([]resultstore.Record, 0, len(records))
			for _, record := range records {
				if !(record.Model.ID == file.Model.ID && record.Accelerator() == file.GPU && record.Kind() == kind && record.Load() == item.load) {
					kept = append(kept, record)
				}
			}
			for name, bound := range map[string]PriorFunc{"rules": nil, "prior": func(query resultprior.Query) (resultprior.Ranking, error) {
				return resultprior.Rank(kept, query, resultprior.DefaultSettings()), nil
			}} {
				request := column.request(gymRequest(file, item.diagnosis, item.current))
				request.Prior = bound
				proposal, err := catalogSource(t).Propose(context.Background(), request)
				if err != nil {
					t.Fatalf("%s: %v", item.name, err)
				}
				control := proposal.Candidates[0].Deployment.Runtime.Args
				var runnable []string
				outcome, firstWhy := gymOutcome{}, ""
				for _, candidate := range proposal.Candidates[1:] {
					if candidate.Reason == nil || candidate.Reason.Role != ReasonDiagnosis {
						continue
					}
					setup, why := gymChange(file, item.current, control, candidate.Deployment.Runtime.Args)
					if strings.HasPrefix(why, "cannot start") || why == "no change" {
						continue
					}
					if len(runnable) == 0 {
						outcome.proposal, firstWhy = candidate.Reason.Label, why
					}
					runnable = append(runnable, setup)
				}
				if len(runnable) == 0 {
					runnable = []string{item.current}
				}
				outcome = gymJudge(item, column, outcome, runnable, firstWhy)
				target := &rules
				if name == "prior" {
					target = &prior
				}
				switch {
				case outcome.scored:
					target.scored++
					if outcome.hit {
						target.hits++
					}
					if outcome.top3 {
						target.top3++
					}
					target.givenUp = append(target.givenUp, outcome.givenUp)
				default:
					target.unknown++
				}
				if testing.Verbose() && name == "prior" {
					t.Logf("%s | %s from %s | %s | %s", column.name, item.name, item.current, outcome.proposal, outcome.result)
				}
			}
		}
		lines = append(lines, fmt.Sprintf("%s, rules alone: %s.", column.name, rules.words()), fmt.Sprintf("%s, rules with the prior: %s.", column.name, prior.words()))
		// The prior may only add: with it, the planner keeps every hit it had.
		if os.Getenv("INFERCRANE_PLANNER_GYM_CASES") == "" && (prior.hits < rules.hits || prior.top3 < rules.top3) {
			t.Errorf("%s: the prior lost hits: %s against %s", column.name, prior.words(), rules.words())
		}
	}
	t.Log("\n" + strings.Join(lines, "\n"))
}

// An empty results store leaves every plan exactly as the rules made it.
func TestAnEmptyPriorChangesNoPlan(t *testing.T) {
	file := loadGym(t)
	empty := func(query resultprior.Query) (resultprior.Ranking, error) {
		return resultprior.Rank(nil, query, resultprior.DefaultSettings()), nil
	}
	for _, item := range gymCases(t, file) {
		for _, column := range gymColumns(file) {
			request := column.request(gymRequest(file, item.diagnosis, item.current))
			without, err := catalogSource(t).Propose(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			request.Prior = empty
			with, err := catalogSource(t).Propose(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if len(with.Candidates) != len(without.Candidates) {
				t.Fatalf("%s: %d candidates against %d", item.name, len(with.Candidates), len(without.Candidates))
			}
			if with.Diagnosis != nil && with.Diagnosis.Prior != nil {
				t.Fatalf("%s: an empty store named measured results in the plan: %+v", item.name, with.Diagnosis.Prior)
			}
			for index := range with.Candidates {
				if with.Candidates[index].ID != without.Candidates[index].ID {
					t.Fatalf("%s from %s: candidate %d is %s, without a prior %s", item.name, item.current, index, with.Candidates[index].ID, without.Candidates[index].ID)
				}
			}
		}
	}
}

// A first choice the plan does not measure cannot hold the rules' first
// place: the prior's addition goes after the first measured choice.
func TestASkippedFirstChoiceDoesNotHoldFirstPlace(t *testing.T) {
	choices := []plannedChoice{
		{technique: techniques[TechniqueFP8Weights], skip: "the GPU has no FP8"},
		{technique: techniques[TechniqueFP8KVCache]},
		{technique: techniques[TechniqueSpeculativeMTPOne]},
	}
	rules, unmeasured := measuredFirst(choices, func(choice plannedChoice) bool { return choice.skip == "" })
	if !slices.Equal(rules, []string{TechniqueFP8KVCache, TechniqueSpeculativeMTPOne}) || !slices.Equal(unmeasured, []string{TechniqueFP8Weights}) {
		t.Fatalf("rules %v, unmeasured %v", rules, unmeasured)
	}
	ranking := resultprior.Ranking{Ranked: []resultprior.Ranked{{Name: TechniqueFP8WeightsKVCache, Known: true, Estimate: 0.3, Lower: 0.2}}}
	merged := append(resultprior.Merge(ranking, rules, []string{TechniqueFP8WeightsKVCache}), unmeasured...)
	want := []string{TechniqueFP8KVCache, TechniqueFP8WeightsKVCache, TechniqueSpeculativeMTPOne, TechniqueFP8Weights}
	if !slices.Equal(merged, want) {
		t.Fatalf("order %v, want %v", merged, want)
	}
}

// A plan whose order measured results changed names them: the ranking's
// algorithm, the digest of what it read and how much, and what it added.
// Asked again with the same records the plan is the same; the digest is what
// a replay needs besides the plan's input.
func TestAPlanOrderedByMeasuredResultsNamesThem(t *testing.T) {
	records := priorGymRecords(t)
	file := loadGymFile(t, "../resultstore/testdata/synthetic/screen-dense.json")
	named := 0
	for _, item := range gymCases(t, file) {
		if item.table != "map window" {
			continue
		}
		kind := strings.Split(item.name, "/")[0]
		var kept []resultstore.Record
		for _, record := range records {
			if !(record.Model.ID == file.Model.ID && record.Accelerator() == file.GPU && record.Kind() == kind && record.Load() == item.load) {
				kept = append(kept, record)
			}
		}
		for _, column := range gymColumns(file) {
			var ranked []resultprior.Ranking
			request := column.request(gymRequest(file, item.diagnosis, item.current))
			request.Prior = func(query resultprior.Query) (resultprior.Ranking, error) {
				ranking := resultprior.Rank(kept, query, resultprior.DefaultSettings())
				ranked = append(ranked, ranking)
				return ranking, nil
			}
			proposal, err := catalogSource(t).Propose(context.Background(), request)
			if err != nil {
				t.Fatalf("%s: %v", item.name, err)
			}
			prior := proposal.Diagnosis.Prior
			if prior == nil {
				continue
			}
			named++
			if len(ranked) != 1 || prior.Algorithm != resultprior.AlgorithmV1 || prior.Inputs != ranked[0].Inputs || prior.Records != ranked[0].Records || prior.Added == nil {
				t.Fatalf("%s %s: the plan names %+v, the ranking read %d records as %s", item.name, column.name, prior, ranked[0].Records, ranked[0].Inputs)
			}
			for _, technique := range prior.Added {
				found := false
				for _, candidate := range proposal.Candidates {
					if candidate.Reason != nil && candidate.Reason.Technique == technique && slices.Contains(candidate.Reason.Rules, priorRule) {
						found = true
					}
				}
				if !found {
					t.Fatalf("%s: the plan says measured results added %s, and no candidate came from them", item.name, technique)
				}
			}
			if err = ValidateProposal(proposal); err != nil {
				t.Fatalf("%s: %v", item.name, err)
			}
			again, err := catalogSource(t).Propose(context.Background(), request)
			if err != nil || again.Diagnosis.Prior.Inputs != prior.Inputs || len(again.Candidates) != len(proposal.Candidates) {
				t.Fatalf("%s: the same records planned differently: %v", item.name, err)
			}
			for index := range again.Candidates {
				if again.Candidates[index].ID != proposal.Candidates[index].ID {
					t.Fatalf("%s: candidate %d is %s, then %s", item.name, index, proposal.Candidates[index].ID, again.Candidates[index].ID)
				}
			}
		}
	}
	if named == 0 {
		t.Fatal("no synthetic case had its order changed by measured results; the test checks nothing")
	}
}
