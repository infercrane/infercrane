package dataset

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// A task set from your own traffic: the customer exports requests from their
// own logs, grades a few of them with the right final answer (a number, a
// letter, or one of up to four labels), and the builder turns the graded
// requests into a task set that the answer check grades by its "Answer:"
// line (qualitycheck.GradingAnswerLine). It runs where the customer's files
// are; nothing here sends text anywhere. The graded requests are the held-out
// side of a split by time: requests from before the first graded one may
// train a model. The overlap check compares what the user sees (the prompt
// and the conversation's turns, never the system prompt) and removes a
// request from the training side when it has an item's words, shares a run of
// OverlapWords words with one, or holds a whole item of MinContainedWords to
// OverlapWords-1 words. It does not find an item asked again in other words,
// an item of fewer than MinContainedWords words inside a longer request, or a
// short request that is only part of a longer item.

const (
	// MaxTrafficRecords bounds the requests one build reads.
	MaxTrafficRecords = 200_000
	// MaxTrafficLineBytes bounds one request in the traffic file.
	MaxTrafficLineBytes = 256 << 10
	// MaxTrafficBytes bounds the whole traffic file, so a build never holds
	// more than this much of it in memory.
	MaxTrafficBytes = 256 << 20
	// MaxGradesBytes bounds the grades file.
	MaxGradesBytes = 16 << 20
	// MinTaskItems is the fewest graded items a task set is built from: a
	// paired comparison settles nothing with fewer. A migration verdict
	// needs qualitycheck.MigrationBootstrapMinSamples.
	MinTaskItems = 2
	// OverlapWords is the run of words that two requests share for one to
	// count as a near copy of the other.
	OverlapWords = 13
	// MinContainedWords is the fewest words an item has for the overlap
	// check to find it whole inside a longer request. A shorter item is
	// found only as a whole request.
	MinContainedWords = 4
	// DefaultTaskTokens is the answer room a built task set gives.
	DefaultTaskTokens = 1024
	// MaxChoices is how many labels a set may offer, as letters A to D.
	MaxChoices = 4
)

var (
	recordIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	choiceLetters   = []string{"A", "B", "C", "D"}
)

// plainPunctuation is dropped when texts are compared. Any other symbol, such
// as + - * / = < > % ( ), can change what is asked, so it counts as a word.
const plainPunctuation = ".,;:!?\"'`‘’“”«»¡¿…"

// TrafficRecord is one request from the customer's traffic file: a prompt
// with an optional system message, or a conversation that ends with the
// user's turn. Time is when it was received; give every record a time, or
// none, and the file's order is the order of time. Other fields on a line,
// such as the answer that was served, are ignored and never written.
type TrafficRecord struct {
	ID       string                 `json:"id"`
	Time     time.Time              `json:"time,omitzero"`
	System   string                 `json:"system,omitempty"`
	Prompt   string                 `json:"prompt,omitempty"`
	Messages []qualitycheck.Message `json:"messages,omitempty"`
	// Line is the record's line in the traffic file, for messages. It is
	// never written.
	Line int `json:"-"`
}

// Grade is the right final answer to one traffic record: a number, a letter
// from A to D, or, with choices, one of the labels.
type Grade struct {
	ID       string `json:"id"`
	Expected string `json:"expected"`
	// Line is the grade's line in the grades file, for messages.
	Line int `json:"-"`
}

// TaskSetOptions name the set and where it will be kept.
type TaskSetOptions struct {
	Name, Version string
	// Choices are 2 to 4 labels offered as A to D, for a workload that
	// picks one of them (a category, a route, a yes or no).
	Choices []string
	// MaxTokens is each answer's room; 0 is DefaultTaskTokens.
	MaxTokens int
	// NoInstruction leaves prompts as they are, for traffic that already
	// asks for an "Answer:" line.
	NoInstruction bool
	// Location is where the task set will be kept, usually beside the agent.
	Location Location
	// TrainLocation, when set, also writes the training side of the split.
	TrainLocation *Location
	CreatedAt     time.Time
	ExpiresAt     time.Time
	// Sources are the digests of the files the set was cut from.
	Sources []string
}

