package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/dataset"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// writeTraffic writes 40 requests, the last 32 graded, and the answers that
// were served beside them, which the build must never copy.
func writeTraffic(t *testing.T, directory string) (string, string) {
	t.Helper()
	var traffic, grades strings.Builder
	for index := 1; index <= 40; index++ {
		fmt.Fprintf(&traffic, `{"id":"req-%02d","time":"2026-11-27T%02d:%02d:00Z","prompt":"Order %d: what do %d items at 3 dollars cost?","response":"served answer %d"}`+"\n", index, index/60, index%60, index, index, index)
		if index > 8 {
			fmt.Fprintf(&grades, `{"id":"req-%02d","expected":"%d"}`+"\n", index, index*3)
		}
	}
	trafficPath, gradesPath := filepath.Join(directory, "requests.jsonl"), filepath.Join(directory, "grades.jsonl")
	if err := os.WriteFile(trafficPath, []byte(traffic.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gradesPath, []byte(grades.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return trafficPath, gradesPath
}

func TestEvaluationSetBuildWritesTheSetLocallyAndRegistersOnlyManifests(t *testing.T) {
	directory := t.TempDir()
	trafficPath, gradesPath := writeTraffic(t, directory)
	var mu sync.Mutex
	var registered []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/datasets" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		registered = append(registered, string(body))
		mu.Unlock()
		manifest, err := dataset.DecodeManifest(body)
		if err != nil {
			t.Errorf("the CLI sent an invalid manifest: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		// The training side was registered before: its first registration stands.
		if strings.HasSuffix(manifest.Name, "-train") {
			_ = json.NewEncoder(w).Encode(map[string]any{"dataset": map[string]any{"content_digest": manifest.ContentDigest, "expires_at": "2027-02-26T09:00:00Z"}, "created": false})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"dataset": map[string]any{"content_digest": manifest.ContentDigest}, "created": true})
	}))
	defer server.Close()
	t.Setenv("INFERCRANE_URL", server.URL)
	t.Setenv("INFERCRANE_API_KEY", "test-secret")
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(directory, "missing-client.json"))

	output, err := captureStdout(t, func() error {
		return evaluationSetCommand(context.Background(), []string{"build", "--traffic", trafficPath, "--grades", gradesPath, "--name", "support-tasks", "--out", directory, "--train-location", "pvc://inference/datasets/support-train", "--register"})
	})
	if err != nil {
		t.Fatal(err)
	}
	setPath := filepath.Join(directory, "support-tasks.task-set.json")
	body, err := os.ReadFile(setPath)
	if err != nil {
		t.Fatal(err)
	}
	set, err := qualitycheck.DecodeEvalSet(body)
	if err != nil || !set.Task() || len(set.Prompts) != 32 {
		t.Fatalf("set = %+v err=%v", set, err)
	}
	for _, path := range []string{setPath, filepath.Join(directory, "support-tasks.train.jsonl")} {
		info, statErr := os.Stat(path)
		if statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s must be readable only by its owner: %v %v", path, info.Mode(), statErr)
		}
		written, _ := os.ReadFile(path)
		if strings.Contains(string(written), "served answer") {
			t.Fatalf("%s holds an answer that was served", path)
		}
	}
	if len(registered) != 2 {
		t.Fatalf("registered %d manifests, want the set's and the training side's", len(registered))
	}
	for _, manifest := range registered {
		if strings.Contains(manifest, "Order ") || strings.Contains(manifest, "dollars") {
			t.Fatalf("a registered manifest holds prompt text: %s", manifest)
		}
	}
	for _, want := range []string{"Task set support-tasks: 32 items, " + set.Digest, "Held out from     2026-11-27T00:09:00Z", "Before it         8 may train", "Registered 1 manifest(s); no prompt or answer was sent.", "Already registered: sha256:", "Its first registration stands, and so does its expiry (2027-02-26).", "--eval-set " + set.Digest, "infercrane evaluation set upload " + setPath} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}

	// A second build never overwrites the first.
	if _, err = captureStdout(t, func() error {
		return evaluationSetCommand(context.Background(), []string{"build", "--traffic", trafficPath, "--grades", gradesPath, "--name", "support-tasks", "--out", directory})
	}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("an existing set must not be overwritten: %v", err)
	}
}

