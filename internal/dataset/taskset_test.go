package dataset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/licensereview"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

var buildDay = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

func taskOptions() TaskSetOptions {
	return TaskSetOptions{
		Name: "support-tasks", Version: "2026-11-28", Location: Location{Kind: LocationAgentLocal, URI: "local:support-tasks"},
		CreatedAt: buildDay, ExpiresAt: buildDay.Add(90 * 24 * time.Hour),
		Sources: []string{"sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64)},
	}
}

const longQuestion = "how many days after delivery can a customer in the european union return an unopened item for a full refund without paying for shipping"

// traffic is 40 requests an hour apart: 30 before the graded ones, 10 graded.
// Request 3 repeats graded request 35 exactly, request 4 shares a long run of
// words with it, and request 5 repeats request 6.
func traffic() ([]TrafficRecord, []Grade) {
	var records []TrafficRecord
	var grades []Grade
	for index := 1; index <= 40; index++ {
		record := TrafficRecord{ID: fmt.Sprintf("req-%02d", index), Time: buildDay.Add(time.Duration(index-41) * time.Hour), Prompt: fmt.Sprintf("Order %d: what is the total of %d items at 3 dollars?", index, index)}
		switch index {
		case 3:
			record.Prompt = "  How many days after delivery can a customer in the European Union return an unopened item for a full refund, without paying for shipping? "
		case 4:
			record.Prompt = "Policy question: " + longQuestion + " and does it apply to sale items"
		case 5:
			record.Prompt = "Is express shipping available to Norway?"
		case 6:
			record.Prompt = "is express shipping available to norway"
		case 7:
			record.Messages = []qualitycheck.Message{{Role: "user", Content: "look up order 7"}, {Role: "assistant", ToolCalls: []qualitycheck.ToolCall{{ID: "c1", Type: "function", Function: qualitycheck.ToolCallFunction{Name: "lookup", Arguments: "{}"}}}}, {Role: "tool", ToolCallID: "c1", Content: "{}"}, {Role: "user", Content: "and the total?"}}
			record.Prompt = ""
		case 35:
			record.Prompt = longQuestion
		}
		records = append(records, record)
		if index > 30 {
			grades = append(grades, Grade{ID: record.ID, Expected: fmt.Sprint(index * 3)})
		}
	}
	return records, grades
}

func TestBuildTaskSetSplitsByTimeAndRemovesOverlap(t *testing.T) {
	records, grades := traffic()
	options := taskOptions()
	options.TrainLocation = &Location{Kind: LocationVolume, URI: "pvc://inference/datasets/support-train"}
	build, err := BuildTaskSet(records, grades, options, licensereview.Default())
	if err != nil {
		t.Fatal(err)
	}
	report := build.Report
	if report.TrafficRecords != 40 || report.Graded != 10 || report.Items != 10 || report.SplitAt != "2026-11-27T23:00:00Z" {
		t.Fatalf("report = %+v", report)
	}
	// 30 before the split: request 3 repeats an item, 4 is a near copy, 6
	// repeats 5, and 7 uses tools.
	if report.OverlapExact != 1 || report.OverlapNear != 1 || report.TrainingRepeats != 1 || report.TrainingWithTools != 1 || report.Training != 26 || report.AfterSplit != 0 {
		t.Fatalf("split counts = %+v", report)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "at least 30") {
		t.Fatalf("a set under 30 items warns that a migration verdict needs more: %v", report.Warnings)
	}
	set, err := qualitycheck.DecodeEvalSet(build.Set)
	if err != nil {
		t.Fatal(err)
	}
	if !set.Task() || set.Schema != qualitycheck.EvalSetSchemaV1 || len(set.Prompts) != 10 || set.MaxTokens != DefaultTaskTokens {
		t.Fatalf("set = %+v", set)
	}
	first := set.Prompts[0]
	if first.ID != "req-31" || first.Expected[0] != "93" || !strings.HasSuffix(first.Prompt, "End your reply with a line of the form \"Answer: <number>\".") {
		t.Fatalf("first item = %+v", first)
	}
	manifest := build.SetManifest
	if manifest.ContentDigest != set.Digest || manifest.Kind != KindTask || manifest.Records != 10 || manifest.Bytes != int64(len(build.Set)) || manifest.Uses[0] != UseEvaluation {
		t.Fatalf("set manifest = %+v", manifest)
	}
	if build.TrainingManifest == nil || build.TrainingManifest.Records != 26 || build.TrainingManifest.Name != "support-tasks-train" || build.TrainingManifest.Uses[0] != UseTraining {
		t.Fatalf("training manifest = %+v", build.TrainingManifest)
	}
	for _, removed := range []string{`"req-03"`, `"req-04"`, `"req-06"`, `"req-07"`, `"req-31"`} {
		if bytes.Contains(build.Training, []byte(removed)) {
			t.Fatalf("training side holds %s, which repeats, overlaps, uses tools, or is graded", removed)
		}
	}
	raw, _ := json.Marshal(build.SetManifest)
	if _, err = DecodeManifest(raw, licensereview.Default()); err != nil {
		t.Fatalf("the manifest must decode: %v", err)
	}
}

func TestBuildTaskSetByFileOrderAndChoices(t *testing.T) {
	var records []TrafficRecord
	var grades []Grade
	labels := []string{"refund", "billing", "shipping"}
	for index := 1; index <= 8; index++ {
		record := TrafficRecord{ID: fmt.Sprintf("t%d", index), Messages: []qualitycheck.Message{{Role: "system", Content: "Route the message."}, {Role: "user", Content: fmt.Sprintf("message number %d about my order", index)}}}
		if index == 6 {
			record.Messages = append(record.Messages, qualitycheck.Message{Role: "assistant", Content: "Which order?"}, qualitycheck.Message{Role: "user", Content: "the second one"})
		}
		records = append(records, record)
		if index >= 5 {
			grades = append(grades, Grade{ID: record.ID, Expected: labels[index%3]})
		}
	}
	grades[0].Expected = "Billing"
	options := taskOptions()
	options.Choices = labels
	options.TrainLocation = &Location{Kind: LocationBucket, URI: "s3://acme-ml/infercrane/routing-train"}
	build, err := BuildTaskSet(records, grades, options, licensereview.Default())
	if err != nil {
		t.Fatal(err)
	}
	if build.Report.SplitAt != "line 5" || build.Report.Training != 4 || build.Report.Items != 4 {
		t.Fatalf("report = %+v", build.Report)
	}
	set, err := qualitycheck.DecodeEvalSet(build.Set)
	if err != nil {
		t.Fatal(err)
	}
	if set.Schema != qualitycheck.EvalSetSchemaV2 || set.Prompts[0].Expected[0] != "B" {
		t.Fatalf("a conversation needs schema v2 and a label maps to its letter: %+v", set.Prompts[0])
	}
	last := set.Prompts[1].Messages[len(set.Prompts[1].Messages)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "A) refund  B) billing  C) shipping") || !strings.HasSuffix(last.Content, "\"Answer: <letter>\".") {
		t.Fatalf("the instruction goes on the user's last turn: %q", last.Content)
	}
	if build.SetManifest.Authorship.WrittenBy != WrittenByUnknown || build.TrainingManifest.Authorship.WrittenBy != WrittenByPeople {
		t.Fatalf("a set with a model's earlier answers has unknown authorship; the training side has none: %+v %+v", build.SetManifest.Authorship, build.TrainingManifest.Authorship)
	}
}

func TestBuildTaskSetLeavesPromptsWhenAskedAndSkipsTraining(t *testing.T) {
	records := []TrafficRecord{{ID: "a", Prompt: "2+2? Answer: <number>"}, {ID: "b", Prompt: "3+3? Answer: <number>"}, {ID: "c", Prompt: "Which is right? A, B, C or D"}}
	grades := []Grade{{ID: "a", Expected: "4"}, {ID: "b", Expected: "6"}, {ID: "c", Expected: "C"}}
	options := taskOptions()
	options.NoInstruction = true
	build, err := BuildTaskSet(records, grades, options, licensereview.Default())
	if err != nil {
		t.Fatal(err)
	}
	set, _ := qualitycheck.DecodeEvalSet(build.Set)
	if set.Prompts[0].Prompt != "2+2? Answer: <number>" || set.Prompts[2].Expected[0] != "C" || build.Training != nil || build.TrainingManifest != nil {
		t.Fatalf("prompts must stay as they are and no training side is written: %+v", build)
	}
}

func TestBuildTaskSetRefusals(t *testing.T) {
	records, grades := traffic()
	for name, test := range map[string]struct {
		edit func(*[]TrafficRecord, *[]Grade, *TaskSetOptions)
		want string
	}{
		"unknown grade":   {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { (*g)[0].ID = "missing" }, "names no request"},
		"graded twice":    {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { *g = append(*g, (*g)[0]) }, "graded twice"},
		"bad answer":      {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { (*g)[0].Expected = "about ninety" }, "number or a letter"},
		"not a choice":    {func(_ *[]TrafficRecord, g *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes", "no"} }, "not one of the choices"},
		"one choice":      {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes"} }, "2 to 4 choices"},
		"repeated choice": {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes", "YES"} }, "distinct label"},
		"mixed times":     {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[0].Time = time.Time{} }, "every request a time"},
		"repeated id":     {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[1].ID = (*r)[0].ID }, "is repeated"},
		"bad id":          {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[0].ID = "a b" }, "id must be"},
		"empty request":   {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[0].Prompt = " " }, "neither a prompt"},
		"ends with answer": {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) {
			(*r)[0] = TrafficRecord{ID: "x", Time: (*r)[0].Time, Messages: []qualitycheck.Message{{Role: "assistant", Content: "hi"}}}
		}, "user's turn"},
		"graded tool call": {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { (*g)[0].ID = "req-07" }, "uses tools"},
		"too few items":    {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { *g = (*g)[:1] }, "needs 2 to 1000"},
		"upper-case name":  {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.Name = "Support" }, "name the set"},
		"answer room":      {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.MaxTokens = 4096 }, "answer room"},
		"no expiry":        {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.ExpiresAt = time.Time{} }, "needs an expiry"},
		"nothing to train": {func(r *[]TrafficRecord, g *[]Grade, o *TaskSetOptions) {
			*r, *g = (*r)[30:], (*g)[:]
			o.TrainLocation = &Location{Kind: LocationVolume, URI: "pvc://inference/train"}
		}, "nothing to train on"},
		"unpinned location": {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) {
			o.Location = Location{Kind: LocationHuggingFace, URI: "acme/sets"}
		}, "40-character commit"},
	} {
		r := append([]TrafficRecord(nil), records...)
		g := append([]Grade(nil), grades...)
		o := taskOptions()
		test.edit(&r, &g, &o)
		if _, err := BuildTaskSet(r, g, o, licensereview.Default()); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, test.want)
		}
	}
}