// TaskSetReport counts what the build did; it holds no text.
type TaskSetReport struct {
	TrafficRecords int `json:"traffic_records"`
	Graded         int `json:"graded"`
	Items          int `json:"items"`
	// RepeatedGrades are graded requests merged into an earlier item: the
	// same text and the same answer once case, spacing, and plain
	// punctuation are ignored. Merged names each by its traffic line.
	RepeatedGrades int          `json:"repeated_grades"`
	Merged         []GradeMerge `json:"merged_grades,omitempty"`
	// SplitAt is the first graded request's time, or its line number.
	SplitAt string `json:"split_at"`
	// Training are the requests before the split that may train a model,
	// after removing repeats, tool requests, and overlap with the items.
	Training          int `json:"training_records"`
	TrainingRepeats   int `json:"training_repeats_removed"`
	TrainingWithTools int `json:"training_with_tools_skipped"`
	OverlapExact      int `json:"overlap_exact_removed"`
	OverlapNear       int `json:"overlap_near_removed"`
	// OverlapContained are requests holding a whole item of
	// MinContainedWords to OverlapWords-1 words.
	OverlapContained int      `json:"overlap_contained_removed"`
	AfterSplit       int      `json:"after_split_unused"`
	Warnings         []string `json:"warnings,omitempty"`
}

// GradeMerge is a graded request merged into an earlier item with the same
// text and answer, by their lines in the traffic file.
type GradeMerge struct {
	Line     int `json:"traffic_line"`
	IntoLine int `json:"into_traffic_line"`
}

// TaskSetBuild is a built task set, its manifest, the optional training side,
// and the counts.
type TaskSetBuild struct {
	Set              []byte
	SetManifest      Manifest
	Training         []byte
	TrainingManifest *Manifest
	Report           TaskSetReport
}

// ReadTraffic reads a JSON Lines traffic file, one request a line, within
// MaxTrafficRecords and MaxTrafficLineBytes. Blank lines are skipped.
func ReadTraffic(reader io.Reader) ([]TrafficRecord, error) {
	var records []TrafficRecord
	err := readLines(reader, "traffic", MaxTrafficBytes, func(line int, raw []byte) error {
		if len(records) == MaxTrafficRecords {
			return fmt.Errorf("the traffic file holds more than %d requests; export a smaller window", MaxTrafficRecords)
		}
		var record TrafficRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("traffic line %d: %s", line, jsonProblem(err))
		}
		record.Line = line
		records = append(records, record)
		return nil
	})
	return records, err
}

// ReadGrades reads a JSON Lines grades file, one {"id", "expected"} a line,
// within MaxGradesBytes. Unknown fields are refused: a grade holds an answer
// and nothing else.
func ReadGrades(reader io.Reader) ([]Grade, error) {
	var grades []Grade
	err := readLines(reader, "grades", MaxGradesBytes, func(line int, raw []byte) error {
		if len(grades) == qualitycheck.MaxTaskPrompts*2 {
			return fmt.Errorf("the grades file holds more than %d lines; a task set holds at most %d items", qualitycheck.MaxTaskPrompts*2, qualitycheck.MaxTaskPrompts)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var grade Grade
		if err := decoder.Decode(&grade); err != nil {
			return fmt.Errorf("grades line %d must be {\"id\": ..., \"expected\": ...}: %s", line, jsonProblem(err))
		}
		grade.Line = line
		grades = append(grades, grade)
		return nil
	})
	return grades, err
}

// readLines reads a JSON Lines file of at most maxBytes, refusing a line that
// is not valid UTF-8. Errors name the file and the line, never its text.
func readLines(reader io.Reader, file string, maxBytes int, each func(int, []byte) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), MaxTrafficLineBytes)
	line, total := 0, 0
	for scanner.Scan() {
		line++
		if total += len(scanner.Bytes()) + 1; total > maxBytes {
			return fmt.Errorf("the %s file is larger than %d MiB; export a smaller window", file, maxBytes>>20)
		}
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		if !utf8.Valid(raw) || loneSurrogate(raw) {
			return fmt.Errorf("%s line %d is not valid UTF-8", file, line)
		}
		if err := each(line, raw); err != nil {
			return err
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("%s line %d is longer than %d KiB", file, line+1, MaxTrafficLineBytes>>10)
	}
	return scanner.Err()
}

