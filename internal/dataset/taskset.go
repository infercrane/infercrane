package dataset

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/infercrane/infercrane/internal/licensereview"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// A task set from your own traffic: the customer exports requests from their
// own logs, grades a few of them with the right final answer (a number, a
// letter, or one of up to four labels), and the builder turns the graded
// requests into a task set that the answer check grades by its "Answer:"
// line (qualitycheck.GradingAnswerLine). It runs where the customer's files
// are; nothing here sends text anywhere. The graded requests are the held-out
// side of a split by time: requests from before the first graded one may
// train a model, and any of them that repeats a graded request, exactly or in
// long shared runs of words, is removed. A graded request asked again in other
// words is not found.

const (
	// MaxTrafficRecords bounds the requests one build reads.
	MaxTrafficRecords = 200_000
	// MaxTrafficLineBytes bounds one request in the traffic file.
	MaxTrafficLineBytes = 256 << 10
	// MinTaskItems is the fewest graded items a task set is built from: a
	// paired comparison settles nothing with fewer. A migration verdict
	// needs qualitycheck.MigrationBootstrapMinSamples.
	MinTaskItems = 2
	// OverlapWords is the run of words that two requests share for one to
	// count as a near copy of the other.
	OverlapWords = 13
	// DefaultTaskTokens is the answer room a built task set gives.
	DefaultTaskTokens = 1024
	// MaxChoices is how many labels a set may offer, as letters A to D.
	MaxChoices = 4
)

var (
	recordIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	choiceLetters   = []string{"A", "B", "C", "D"}
)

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
}

// Grade is the right final answer to one traffic record: a number, a letter
// from A to D, or, with choices, one of the labels.
type Grade struct {
	ID       string `json:"id"`
	Expected string `json:"expected"`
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
	// RepeatedGrades are graded requests with the same text as an earlier
	// graded one; the earlier one is kept.
	RepeatedGrades int `json:"repeated_grades"`
	// SplitAt is the first graded request's time, or its line number.
	SplitAt string `json:"split_at"`
	// Training are the requests before the split that may train a model,
	// after removing repeats, tool requests, and overlap with the items.
	Training          int      `json:"training_records"`
	TrainingRepeats   int      `json:"training_repeats_removed"`
	TrainingWithTools int      `json:"training_with_tools_skipped"`
	OverlapExact      int      `json:"overlap_exact_removed"`
	OverlapNear       int      `json:"overlap_near_removed"`
	AfterSplit        int      `json:"after_split_unused"`
	Warnings          []string `json:"warnings,omitempty"`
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
	err := readLines(reader, func(line int, raw []byte) error {
		if len(records) == MaxTrafficRecords {
			return fmt.Errorf("the traffic file holds more than %d requests; export a smaller window", MaxTrafficRecords)
		}
		var record TrafficRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("traffic line %d is not a JSON object: %w", line, err)
		}
		records = append(records, record)
		return nil
	})
	return records, err
}

// ReadGrades reads a JSON Lines grades file, one {"id", "expected"} a line.
// Unknown fields are refused: a grade holds an answer and nothing else.
func ReadGrades(reader io.Reader) ([]Grade, error) {
	var grades []Grade
	err := readLines(reader, func(line int, raw []byte) error {
		if len(grades) == qualitycheck.MaxTaskPrompts*2 {
			return fmt.Errorf("the grades file holds more than %d lines; a task set holds at most %d items", qualitycheck.MaxTaskPrompts*2, qualitycheck.MaxTaskPrompts)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var grade Grade
		if err := decoder.Decode(&grade); err != nil {
			return fmt.Errorf("grades line %d must be {\"id\": ..., \"expected\": ...}: %w", line, err)
		}
		grades = append(grades, grade)
		return nil
	})
	return grades, err
}

func readLines(reader io.Reader, each func(int, []byte) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), MaxTrafficLineBytes)
	line := 0
	for scanner.Scan() {
		line++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		if err := each(line, raw); err != nil {
			return err
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("line %d is longer than %d KiB", line+1, MaxTrafficLineBytes>>10)
	}
	return scanner.Err()
}