func TestReadTrafficIgnoresServedAnswersAndGradesAreStrict(t *testing.T) {
	file := `{"id":"r1","time":"2026-11-27T10:00:00Z","prompt":"What is 6 times 7?","response":"The served answer, 42.","model":"m"}

{"id":"r2","time":"2026-11-27T11:00:00Z","messages":[{"role":"user","content":"And 6 times 8?"}]}
`
	records, err := ReadTraffic(strings.NewReader(file))
	if err != nil || len(records) != 2 || records[1].Messages[0].Content != "And 6 times 8?" {
		t.Fatalf("records = %+v err = %v", records, err)
	}
	build, err := BuildTaskSet(records, []Grade{{ID: "r1", Expected: "42"}, {ID: "r2", Expected: "48"}}, taskOptions(), licensereview.Default())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(build.Set, []byte("served answer")) {
		t.Fatal("an answer that was served must never be written")
	}
	if _, err = ReadGrades(strings.NewReader(`{"id":"r1","expected":"42","note":"checked by Ana"}`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("a grade holds an answer and nothing else, got %v", err)
	}
	if _, err = ReadTraffic(strings.NewReader("{\"id\":\"x\",\"prompt\":\"" + strings.Repeat("y", MaxTrafficLineBytes) + "\"}\n")); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("a line over the limit must be refused, got %v", err)
	}
	if _, err = ReadTraffic(strings.NewReader("not json\n")); err == nil {
		t.Fatal("a line that is not JSON must be refused")
	}
}