// loneSurrogate is true when a JSON line escapes half of a UTF-16 surrogate
// pair (such as \ud800 alone), which a decoder would silently turn into
// U+FFFD. Backslashes occur only inside JSON strings, so each one starts an
// escape.
func loneSurrogate(raw []byte) bool {
	escaped := func(at int) (rune, bool) {
		if at+6 > len(raw) || raw[at] != '\\' || raw[at+1] != 'u' {
			return 0, false
		}
		value, err := strconv.ParseUint(string(raw[at+2:at+6]), 16, 16)
		return rune(value), err == nil
	}
	for at := 0; at < len(raw); at++ {
		if raw[at] != '\\' {
			continue
		}
		value, ok := escaped(at)
		switch {
		case !ok:
			at++ // a one-character escape, such as \\ or \"
		case value >= 0xDC00 && value <= 0xDFFF:
			return true
		case value >= 0xD800 && value <= 0xDBFF:
			low, lowOK := escaped(at + 6)
			if !lowOK || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			at += 11
		default:
			at += 5
		}
	}
	return false
}

// invalidItem names the first item the answer check refuses by its traffic
// line. The check's own message quotes an item's ID, which is the customer's
// request ID, so the ID is replaced.
func invalidItem(set qualitycheck.EvalSet, lines []int, whole error) error {
	for index, item := range set.Prompts {
		single := set
		single.Prompts = []qualitycheck.Prompt{item}
		body, err := json.Marshal(single)
		if err != nil {
			continue
		}
		if _, err = qualitycheck.DecodeEvalSet(body); err != nil {
			return fmt.Errorf("traffic line %d cannot be a task item: %s", lines[index], withoutID(err.Error(), item.ID))
		}
	}
	reason := whole.Error()
	for _, item := range set.Prompts {
		reason = withoutID(reason, item.ID)
	}
	return fmt.Errorf("the built task set is not valid: %s", reason)
}

func withoutID(message, id string) string {
	quoted := strconv.Quote(id)
	return strings.ReplaceAll(strings.ReplaceAll(message, "prompt "+quoted, "the request"), quoted, "the request")
}

// jsonProblem says what is wrong with a line without quoting it.
func jsonProblem(err error) string {
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	var clock *time.ParseError
	switch {
	case errors.As(err, &syntax):
		return fmt.Sprintf("not valid JSON (at byte %d)", syntax.Offset)
	case errors.As(err, &mistyped) && mistyped.Field != "":
		return "field " + mistyped.Field + " has the wrong type"
	case errors.As(err, &clock):
		return "a time is not in RFC 3339 form"
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return "a field it does not know"
	default:
		return "not a JSON object of the expected form"
	}
}

