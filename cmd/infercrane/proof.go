package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/endpointproof"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

const (
	proofUsage        = "usage: infercrane proof compare --baseline URL --candidate URL --model NAME [flags] | proof verify FILE [--public-key KEY]"
	proofCompareUsage = "usage: infercrane proof compare --baseline URL --candidate URL --model NAME [--candidate-model NAME] [--copy URL] [--eval-set FILE] [--changes-answers] [--divergence] [--objective METRIC] [--requests N] [--concurrency N] [--input-tokens N] [--output-tokens N] [--pairs N] [--key FILE] [--out FILE] [--output human|json]"
	proofVerifyUsage  = "usage: infercrane proof verify FILE [--public-key KEY]"
)

// proofCommand runs InferCrane's proof on endpoints the caller runs, on this
// machine, with no control plane and no sign-in.
func proofCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(proofUsage)
	}
	switch args[0] {
	case "compare":
		return proofCompareCommand(ctx, os.Stdout, os.Stderr, args[1:], benchmark.Run)
	case "verify":
		return proofVerifyCommand(os.Stdout, args[1:])
	}
	return fmt.Errorf("unknown proof action %q: %s", args[0], proofUsage)
}

func proofCompareCommand(ctx context.Context, stdout, stderr io.Writer, args []string, load endpointproof.LoadFunc) error {
	fs := newFlagSet("proof compare")
	baseline := fs.String("baseline", "", "base URL of the server running your current setup")
	candidate := fs.String("candidate", "", "base URL of the server running the new setup")
	copyURL := fs.String("copy", "", "base URL of a second server running your current setup, to measure how far two servers differ")
	model := fs.String("model", "", "model name the baseline (and the copy) serve")
	candidateModel := fs.String("candidate-model", "", "model name the new setup serves (default: --model)")
	keyEnv := fs.String("api-key-env", "", "variable holding a bearer key every server accepts")
	baselineKeyEnv := fs.String("baseline-key-env", "", "variable holding the baseline's (and the copy's) key")
	candidateKeyEnv := fs.String("candidate-key-env", "", "variable holding the new setup's key")
	evalSet := fs.String("eval-set", "", "eval set JSON for the answer check (default: the built-in prompts)")
	changesAnswers := fs.Bool("changes-answers", false, "the new setup changes weights or precision: its answers must hold within 1 point on a task set")
	divergence := fs.Bool("divergence", false, "also read the KL divergence of the new setup's next-token distribution (evidence only)")
	skipSpeed := fs.Bool("skip-speed", false, "check answers only; the verdict is then UNKNOWN")
	skipAnswers := fs.Bool("skip-answers", false, "measure speed only; the verdict is then UNKNOWN")
	requireCopy := fs.Bool("require-copy", false, "refuse to measure without --copy")
	objective := fs.String("objective", "output_token_throughput", "metric the verdict reads: "+strings.Join(endpointproof.Objectives(), ", "))
	requests := fs.Int("requests", 100, "requests in each run")
	concurrency := fs.Int("concurrency", 10, "requests at once")
	inputTokens := fs.Int("input-tokens", 512, "mean input tokens of a request")
	outputTokens := fs.Int("output-tokens", 128, "output tokens of a request")
	pairs := fs.Int("pairs", endpointproof.DefaultPairs, "runs of the new setup, each between two baseline runs")
	streaming := fs.Bool("streaming", true, "stream answers")
	ttftLimit := fs.Float64("ttft-limit-ms", 0, "p95 first-token limit the new setup must meet")
	tpotLimit := fs.Float64("tpot-limit-ms", 0, "p95 time-per-output-token limit the new setup must meet")
	tokenizer := fs.String("tokenizer", "", "tokenizer AIPerf counts tokens with (default: each server's model)")
	aiperf := fs.String("aiperf", "aiperf", "AIPerf binary")
	runTimeout := fs.Duration("run-timeout", 15*time.Minute, "longest one AIPerf run may take")
	keyFile := fs.String("key", "", "Ed25519 key that signs the proof (infercrane evaluation keygen makes one)")
	outFile := fs.String("out", "", "write the signed proof as JSON to this file")
	onWatch := fs.String("on-watch", "pass", "exit status for WATCH: pass or fail")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *baseline == "" || *candidate == "" || strings.TrimSpace(*model) == "" {
		return errors.New(proofCompareUsage)
	}
	if *output != "human" && *output != "json" && *output != "text" {
		return errors.New(proofCompareUsage)
	}
	if *onWatch != "pass" && *onWatch != "fail" {
		return errors.New("--on-watch must be pass or fail")
	}
	if *runTimeout <= 0 || *runTimeout > 2*time.Hour {
		return errors.New("--run-timeout must be above 0 and at most 2h")
	}
	if *candidateModel == "" {
		*candidateModel = *model
	}
	// os.Getenv("") is "", so an unset flag sends no key.
	baselineKey, candidateKey := os.Getenv(*keyEnv), os.Getenv(*keyEnv)
	if *baselineKeyEnv != "" {
		baselineKey = os.Getenv(*baselineKeyEnv)
	}
	if *candidateKeyEnv != "" {
		candidateKey = os.Getenv(*candidateKeyEnv)
	}
	var signer ed25519.PrivateKey
	if *keyFile != "" {
		body, err := os.ReadFile(*keyFile)
		if err != nil {
			return fmt.Errorf("--key: %w", err)
		}
		if signer, err = passport.DecodePrivateKey(strings.TrimSpace(string(body))); err != nil {
			return fmt.Errorf("--key: %w", err)
		}
	}
	if *outFile != "" {
		if _, err := os.Stat(*outFile); err == nil {
			return fmt.Errorf("refusing to overwrite %s: a saved proof is evidence", *outFile)
		}
	}
	plan := endpointproof.Plan{
		Baseline:  endpointproof.Endpoint{URL: *baseline, Model: strings.TrimSpace(*model), APIKey: baselineKey},
		Candidate: endpointproof.Endpoint{URL: *candidate, Model: strings.TrimSpace(*candidateModel), APIKey: candidateKey},
		Load: endpointproof.Load{Requests: *requests, Concurrency: *concurrency, InputTokens: *inputTokens, OutputTokens: *outputTokens,
			Streaming: *streaming, Pairs: *pairs, TTFTLimitMS: *ttftLimit, TPOTLimitMS: *tpotLimit, Tokenizer: *tokenizer},
		Rules: endpointproof.Rules{Objective: *objective, ChangesAnswers: *changesAnswers, Divergence: *divergence, RequireCopy: *requireCopy,
			CheckSpeed: !*skipSpeed, CheckAnswers: !*skipAnswers},
		EvalSet: qualitycheck.Default(), EvalSetSource: "built-in",
		Rerun: proofRerun(args),
	}
	if *copyURL != "" {
		plan.Copy = &endpointproof.Endpoint{URL: *copyURL, Model: plan.Baseline.Model, APIKey: baselineKey}
	}
	if *evalSet != "" {
		body, err := os.ReadFile(*evalSet)
		if err != nil {
			return fmt.Errorf("read eval set: %w", err)
		}
		set, err := qualitycheck.DecodeEvalSet(body)
		if err != nil {
			return err
		}
		set.Digest = qualitycheck.Digest(body)
		plan.EvalSet, plan.EvalSetSource = set, filepath.Base(*evalSet)
	}
	if plan.Rules.CheckSpeed && load == nil {
		return errors.New("no load runner")
	}
	seed, err := rand.Int(rand.Reader, big.NewInt(1<<30))
	if err != nil {
		return err
	}
	progress := func(step string) {}
	if *output == "human" || *output == "text" {
		progress = func(step string) { _, _ = fmt.Fprintf(stderr, "• %s\n", step) }
	}
	completer := qualitycheck.HTTPCompleter{}
	report, err := endpointproof.Run(ctx, plan, endpointproof.Deps{
		Load: load, Completer: completer, Scorer: completer, AIPerf: *aiperf, RunTimeout: *runTimeout,
		SeedBase: seed.Int64() + 1, Version: version, Progress: progress,
	})
	if err != nil {
		return err
	}
	document, err := endpointproof.Seal(report, signer)
	if err != nil {
		return err
	}
	if *outFile != "" {
		body, _ := json.MarshalIndent(document, "", "  ")
		file, err := os.OpenFile(*outFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return fmt.Errorf("save proof: %w", err)
		}
		if _, err = file.Write(append(body, '\n')); err != nil {
			_ = file.Close()
			return fmt.Errorf("save proof: %w", err)
		}
		if err = file.Close(); err != nil {
			return fmt.Errorf("save proof: %w", err)
		}
	}
	if *output == "json" {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(document); err != nil {
			return err
		}
	} else if _, err = io.WriteString(stdout, endpointproof.Text(document)); err != nil {
		return err
	}
	switch report.Verdict {
	case endpointproof.VerdictBlock, endpointproof.VerdictUnknown:
		return errProofFailed{verdict: report.Verdict}
	case endpointproof.VerdictWatch:
		if *onWatch == "fail" {
			return errProofFailed{verdict: report.Verdict}
		}
	}
	return nil
}