func TestEvaluationSetBuildRefusesBadInputWithoutWriting(t *testing.T) {
	isolatedClientConfig(t)
	directory := t.TempDir()
	trafficPath, gradesPath := writeTraffic(t, directory)
	for name, args := range map[string][]string{
		"no grades":         {"--traffic", trafficPath, "--name", "s"},
		"bad location":      {"--traffic", trafficPath, "--grades", gradesPath, "--name", "s", "--location", "/srv/sets"},
		"expiry too long":   {"--traffic", trafficPath, "--grades", gradesPath, "--name", "s", "--expires-days", "400"},
		"missing traffic":   {"--traffic", filepath.Join(directory, "none.jsonl"), "--grades", gradesPath, "--name", "s"},
		"not one of labels": {"--traffic", trafficPath, "--grades", gradesPath, "--name", "s", "--choices", "yes,no"},
	} {
		if _, err := captureStdout(t, func() error {
			return evaluationSetCommand(context.Background(), append([]string{"build", "--out", directory}, args...))
		}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	entries, _ := os.ReadDir(directory)
	if len(entries) != 2 {
		t.Fatalf("a refused build wrote files: %v", entries)
	}
}

func TestDataCommandListsInspectsRegistersAndDeletes(t *testing.T) {
	directory := t.TempDir()
	digest := "sha256:" + strings.Repeat("1", 64)
	manifest := `{"schema":"infercrane.dev/dataset/v1","name":"support-tasks","version":"1","kind":"task_set","source":"customer_file","uses":["evaluation"],"location":{"kind":"agent-local","uri":"local:support-tasks"},"content_digest":"` + digest + `","records":32,"bytes":9000,"license":{"spdx":"LicenseRef-Customer-Owned"},"authorship":{"written_by":"people"},"created_at":"2026-11-28T09:00:00Z","expires_at":"2027-02-26T09:00:00Z"}`
	view := `{"content_digest":"` + digest + `","name":"support-tasks","kind":"task_set","records":32,"manifest":` + manifest + `,"registered_at":"2026-11-28T10:00:00Z","expires_at":"2027-02-26T09:00:00Z","expired":false,"stored_by_infercrane":false}`
	var calls []string
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/datasets":
			_, _ = io.WriteString(w, `{"data":[`+view+`]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"dataset":`+view+`}`)
		case r.Method == http.MethodPost:
			// The first registration is created; the same set again returns it.
			posts++
			if posts > 1 {
				_, _ = io.WriteString(w, `{"dataset":`+view+`,"created":false}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"dataset":`+view+`,"created":true}`)
		case r.Method == http.MethodDelete && r.URL.Query().Get("with_upload") == "true":
			_, _ = io.WriteString(w, `{"removed":{"registration":true,"uploaded_copy":true},"still_referenced_by":{"runs_awaiting_approval":1,"runs_in_progress":0,"stay_optimized_policies":2}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "test-secret"}
	listed, err := captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"list"}) })
	if err != nil || !strings.Contains(listed, "support-tasks") || !strings.Contains(listed, "local:support-tasks") || !strings.Contains(listed, "2027-02-26") {
		t.Fatalf("list = %q err=%v", listed, err)
	}
	inspected, err := captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"inspect", digest}) })
	if err != nil || !strings.Contains(inspected, "Text in InferCrane  no") {
		t.Fatalf("inspect = %q err=%v", inspected, err)
	}
	path := filepath.Join(directory, "manifest.json")
	if err = os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	registered, err := captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"register", path}) })
	if err != nil || !strings.Contains(registered, "Registered support-tasks") || !strings.Contains(registered, "No text was sent") {
		t.Fatalf("register = %q err=%v", registered, err)
	}
	again, err := captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"register", path}) })
	if err != nil || !strings.HasPrefix(again, "Already registered support-tasks") || !strings.Contains(again, "Its first registration stands, and so does its expiry (2027-02-26).") || !strings.Contains(again, "No text was sent") {
		t.Fatalf("register again = %q err=%v", again, err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(manifest, `"uses":["evaluation"]`, `"uses":["training"]`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	before := len(calls)
	if _, err = captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"register", path}) }); err == nil || len(calls) != before {
		t.Fatalf("an invalid manifest must be refused before any request: %v", err)
	}
	deleted, err := captureStdout(t, func() error { return dataCommand(context.Background(), cfg, []string{"delete", digest}) })
	if err != nil || !strings.Contains(deleted, "delete them where you keep them") {
		t.Fatalf("delete = %q err=%v", deleted, err)
	}
	// With the upload, the copy goes too and the command says what still
	// names the set.
	withUpload, err := captureStdout(t, func() error {
		return dataCommand(context.Background(), cfg, []string{"delete", "--with-upload", digest})
	})
	if err != nil || !strings.Contains(withUpload, "and its copy uploaded to InferCrane deleted") || !strings.Contains(withUpload, "1 runs awaiting approval, 0 runs in progress, 2 Stay optimized policies") {
		t.Fatalf("delete --with-upload = %q err=%v", withUpload, err)
	}
	if err = dataCommand(context.Background(), cfg, []string{"list", "--with-upload"}); err == nil || !strings.Contains(err.Error(), "data delete only") {
		t.Fatalf("--with-upload outside delete: %v", err)
	}
	if err = dataCommand(context.Background(), cfg, []string{"list", "extra"}); err == nil {
		t.Fatal("a stray argument must be refused")
	}
}
