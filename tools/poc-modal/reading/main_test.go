package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadingGradesWithTheProductsGrader(t *testing.T) {
	directory := t.TempDir()
	set := `{"schema":"infercrane.dev/quality-eval-set/v1","name":"gsm8k-2","version":"1","grading":"answer_line","max_tokens":1024,"prompts":[` +
		`{"id":"a","prompt":"6 x 7? End with Answer:","expected":["42"]},{"id":"b","prompt":"Pick one. End with Answer:","expected":["C"]}]}`
	if err := os.WriteFile(filepath.Join(directory, "set.json"), []byte(set), 0o600); err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{"a": "Working: 6 x 7 = 42.\nAnswer: 42", "b": "It is B.\nAnswer: B"}
	raw, _ := json.Marshal(answers)
	if err := os.WriteFile(filepath.Join(directory, "answers.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--set", filepath.Join(directory, "set.json"), "--answers", filepath.Join(directory, "answers.json")}, &out); err != nil {
		t.Fatal(err)
	}
	var result reading
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Items != 2 || result.ShareRight != 0.5 || result.Scores["a"] != 1 || result.Scores["b"] != 0 || !strings.HasPrefix(result.SetDigest, "sha256:") {
		t.Fatalf("reading = %+v", result)
	}

	delete(answers, "b")
	raw, _ = json.Marshal(answers)
	if err := os.WriteFile(filepath.Join(directory, "answers.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--set", filepath.Join(directory, "set.json"), "--answers", filepath.Join(directory, "answers.json")}, &out); err == nil || !strings.Contains(err.Error(), "no answer for item b") {
		t.Fatalf("a missing answer must be refused, got %v", err)
	}
	if err := run(nil, &out); err == nil {
		t.Fatal("missing flags must be refused")
	}
}