// BuildTaskSet turns graded traffic into a task set and, with a training
// location, the training side of the split. Its manifests pass Validate.
func BuildTaskSet(records []TrafficRecord, grades []Grade, options TaskSetOptions) (TaskSetBuild, error) {
	if err := validateOptions(options); err != nil {
		return TaskSetBuild{}, err
	}
	report := TaskSetReport{TrafficRecords: len(records)}
	timed, err := checkRecords(records)
	if err != nil {
		return TaskSetBuild{}, err
	}
	index := make(map[string]int, len(records))
	for position, record := range records {
		index[record.ID] = position
	}
	expected := make(map[string]string, len(grades))
	gradeLines := make(map[string]int, len(grades))
	for position, grade := range grades {
		line := lineOf(grade.Line, position)
		if _, known := index[grade.ID]; !known {
			return TaskSetBuild{}, fmt.Errorf("grades line %d: its id names no request in the traffic file", line)
		}
		if earlier, repeated := gradeLines[grade.ID]; repeated {
			return TaskSetBuild{}, fmt.Errorf("grades line %d grades the same request as line %d", line, earlier)
		}
		gold, goldErr := goldAnswer(grade.Expected, options.Choices)
		if goldErr != nil {
			return TaskSetBuild{}, fmt.Errorf("grades line %d: %w", line, goldErr)
		}
		expected[grade.ID], gradeLines[grade.ID] = gold, line
	}
	report.Graded = len(expected)

	// The held-out side: every graded request is an item, except one with the
	// same text and the same answer as an earlier item, which is merged into
	// it and reported.
	type kept struct {
		position int
		gold     string
	}
	split := len(records)
	var items []qualitycheck.Prompt
	var itemLines []int
	keptByKey := map[string][]kept{}
	itemTexts := map[string]bool{}
	itemRuns := map[uint64]bool{}
	shortItems := map[int]map[uint64]bool{}
	assistantTurns := false
	for position, record := range records {
		gold, graded := expected[record.ID]
		if !graded {
			continue
		}
		split = min(split, position)
		line := lineOf(record.Line, position)
		if hasTools(record) {
			return TaskSetBuild{}, fmt.Errorf("traffic line %d: a graded request uses tools; a task set grades answer text only", line)
		}
		key := textKey(requestWords(record))
		earlier := keptByKey[key]
		if same := slices.IndexFunc(earlier, func(item kept) bool { return item.gold == gold }); same >= 0 {
			report.Merged = append(report.Merged, GradeMerge{Line: line, IntoLine: lineOf(records[earlier[same].position].Line, earlier[same].position)})
			continue
		}
		for _, item := range earlier {
			first := records[item.position]
			if sameRequest(first, record) {
				return TaskSetBuild{}, fmt.Errorf("traffic lines %d and %d are the same request with different grades (grades lines %d and %d); correct one of them",
					lineOf(first.Line, item.position), line, gradeLines[first.ID], gradeLines[record.ID])
			}
			report.Warnings = append(report.Warnings, fmt.Sprintf("traffic lines %d and %d differ only in case, spacing, or punctuation and are graded differently, so both are items", lineOf(first.Line, item.position), line))
		}
		keptByKey[key] = append(earlier, kept{position, gold})
		visible := visibleWords(record)
		itemTexts[textKey(visible)] = true
		switch hashes := wordHashes(visible); {
		case len(visible) >= OverlapWords:
			for _, run := range runHashes(hashes, OverlapWords) {
				itemRuns[run] = true
			}
		case len(visible) >= MinContainedWords:
			if shortItems[len(visible)] == nil {
				shortItems[len(visible)] = map[uint64]bool{}
			}
			shortItems[len(visible)][runHashes(hashes, len(visible))[0]] = true
		}
		item, itemErr := taskItem(record, gold, options)
		if itemErr != nil {
			return TaskSetBuild{}, itemErr
		}
		assistantTurns = assistantTurns || slices.ContainsFunc(record.Messages, func(message qualitycheck.Message) bool { return message.Role == "assistant" })
		items = append(items, item)
		itemLines = append(itemLines, line)
	}
	report.RepeatedGrades = len(report.Merged)
	if len(items) < MinTaskItems || len(items) > qualitycheck.MaxTaskPrompts {
		return TaskSetBuild{}, fmt.Errorf("a task set needs %d to %d graded requests with different text; this build has %d", MinTaskItems, qualitycheck.MaxTaskPrompts, len(items))
	}
	report.Items = len(items)
	if len(items) < qualitycheck.MigrationBootstrapMinSamples {
		report.Warnings = append(report.Warnings, fmt.Sprintf("a migration verdict needs at least %d items; this set has %d", qualitycheck.MigrationBootstrapMinSamples, len(items)))
	}
	report.SplitAt = fmt.Sprintf("line %d", lineOf(records[split].Line, split))
	if timed {
		report.SplitAt = earliestGraded(records, expected).UTC().Format(time.RFC3339)
	}

	// The training side: requests before the split, without repeats, tool
	// requests, or overlap with an item. Overlap is read on what the user
	// sees, so a shared system prompt never counts.
	splitTime := earliestGraded(records, expected)
	var training []TrafficRecord
	trainingKeys := map[string]bool{}
	before := 0
	for position, record := range records {
		if _, graded := expected[record.ID]; graded {
			continue
		}
		isBefore := position < split
		if timed {
			isBefore = record.Time.Before(splitTime)
		}
		if !isBefore {
			report.AfterSplit++
			continue
		}
		before++
		if hasTools(record) {
			report.TrainingWithTools++
			continue
		}
		visible := visibleWords(record)
		hashes := wordHashes(visible)
		switch {
		case len(visible) > 0 && itemTexts[textKey(visible)]:
			report.OverlapExact++
			continue
		case slices.ContainsFunc(runHashes(hashes, OverlapWords), func(run uint64) bool { return itemRuns[run] }):
			report.OverlapNear++
			continue
		case holdsShortItem(hashes, shortItems):
			report.OverlapContained++
			continue
		}
		key := textKey(requestWords(record))
		if trainingKeys[key] {
			report.TrainingRepeats++
			continue
		}
		trainingKeys[key] = true
		training = append(training, promptOnly(record))
	}
	report.Training = len(training)
	if removed := report.OverlapExact + report.OverlapNear + report.OverlapContained; removed >= 10 && removed*2 > before {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d of the %d requests before the split share words with an item; if your prompts share a long template, send it as the system prompt, which the overlap check leaves out", removed, before))
	}

	set := qualitycheck.EvalSet{Schema: qualitycheck.EvalSetSchemaV1, Name: options.Name, Version: options.Version, Grading: qualitycheck.GradingAnswerLine, MaxTokens: options.MaxTokens, Prompts: items}
	if slices.ContainsFunc(items, func(item qualitycheck.Prompt) bool { return item.Messages != nil }) {
		set.Schema = qualitycheck.EvalSetSchemaV2
	}
	if set.MaxTokens == 0 {
		set.MaxTokens = DefaultTaskTokens
	}
	body, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return TaskSetBuild{}, err
	}
	body = append(body, '\n')
	decoded, err := qualitycheck.DecodeEvalSet(body)
	if err != nil {
		return TaskSetBuild{}, invalidItem(set, itemLines, err)
	}
	authorship := Authorship{WrittenBy: WrittenByPeople}
	if assistantTurns {
		// Earlier answers in a conversation were written by a model whose
		// name the traffic file does not give.
		authorship.WrittenBy = WrittenByUnknown
	}
	build := TaskSetBuild{Set: body, Report: report}
	build.SetManifest = Manifest{
		Schema: SchemaV1, Name: options.Name, Version: options.Version, Kind: KindTask, Source: SourceFile, Uses: []Use{UseEvaluation},
		Location: options.Location, ContentDigest: decoded.Digest, Records: len(items), Bytes: int64(len(body)),
		License: License{SPDX: CustomerOwned}, Authorship: authorship, CreatedAt: options.CreatedAt, ExpiresAt: options.ExpiresAt, DerivedFrom: options.Sources,
	}
	if err = build.SetManifest.Validate(); err != nil {
		return TaskSetBuild{}, err
	}
	if options.TrainLocation == nil {
		return build, nil
	}
	if len(training) == 0 {
		if before == 0 {
			return TaskSetBuild{}, errors.New("no request comes before the first graded one, so there is nothing to train on; grade later requests or leave out the training location")
		}
		return TaskSetBuild{}, fmt.Errorf("all %d requests before the split were removed (%d same words as an item, %d near copies, %d holding a short item, %d repeats, %d with tools), so there is nothing to train on; leave out the training location",
			before, report.OverlapExact, report.OverlapNear, report.OverlapContained, report.TrainingRepeats, report.TrainingWithTools)
	}
	var lines bytes.Buffer
	for _, record := range training {
		encoded, encodeErr := json.Marshal(record)
		if encodeErr != nil {
			return TaskSetBuild{}, encodeErr
		}
		lines.Write(encoded)
		lines.WriteByte('\n')
	}
	build.Training = lines.Bytes()
	sum := sha256.Sum256(build.Training)
	trainingAuthorship := Authorship{WrittenBy: WrittenByPeople}
	if slices.ContainsFunc(training, func(record TrafficRecord) bool {
		return slices.ContainsFunc(record.Messages, func(message qualitycheck.Message) bool { return message.Role == "assistant" })
	}) {
		trainingAuthorship.WrittenBy = WrittenByUnknown
	}
	build.TrainingManifest = &Manifest{
		Schema: SchemaV1, Name: options.Name + "-train", Version: options.Version, Kind: KindPrompts, Source: SourceFile, Uses: []Use{UseTraining},
		Location: *options.TrainLocation, ContentDigest: "sha256:" + hex.EncodeToString(sum[:]), Records: len(training), Bytes: int64(len(build.Training)),
		License: License{SPDX: CustomerOwned}, Authorship: trainingAuthorship, CreatedAt: options.CreatedAt, ExpiresAt: options.ExpiresAt, DerivedFrom: options.Sources,
	}
	if err = build.TrainingManifest.Validate(); err != nil {
		return TaskSetBuild{}, err
	}
	return build, nil
}