// BuildTaskSet turns graded traffic into a task set and, with a training
// location, the training side of the split. Its manifests pass Validate.
func BuildTaskSet(records []TrafficRecord, grades []Grade, options TaskSetOptions, reviewed licensereview.Registry) (TaskSetBuild, error) {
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
	for _, grade := range grades {
		if _, known := index[grade.ID]; !known {
			return TaskSetBuild{}, fmt.Errorf("grade for %q names no request in the traffic file", grade.ID)
		}
		if _, repeated := expected[grade.ID]; repeated {
			return TaskSetBuild{}, fmt.Errorf("request %q is graded twice", grade.ID)
		}
		gold, goldErr := goldAnswer(grade.Expected, options.Choices)
		if goldErr != nil {
			return TaskSetBuild{}, fmt.Errorf("grade for %q: %w", grade.ID, goldErr)
		}
		expected[grade.ID] = gold
	}
	report.Graded = len(expected)

	// The held-out side: graded requests, first occurrence of each text.
	split := len(records)
	var items []qualitycheck.Prompt
	itemKeys := map[string]bool{}
	itemShingles := map[uint64]bool{}
	assistantTurns := false
	for position, record := range records {
		gold, graded := expected[record.ID]
		if !graded {
			continue
		}
		split = min(split, position)
		if hasTools(record) {
			return TaskSetBuild{}, fmt.Errorf("graded request %q uses tools; a task set grades answer text only", record.ID)
		}
		key, words := normalized(record)
		if itemKeys[key] {
			report.RepeatedGrades++
			continue
		}
		itemKeys[key] = true
		for _, shingle := range shingles(words) {
			itemShingles[shingle] = true
		}
		item, itemErr := taskItem(record, gold, options)
		if itemErr != nil {
			return TaskSetBuild{}, itemErr
		}
		assistantTurns = assistantTurns || slices.ContainsFunc(record.Messages, func(message qualitycheck.Message) bool { return message.Role == "assistant" })
		items = append(items, item)
	}
	if len(items) < MinTaskItems || len(items) > qualitycheck.MaxTaskPrompts {
		return TaskSetBuild{}, fmt.Errorf("a task set needs %d to %d graded requests with different text; this build has %d", MinTaskItems, qualitycheck.MaxTaskPrompts, len(items))
	}
	report.Items = len(items)
	if len(items) < qualitycheck.MigrationBootstrapMinSamples {
		report.Warnings = append(report.Warnings, fmt.Sprintf("a migration verdict needs at least %d items; this set has %d", qualitycheck.MigrationBootstrapMinSamples, len(items)))
	}
	report.SplitAt = fmt.Sprintf("line %d", split+1)
	if timed {
		report.SplitAt = earliestGraded(records, expected).UTC().Format(time.RFC3339)
	}

	// The training side: requests before the split, without repeats, tool
	// requests, or overlap with an item.
	splitTime := earliestGraded(records, expected)
	var training []TrafficRecord
	trainingKeys := map[string]bool{}
	for position, record := range records {
		if _, graded := expected[record.ID]; graded {
			continue
		}
		before := position < split
		if timed {
			before = record.Time.Before(splitTime)
		}
		if !before {
			report.AfterSplit++
			continue
		}
		if hasTools(record) {
			report.TrainingWithTools++
			continue
		}
		key, words := normalized(record)
		switch {
		case itemKeys[key]:
			report.OverlapExact++
			continue
		case slices.ContainsFunc(shingles(words), func(shingle uint64) bool { return itemShingles[shingle] }):
			report.OverlapNear++
			continue
		case trainingKeys[key]:
			report.TrainingRepeats++
			continue
		}
		trainingKeys[key] = true
		training = append(training, promptOnly(record))
	}
	report.Training = len(training)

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
		return TaskSetBuild{}, fmt.Errorf("the built task set is not valid: %w", err)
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
	if err = build.SetManifest.Validate(reviewed); err != nil {
		return TaskSetBuild{}, err
	}
	if options.TrainLocation == nil {
		return build, nil
	}
	if len(training) == 0 {
		return TaskSetBuild{}, errors.New("no request comes before the first graded one, so there is nothing to train on; grade later requests or leave out the training location")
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
	if err = build.TrainingManifest.Validate(reviewed); err != nil {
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
	seen := make(map[string]bool, len(records))
	withTime := 0
	for line, record := range records {
		if !recordIDPattern.MatchString(record.ID) {
			return false, fmt.Errorf("request %d: id must be 1 to 64 letters, digits, dots, dashes, or underscores", line+1)
		}
		if seen[record.ID] {
			return false, fmt.Errorf("request id %q is repeated", record.ID)
		}
		seen[record.ID] = true
		switch {
		case record.Messages != nil && (record.Prompt != "" || record.System != ""):
			return false, fmt.Errorf("request %q sets both messages and prompt; give one", record.ID)
		case record.Messages == nil && strings.TrimSpace(record.Prompt) == "":
			return false, fmt.Errorf("request %q has neither a prompt nor messages", record.ID)
		case record.Messages != nil && (len(record.Messages) == 0 || record.Messages[len(record.Messages)-1].Role != "user"):
			return false, fmt.Errorf("request %q must end with the user's turn", record.ID)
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
		return "", fmt.Errorf("expected %q is not one of the choices", expected)
	}
	if len(value) == 1 && value >= "A" && value <= "D" {
		return value, nil
	}
	number, err := strconv.ParseFloat(strings.TrimRight(strings.ReplaceAll(value, ",", ""), "."), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return "", fmt.Errorf("expected %q must be a number or a letter from A to D (or use choices)", expected)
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

// normalized is a request's text for comparison: every message's content
// (or the system and prompt), lowercased, with anything but letters and
// digits as a space. It returns the text's sha256 and its words.
func normalized(record TrafficRecord) (string, []string) {
	parts := []string{record.System, record.Prompt}
	for _, message := range record.Messages {
		parts = append(parts, message.Content)
	}
	words := strings.FieldsFunc(strings.ToLower(strings.Join(parts, " ")), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	sum := sha256.Sum256([]byte(strings.Join(words, " ")))
	return hex.EncodeToString(sum[:]), words
}

// shingles are the hashes of every run of OverlapWords words. A text shorter
// than that has none and is compared only exactly.
func shingles(words []string) []uint64 {
	if len(words) < OverlapWords {
		return nil
	}
	out := make([]uint64, 0, len(words)-OverlapWords+1)
	for start := 0; start+OverlapWords <= len(words); start++ {
		hash := fnv.New64a()
		_, _ = io.WriteString(hash, strings.Join(words[start:start+OverlapWords], " "))
		out = append(out, hash.Sum64())
	}
	return out
}
