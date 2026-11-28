package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/dataset"
)

const evaluationSetBuildUsage = "usage: infercrane evaluation set build --traffic FILE --grades FILE --name NAME [--choices A,B,C] [--location local:NAME|s3://...|gs://...|pvc://...] [--train-location URI] [--expires-days 90] [--out DIR] [--register] [--output human|json]"

// evaluationSetBuildCommand turns the customer's own traffic and a few
// graded requests into a task set the answer check grades by its "Answer:"
// line. It runs on the customer's machine and reads only local files; the
// set is written to --out. With --register, only the manifests (names,
// counts, digests, licence, dates) go to the control plane.
func evaluationSetBuildCommand(ctx context.Context, args []string) error {
	fs := newFlagSet("evaluation set build")
	trafficPath := fs.String("traffic", "", "JSON Lines file of your own requests: one {id, time, prompt or messages} a line")
	gradesPath := fs.String("grades", "", "JSON Lines file of graded requests: one {id, expected} a line")
	name := fs.String("name", "", "the set's name: lowercase letters, digits, dots, dashes, or underscores")
	version := fs.String("version", "", "the set's version (default: today's date)")
	choices := fs.String("choices", "", "2 to 4 comma-separated labels, offered as A to D")
	maxTokens := fs.Int("max-tokens", dataset.DefaultTaskTokens, "answer room in tokens, at most 2048")
	noInstruction := fs.Bool("no-instruction", false, "leave prompts as they are: they already ask for an Answer: line")
	location := fs.String("location", "", "where you will keep the set: local:NAME beside your agent (default), s3://..., gs://..., or pvc://NAMESPACE/CLAIM/PATH")
	trainLocation := fs.String("train-location", "", "also write the training side of the split, to keep at local:NAME, s3://..., gs://..., or pvc://...")
	expiresDays := fs.Int("expires-days", 90, "days until the set expires, 1 to 365")
	out := fs.String("out", ".", "directory to write the set and its manifest to")
	register := fs.Bool("register", false, "register the manifests with the control plane; no text is sent")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *trafficPath == "" || *gradesPath == "" || *name == "" {
		return errors.New(evaluationSetBuildUsage)
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *expiresDays < 1 || *expiresDays > 365 {
		return errors.New("--expires-days is 1 to 365")
	}
	created := time.Now().UTC().Truncate(time.Second)
	options := dataset.TaskSetOptions{
		Name: *name, Version: *version, MaxTokens: *maxTokens, NoInstruction: *noInstruction,
		CreatedAt: created, ExpiresAt: created.Add(time.Duration(*expiresDays) * 24 * time.Hour),
	}
	if options.Version == "" {
		options.Version = created.Format(time.DateOnly)
	}
	if *choices != "" {
		for _, choice := range strings.Split(*choices, ",") {
			options.Choices = append(options.Choices, strings.TrimSpace(choice))
		}
	}
	if *location == "" {
		*location = "local:" + *name
	}
	var err error
	if options.Location, err = datasetLocation(*location); err != nil {
		return err
	}
	if *trainLocation != "" {
		train, trainErr := datasetLocation(*trainLocation)
		if trainErr != nil {
			return trainErr
		}
		options.TrainLocation = &train
	}

	var records []dataset.TrafficRecord
	trafficDigest, err := readDigested(*trafficPath, func(reader io.Reader) (readErr error) {
		records, readErr = dataset.ReadTraffic(reader)
		return readErr
	})
	if err != nil {
		return err
	}
	var grades []dataset.Grade
	gradesDigest, err := readDigested(*gradesPath, func(reader io.Reader) (readErr error) {
		grades, readErr = dataset.ReadGrades(reader)
		return readErr
	})
	if err != nil {
		return err
	}
	options.Sources = []string{trafficDigest, gradesDigest}
	build, err := dataset.BuildTaskSet(records, grades, options)
	if err != nil {
		return err
	}

	setManifest, err := json.MarshalIndent(build.SetManifest, "", "  ")
	if err != nil {
		return err
	}
	files := []struct {
		path string
		body []byte
	}{
		{filepath.Join(*out, *name+".task-set.json"), build.Set},
		{filepath.Join(*out, *name+".task-set.manifest.json"), append(setManifest, '\n')},
	}
	manifests := [][]byte{setManifest}
	if build.TrainingManifest != nil {
		trainManifest, marshalErr := json.MarshalIndent(build.TrainingManifest, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		files = append(files, struct {
			path string
			body []byte
		}{filepath.Join(*out, *name+".train.jsonl"), build.Training}, struct {
			path string
			body []byte
		}{filepath.Join(*out, *name+".train.manifest.json"), append(trainManifest, '\n')})
		manifests = append(manifests, trainManifest)
	}
	for _, file := range files {
		if _, statErr := os.Stat(file.path); statErr == nil {
			return fmt.Errorf("%s already exists; choose another --name or --out", file.path)
		}
	}
	written := make([]string, 0, len(files))
	for _, file := range files {
		// The set holds your prompts: only you can read it.
		handle, openErr := os.OpenFile(file.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if openErr != nil {
			return openErr
		}
		_, writeErr := handle.Write(file.body)
		if closeErr := handle.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			return writeErr
		}
		written = append(written, file.path)
	}

	var registered, kept []string
	var keptUntil []string
	if *register {
		cfg, cfgErr := config.LoadClient()
		if cfgErr != nil {
			return cfgErr
		}
		for _, manifest := range manifests {
			var response struct {
				Dataset datasetView `json:"dataset"`
				Created bool        `json:"created"`
			}
			if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/datasets", "", rawRequestBody(manifest), &response); err != nil {
				return fmt.Errorf("the files are written, but registering failed: %w", err)
			}
			if response.Created {
				registered = append(registered, response.Dataset.ContentDigest)
				continue
			}
			// The same set was registered before: its first registration,
			// and that registration's expiry, stand.
			kept = append(kept, response.Dataset.ContentDigest)
			keptUntil = append(keptUntil, datasetExpiry(response.Dataset))
		}
	}

	if *output == "json" {
		result := map[string]any{"files": written, "task_set": build.SetManifest, "report": build.Report, "registered": registered, "already_registered": kept}
		if build.TrainingManifest != nil {
			result["training"] = build.TrainingManifest
		}
		return printJSON(result)
	}
	report := build.Report
	fmt.Printf("Task set %s: %d items, %s\n", *name, report.Items, build.SetManifest.ContentDigest)
	fmt.Printf("  Requests read     %d\n", report.TrafficRecords)
	fmt.Printf("  Graded            %d (%d merged: same text and answer as an earlier item)\n", report.Graded, report.RepeatedGrades)
	for _, merge := range report.Merged {
		fmt.Printf("                    traffic line %d merged into line %d\n", merge.Line, merge.IntoLine)
	}
	fmt.Printf("  Held out from     %s\n", report.SplitAt)
	fmt.Printf("  Before it         %d may train a model (removed: %d same words as an item, %d near copies, %d holding a short item, %d repeats, %d with tools)\n",
		report.Training, report.OverlapExact, report.OverlapNear, report.OverlapContained, report.TrainingRepeats, report.TrainingWithTools)
	fmt.Printf("  After it          %d not graded, not used\n", report.AfterSplit)
	for _, warning := range report.Warnings {
		fmt.Printf("Note: %s.\n", warning)
	}
	fmt.Printf("\nWrote %s (readable only by you).\n", strings.Join(written, ", "))
	if len(registered) > 0 {
		fmt.Printf("Registered %d manifest(s); no prompt or answer was sent.\n", len(registered))
	}
	for index, digest := range kept {
		fmt.Printf("Already registered: %s. Its first registration stands, and so does its expiry (%s).\n", digest, keptUntil[index])
	}
	fmt.Printf("\nNext:\n  Keep the set beside your agent (Helm executor.evalSets) and name it in a run:\n    --eval-set %s\n", build.SetManifest.ContentDigest)
	fmt.Printf("  Or upload it, and InferCrane stores its text:\n    infercrane evaluation set upload %s\n", written[0])
	return nil
}

// readDigested reads a local file through read and returns its sha256.
func readDigested(path string, read func(io.Reader) error) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if err = read(io.TeeReader(file, hash)); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if _, err = io.Copy(hash, file); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// datasetLocation reads where a set is kept from one value.
func datasetLocation(value string) (dataset.Location, error) {
	switch {
	case strings.HasPrefix(value, "local:"):
		return dataset.Location{Kind: dataset.LocationAgentLocal, URI: value}, nil
	case strings.HasPrefix(value, "s3://"), strings.HasPrefix(value, "gs://"):
		return dataset.Location{Kind: dataset.LocationBucket, URI: value}, nil
	case strings.HasPrefix(value, "pvc://"):
		return dataset.Location{Kind: dataset.LocationVolume, URI: value}, nil
	}
	return dataset.Location{}, fmt.Errorf("location %q must be local:NAME, s3://..., gs://..., or pvc://NAMESPACE/CLAIM/PATH", value)
}