func validateOptions(options TaskSetOptions) error {
	if !namePattern.MatchString(options.Name) || len(options.Name) > 58 {
		return errors.New("name the set with 1 to 58 lowercase letters, digits, dots, dashes, or underscores")
	}
	if !versionPattern.MatchString(options.Version) {
		return errors.New("the set's version is 1 to 64 letters, digits, dots, dashes, or underscores")
	}
	if options.MaxTokens < 0 || options.MaxTokens > 2048 {
		return errors.New("answer room is 1 to 2048 tokens")
	}
	if len(options.Choices) == 1 || len(options.Choices) > MaxChoices {
		return fmt.Errorf("offer 2 to %d choices, or none", MaxChoices)
	}
	for index, choice := range options.Choices {
		if strings.TrimSpace(choice) == "" || len(choice) > 64 || slices.ContainsFunc(options.Choices[:index], func(earlier string) bool { return strings.EqualFold(earlier, choice) }) {
			return errors.New("each choice is a distinct label of 1 to 64 characters")
		}
	}
	return nil
}

// checkRecords requires distinct IDs, a prompt or a conversation that ends
// with the user's turn, and a time on every record or on none.
func checkRecords(records []TrafficRecord) (bool, error) {
	seen := make(map[string]int, len(records))
	withTime := 0
	for position, record := range records {
		line := lineOf(record.Line, position)
		if !recordIDPattern.MatchString(record.ID) {
			return false, fmt.Errorf("traffic line %d: id must be 1 to 64 letters, digits, dots, dashes, or underscores", line)
		}
		if earlier, repeated := seen[record.ID]; repeated {
			return false, fmt.Errorf("traffic line %d repeats the id of line %d", line, earlier)
		}
		seen[record.ID] = line
		switch {
		case record.Messages != nil && (record.Prompt != "" || record.System != ""):
			return false, fmt.Errorf("traffic line %d sets both messages and prompt; give one", line)
		case record.Messages == nil && strings.TrimSpace(record.Prompt) == "":
			return false, fmt.Errorf("traffic line %d has neither a prompt nor messages", line)
		case record.Messages != nil && (len(record.Messages) == 0 || record.Messages[len(record.Messages)-1].Role != "user"):
			return false, fmt.Errorf("traffic line %d must end with the user's turn", line)
		}
		if !record.Time.IsZero() {
			withTime++
		}
	}
	if withTime != 0 && withTime != len(records) {
		return false, errors.New("give every request a time, or none (then the file's order is the order of time)")
	}
	return withTime > 0, nil
}

