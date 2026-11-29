// Command reading grades a fixed set of answers with the product's own grader
// (qualitycheck.Grade), so a reading taken outside the product scores items
// exactly as the answer check does. The right-size demonstration
// (tools/poc-modal/rules-right-size-demo-2026-11-28.md) uses it for the
// current model's earlier reading of the same items.
//
//	go run ./tools/poc-modal/reading --set task-set.json --answers answers.json
//
// answers.json maps item IDs to answer text. It prints the share right and
// each item's score; an item without an answer is an error.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/infercrane/infercrane/internal/qualitycheck"
)

type reading struct {
	Set        string             `json:"set"`
	SetDigest  string             `json:"set_digest"`
	Items      int                `json:"items"`
	ShareRight float64            `json:"share_right"`
	Scores     map[string]float64 `json:"scores"`
}

func read(set qualitycheck.EvalSet, answers map[string]string) (reading, error) {
	out := reading{Set: set.Name, SetDigest: set.Digest, Items: len(set.Prompts), Scores: make(map[string]float64, len(set.Prompts))}
	total := 0.0
	for _, prompt := range set.Prompts {
		answer, ok := answers[prompt.ID]
		if !ok {
			return reading{}, fmt.Errorf("no answer for item %s", prompt.ID)
		}
		score := qualitycheck.Grade(set.Grading, prompt, answer)
		out.Scores[prompt.ID] = score
		total += score
	}
	if len(set.Prompts) == 0 {
		return reading{}, errors.New("the set has no items")
	}
	out.ShareRight = total / float64(len(set.Prompts))
	return out, nil
}

func run(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("reading", flag.ContinueOnError)
	setPath := flags.String("set", "", "the task set (an infercrane.dev/quality-eval-set file)")
	answersPath := flags.String("answers", "", "a JSON object from item ID to answer text")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *setPath == "" || *answersPath == "" {
		return errors.New("usage: reading --set TASK_SET --answers ANSWERS")
	}
	body, err := os.ReadFile(*setPath)
	if err != nil {
		return err
	}
	set, err := qualitycheck.DecodeEvalSet(body)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*answersPath)
	if err != nil {
		return err
	}
	var answers map[string]string
	if err = json.Unmarshal(raw, &answers); err != nil {
		return fmt.Errorf("answers: %w", err)
	}
	result, err := read(set, answers)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", " ")
	return encoder.Encode(result)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