// errProofFailed is returned after the proof was printed, so the exit status
// carries its verdict.
type errProofFailed struct{ verdict string }

func (e errProofFailed) Error() string { return "proof: " + e.verdict + " fails this check" }

// proofRerun is the command that measures the same plan again: the flags as
// given, without the signing key or the output file.
func proofRerun(args []string) string {
	kept := []string{"infercrane", "proof", "compare"}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		name, _, inline := strings.Cut(arg, "=")
		if name == "--key" || name == "-key" || name == "--out" || name == "-out" {
			if !inline {
				index++
			}
			continue
		}
		if strings.ContainsAny(arg, " \t'\"$`\\") {
			arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		kept = append(kept, arg)
	}
	return strings.Join(kept, " ")
}

// proofVerifyCommand checks a saved proof without any network: schema,
// digest, and Ed25519 signature. Any mismatch is an error.
func proofVerifyCommand(stdout io.Writer, args []string) error {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return errors.New(proofVerifyUsage)
	}
	path := args[0]
	fs := newFlagSet("proof verify")
	publicKey := fs.String("public-key", "", "base64 Ed25519 public key the proof must be signed by")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return errors.New(proofVerifyUsage)
	}
	var trusted ed25519.PublicKey
	if *publicKey != "" {
		key, err := passport.DecodePublicKey(*publicKey)
		if err != nil {
			return fmt.Errorf("--public-key: %w", err)
		}
		trusted = key
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	verified, err := endpointproof.Verify(saved, trusted)
	if err != nil {
		return fmt.Errorf("proof verification failed: %w", err)
	}
	trust := "matches --public-key"
	if !verified.Pinned {
		trust = "self-signed: compare it with the signer's public key, or pass --public-key"
	}
	_, err = fmt.Fprintf(stdout, "VERIFIED  %s\nVerdict   %s\nKey       %s (%s)\n", verified.Digest, verified.Verdict, verified.KeyID, trust)
	return err
}