// goldAnswer is the answer a task item is graded against: a letter for a
// choice or an A-to-D answer, else a number as the task set writes it.
func goldAnswer(expected string, choices []string) (string, error) {
	value := strings.TrimSpace(expected)
	if len(choices) > 0 {
		for index, choice := range choices {
			if strings.EqualFold(value, strings.TrimSpace(choice)) || strings.EqualFold(value, choiceLetters[index]) {
				return choiceLetters[index], nil
			}
		}
		return "", errors.New("expected is not one of the choices")
	}
	if len(value) == 1 && value >= "A" && value <= "D" {
		return value, nil
	}
	number, err := strconv.ParseFloat(strings.TrimRight(strings.ReplaceAll(value, ",", ""), "."), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return "", errors.New("expected must be a number or a letter from A to D (or use choices)")
	}
	return value, nil
}

// taskItem is one graded request as a task item: the request's prompt or
// conversation, with the instruction to end on an "Answer:" line added to
// the user's last turn.
func taskItem(record TrafficRecord, gold string, options TaskSetOptions) (qualitycheck.Prompt, error) {
	instruction := ""
	if !options.NoInstruction {
		instruction = "\n\nEnd your reply with a line of the form \"Answer: <number>\"."
		if len(options.Choices) > 0 {
			offered := make([]string, len(options.Choices))
			for index, choice := range options.Choices {
				offered[index] = choiceLetters[index] + ") " + strings.TrimSpace(choice)
			}
			instruction = "\n\nChoose one of: " + strings.Join(offered, "  ") + "\nEnd your reply with a line of the form \"Answer: <letter>\"."
		} else if len(gold) == 1 && gold >= "A" && gold <= "D" {
			instruction = "\n\nEnd your reply with a line of the form \"Answer: <letter>\"."
		}
	}
	item := qualitycheck.Prompt{ID: record.ID, Expected: []string{gold}}
	if record.Messages != nil {
		item.Messages = append([]qualitycheck.Message(nil), record.Messages...)
		last := len(item.Messages) - 1
		item.Messages[last].Content += instruction
		return item, nil
	}
	item.System, item.Prompt = record.System, record.Prompt+instruction
	return item, nil
}

