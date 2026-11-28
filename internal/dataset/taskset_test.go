package dataset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	build, err := BuildTaskSet(records, grades, options)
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
	if _, err = DecodeManifest(raw); err != nil {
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
	build, err := BuildTaskSet(records, grades, options)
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
	build, err := BuildTaskSet(records, grades, options)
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
		"graded twice":    {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { *g = append(*g, (*g)[0]) }, "grades the same request as line"},
		"bad answer":      {func(_ *[]TrafficRecord, g *[]Grade, _ *TaskSetOptions) { (*g)[0].Expected = "about ninety" }, "number or a letter"},
		"not a choice":    {func(_ *[]TrafficRecord, g *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes", "no"} }, "not one of the choices"},
		"one choice":      {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes"} }, "2 to 4 choices"},
		"repeated choice": {func(_ *[]TrafficRecord, _ *[]Grade, o *TaskSetOptions) { o.Choices = []string{"yes", "YES"} }, "distinct label"},
		"mixed times":     {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[0].Time = time.Time{} }, "every request a time"},
		"repeated id":     {func(r *[]TrafficRecord, _ *[]Grade, _ *TaskSetOptions) { (*r)[1].ID = (*r)[0].ID }, "repeats the id of line 1"},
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
		if _, err := BuildTaskSet(r, g, o); err == nil || !strings.Contains(err.Error(), test.want) {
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
	build, err := BuildTaskSet(records, []Grade{{ID: "r1", Expected: "42"}, {ID: "r2", Expected: "48"}}, taskOptions())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(build.Set, []byte("served answer")) {
		t.Fatal("an answer that was served must never be written")
	}
	if _, err = ReadGrades(strings.NewReader(`{"id":"r1","expected":"42","note":"checked by Ana"}`)); err == nil || !strings.Contains(err.Error(), "a field it does not know") || strings.Contains(err.Error(), "note") {
		t.Fatalf("a grade holds an answer and nothing else, got %v", err)
	}
	if _, err = ReadTraffic(strings.NewReader("{\"id\":\"x\",\"prompt\":\"" + strings.Repeat("y", MaxTrafficLineBytes) + "\"}\n")); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("a line over the limit must be refused, got %v", err)
	}
	if _, err = ReadTraffic(strings.NewReader("not json\n")); err == nil {
		t.Fatal("a line that is not JSON must be refused")
	}
}

// systemTraffic is 40 requests that all carry the same 20-word system
// prompt: 30 before the split with distinct questions, then 10 graded.
func systemTraffic(asMessages bool) ([]TrafficRecord, []Grade) {
	system := "You are the support assistant for an online shop. Answer briefly, politely, and only about orders, shipping, and returns."
	var records []TrafficRecord
	var grades []Grade
	for index := 1; index <= 40; index++ {
		question := fmt.Sprintf("Customer %d asks: how many parcels arrive if %d boxes ship twice?", index, index)
		record := TrafficRecord{ID: fmt.Sprintf("s-%02d", index), System: system, Prompt: question}
		if asMessages {
			record.System, record.Prompt = "", ""
			record.Messages = []qualitycheck.Message{{Role: "system", Content: system}, {Role: "user", Content: question}}
		}
		records = append(records, record)
		if index > 30 {
			grades = append(grades, Grade{ID: record.ID, Expected: fmt.Sprint(index * 2)})
		}
	}
	return records, grades
}

func TestASharedSystemPromptIsNotOverlap(t *testing.T) {
	for _, asMessages := range []bool{false, true} {
		records, grades := systemTraffic(asMessages)
		options := taskOptions()
		options.TrainLocation = &Location{Kind: LocationAgentLocal, URI: "local:support-train"}
		build, err := BuildTaskSet(records, grades, options)
		if err != nil {
			t.Fatalf("messages=%v: %v", asMessages, err)
		}
		if report := build.Report; report.Items != 10 || report.Training != 30 || report.OverlapExact+report.OverlapNear+report.OverlapContained != 0 {
			t.Fatalf("messages=%v: report = %+v", asMessages, report)
		}
		// The system prompt is still part of each item and training record.
		if !bytes.Contains(build.Set, []byte("online shop")) || !bytes.Contains(build.Training, []byte("online shop")) {
			t.Fatalf("messages=%v: the system prompt must stay in the set", asMessages)
		}
	}
}

func TestALongSharedTemplateInPromptsWarnsAndNamesTheCause(t *testing.T) {
	records, grades := systemTraffic(false)
	for index := range records {
		records[index].Prompt, records[index].System = records[index].System+"\n"+records[index].Prompt, ""
	}
	options := taskOptions()
	build, err := BuildTaskSet(records, grades, options)
	if err != nil {
		t.Fatal(err)
	}
	if build.Report.OverlapNear != 30 || !slices.ContainsFunc(build.Report.Warnings, func(warning string) bool { return strings.Contains(warning, "send it as the system prompt") }) {
		t.Fatalf("report = %+v", build.Report)
	}
	options.TrainLocation = &Location{Kind: LocationAgentLocal, URI: "local:support-train"}
	if _, err = BuildTaskSet(records, grades, options); err == nil || !strings.Contains(err.Error(), "all 30 requests before the split were removed (0 same words as an item, 30 near copies") {
		t.Fatalf("an emptied training side says why, got %v", err)
	}
}

func TestItemsThatDifferInASymbolOrTheirAnswerAreKept(t *testing.T) {
	prompts := []struct{ prompt, expected string }{
		{"What is 7 + 5?", "12"}, {"What is 7 - 5?", "2"}, {"What is 7 * 5?", "35"}, {"Is 7 > 5? Answer A for yes, B for no.", "A"}, {"Is 7 < 5? Answer A for yes, B for no.", "B"},
		{"what is 7+5", "12"},                                  // the first item again, spaced and cased differently: merged
		{"WHAT IS 7 - 5?", "5"},                                // reads as the second item but is graded differently: kept, with a warning
		{"What is 3.5 + 1?", "4.5"}, {"What is 35 + 1?", "36"}, // a decimal point is not dropped
	}
	var records []TrafficRecord
	var grades []Grade
	for index, item := range prompts {
		records = append(records, TrafficRecord{ID: fmt.Sprintf("m-%d", index+1), Prompt: item.prompt})
		grades = append(grades, Grade{ID: fmt.Sprintf("m-%d", index+1), Expected: item.expected})
	}
	build, err := BuildTaskSet(records, grades, taskOptions())
	if err != nil {
		t.Fatal(err)
	}
	report := build.Report
	if report.Items != 8 || report.RepeatedGrades != 1 || len(report.Merged) != 1 || report.Merged[0] != (GradeMerge{Line: 6, IntoLine: 1}) {
		t.Fatalf("report = %+v", report)
	}
	if !slices.ContainsFunc(report.Warnings, func(warning string) bool { return strings.Contains(warning, "traffic lines 2 and 7") }) {
		t.Fatalf("a near twin graded differently is named by its lines: %v", report.Warnings)
	}
	// The same request graded twice differently is a grading mistake.
	records = append(records, TrafficRecord{ID: "m-10", Prompt: "What is 7 * 5?"})
	grades = append(grades, Grade{ID: "m-10", Expected: "36"})
	if _, err = BuildTaskSet(records, grades, taskOptions()); err == nil || !strings.Contains(err.Error(), "traffic lines 3 and 10 are the same request with different grades") {
		t.Fatalf("got %v", err)
	}
}

func TestAShortItemIsFoundInsideALongerRequest(t *testing.T) {
	var records []TrafficRecord
	var grades []Grade
	before := []string{
		"Hi! Is express shipping available to Norway? I need my order by Friday.", // holds the 6-word item
		"Can you ship to Norway by Friday, please?",                               // shares words, not the whole item
		"Please ship to Norway today.",                                            // holds the 3-word item: too short to look for
	}
	for index, prompt := range before {
		records = append(records, TrafficRecord{ID: fmt.Sprintf("b-%d", index+1), Prompt: prompt})
	}
	for index, prompt := range []string{"Is express shipping available to Norway? Answer A for yes, B for no.", "Ship to Norway", "How many days does express shipping to Norway take?"} {
		records = append(records, TrafficRecord{ID: fmt.Sprintf("g-%d", index+1), Prompt: prompt})
		grades = append(grades, Grade{ID: fmt.Sprintf("g-%d", index+1), Expected: []string{"A", "B", "2"}[index]})
	}
	records[3].Prompt = "Is express shipping available to Norway?"
	build, err := BuildTaskSet(records, grades, taskOptions())
	if err != nil {
		t.Fatal(err)
	}
	if report := build.Report; report.OverlapContained != 1 || report.OverlapExact != 0 || report.OverlapNear != 0 || report.Training != 2 {
		t.Fatalf("report = %+v", report)
	}
}

func TestReadersRefuseInvalidUTF8AndFilesOverTheirSize(t *testing.T) {
	if _, err := ReadTraffic(strings.NewReader("{\"id\":\"a\",\"prompt\":\"caf\xe9\"}\n")); err == nil || !strings.Contains(err.Error(), "traffic line 1 is not valid UTF-8") {
		t.Fatalf("got %v", err)
	}
	if _, err := ReadGrades(strings.NewReader("{\"id\":\"a\",\"expected\":\"4\xff\"}\n")); err == nil || !strings.Contains(err.Error(), "grades line 1 is not valid UTF-8") {
		t.Fatalf("got %v", err)
	}
	lines := strings.Repeat("{\"id\":\"a\",\"prompt\":\"x\"}\n", 100)
	err := readLines(strings.NewReader(lines), "traffic", len(lines)-1, func(int, []byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "the traffic file is larger than") {
		t.Fatalf("got %v", err)
	}
	if err = readLines(strings.NewReader(lines), "traffic", len(lines), func(int, []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestMessagesNameTheLineNeverTheText(t *testing.T) {
	records, grades := traffic()
	for name, test := range map[string]struct {
		build  func() error
		secret string
	}{
		"bad answer": {func() error {
			g := append([]Grade(nil), grades...)
			g[0].Expected = "about ninety euros"
			_, err := BuildTaskSet(records, g, taskOptions())
			return err
		}, "ninety"},
		"unknown grade": {func() error {
			g := append([]Grade(nil), grades...)
			g[0].ID = "ticket-4471-anna"
			_, err := BuildTaskSet(records, g, taskOptions())
			return err
		}, "anna"},
		"repeated id": {func() error {
			r := append([]TrafficRecord(nil), records...)
			r[1].ID = r[0].ID
			_, err := BuildTaskSet(r, grades, taskOptions())
			return err
		}, "req-01"},
		"bad time": {func() error {
			_, err := ReadTraffic(strings.NewReader(`{"id":"a","time":"yesterday at noon","prompt":"x"}`))
			return err
		}, "noon"},
		"bad JSON": {func() error {
			_, err := ReadTraffic(strings.NewReader(`{"id":"a","prompt":"my card 4111" oops}`))
			return err
		}, "4111"},
		"unknown grade field": {func() error {
			_, err := ReadGrades(strings.NewReader(`{"id":"a","expected":"4","customer_email":"x"}`))
			return err
		}, "customer_email"},
	} {
		err := test.build()
		if err == nil || strings.Contains(err.Error(), test.secret) || !strings.Contains(err.Error(), "line") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWordsKeepSymbolsAndNumbers(t *testing.T) {
	for text, want := range map[string]string{
		"What is 7 + 5?":        "what is 7 + 5",
		"what is 7+5":           "what is 7 + 5",
		"Is 7 > 5?":             "is 7 > 5",
		"Costs 1,250.50 (net)!": "costs 1,250.50 ( net )",
		"“Quoted”, and done.":   "quoted and done",
	} {
		if got := strings.Join(words(text), " "); got != want {
			t.Errorf("words(%q) = %q, want %q", text, got, want)
		}
	}
	hashes := wordHashes(words("a b c d e"))
	if runs := runHashes(hashes, 3); len(runs) != 3 || runs[0] != runHashes(wordHashes(words("a b c")), 3)[0] || runs[2] != runHashes(wordHashes(words("c d e")), 3)[0] {
		t.Fatalf("rolling hashes differ from direct ones: %v", runs)
	}
}

func TestAHalfSurrogateEscapeIsRefused(t *testing.T) {
	for line, refused := range map[string]bool{
		`{"id":"a","prompt":"broken \ud800 text"}`:       true,
		`{"id":"a","prompt":"broken \udc00 text"}`:       true,
		`{"id":"a","prompt":"broken \ud83d\u0041 text"}`: true,
		`{"id":"a","prompt":"a face \ud83d\ude00 here"}`: false,
		`{"id":"a","prompt":"a path C:\\ud800\\x"}`:      false,
		`{"id":"a","prompt":"caf\u00e9 \"quoted\""}`:     false,
	} {
		_, err := ReadTraffic(strings.NewReader(line + "\n"))
		if got := err != nil && strings.Contains(err.Error(), "not valid UTF-8"); got != refused {
			t.Errorf("%s: refused=%v, err=%v", line, got, err)
		}
	}
}

func TestAnItemTheAnswerCheckRefusesIsNamedByItsLine(t *testing.T) {
	records, grades := traffic()
	records[32].ID, grades[2].ID = "ticket-jane-doe", "ticket-jane-doe"
	records[32].Prompt = strings.Repeat("My order arrived late. ", 400)
	_, err := BuildTaskSet(records, grades, taskOptions())
	if err == nil || !strings.Contains(err.Error(), "traffic line 33 cannot be a task item: the request must be") || strings.Contains(err.Error(), "jane") {
		t.Fatalf("got %v", err)
	}
}