func hasTools(record TrafficRecord) bool {
	return slices.ContainsFunc(record.Messages, func(message qualitycheck.Message) bool {
		return message.Role == "tool" || len(message.ToolCalls) > 0 || message.ToolCallID != ""
	})
}

func promptOnly(record TrafficRecord) TrafficRecord {
	return TrafficRecord{ID: record.ID, Time: record.Time, System: record.System, Prompt: record.Prompt, Messages: record.Messages}
}

func earliestGraded(records []TrafficRecord, expected map[string]string) time.Time {
	var earliest time.Time
	for _, record := range records {
		if _, graded := expected[record.ID]; graded && (earliest.IsZero() || record.Time.Before(earliest)) {
			earliest = record.Time
		}
	}
	return earliest
}

// lineOf is a record's line in its file, or its position for records that
// were not read from one.
func lineOf(line, position int) int {
	if line > 0 {
		return line
	}
	return position + 1
}

// sameRequest is true when two records ask exactly the same, whatever their
// IDs and times.
func sameRequest(a, b TrafficRecord) bool {
	a.ID, a.Time, a.Line = "", time.Time{}, 0
	b.ID, b.Time, b.Line = "", time.Time{}, 0
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// requestWords are a whole request's words: the system prompt and every turn.
func requestWords(record TrafficRecord) []string {
	parts := []string{record.System, record.Prompt}
	for _, message := range record.Messages {
		parts = append(parts, message.Content)
	}
	return words(strings.Join(parts, "\n"))
}

// visibleWords are the words the user sees: the prompt, or the
// conversation's turns other than system messages. The overlap check reads
// these, so a system prompt shared by all traffic never counts as overlap.
func visibleWords(record TrafficRecord) []string {
	parts := []string{record.Prompt}
	for _, message := range record.Messages {
		if message.Role != "system" {
			parts = append(parts, message.Content)
		}
	}
	return words(strings.Join(parts, "\n"))
}

// words is text as compared: lowercased runs of letters and digits (a number
// keeps its decimal point or thousands separator), and every other symbol as
// a word of its own, so "7 + 5" and "7 - 5" differ. Spaces and plain
// punctuation are dropped.
func words(text string) []string {
	runes := []rune(strings.ToLower(text))
	var out []string
	for start := 0; start < len(runes); {
		r := runes[start]
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			end := start + 1
			for end < len(runes) {
				next := runes[end]
				number := (next == '.' || next == ',') && end+1 < len(runes) && unicode.IsDigit(runes[end-1]) && unicode.IsDigit(runes[end+1])
				if !unicode.IsLetter(next) && !unicode.IsDigit(next) && !number {
					break
				}
				end++
			}
			out = append(out, string(runes[start:end]))
			start = end
		case unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(plainPunctuation, r):
			start++
		default:
			out = append(out, string(r))
			start++
		}
	}
	return out
}

// textKey is the sha256 of words, for exact comparison.
func textKey(words []string) string {
	sum := sha256.Sum256([]byte(strings.Join(words, " ")))
	return hex.EncodeToString(sum[:])
}

// runBase is the FNV prime, used as the base of a rolling hash of words.
const runBase = 1099511628211

// wordHashes are each word's FNV-1a hash.
func wordHashes(words []string) []uint64 {
	out := make([]uint64, len(words))
	for index, word := range words {
		hash := uint64(14695981039346656037)
		for position := 0; position < len(word); position++ {
			hash ^= uint64(word[position])
			hash *= runBase
		}
		out[index] = hash
	}
	return out
}

// runHashes are the hashes of every run of length words, rolling, so a
// request costs one pass for each length. Fewer words than length give none.
func runHashes(words []uint64, length int) []uint64 {
	if length < 1 || len(words) < length {
		return nil
	}
	power := uint64(1)
	for range length - 1 {
		power *= runBase
	}
	out := make([]uint64, 0, len(words)-length+1)
	var hash uint64
	for index, word := range words {
		if index >= length {
			hash -= words[index-length] * power
		}
		hash = hash*runBase + word
		if index >= length-1 {
			out = append(out, hash)
		}
	}
	return out
}

// holdsShortItem is true when a request's words hold a whole item of
// MinContainedWords to OverlapWords-1 words.
func holdsShortItem(words []uint64, items map[int]map[uint64]bool) bool {
	for length, hashes := range items {
		if slices.ContainsFunc(runHashes(words, length), func(run uint64) bool { return hashes[run] }) {
			return true
		}
	}
	return false
}
