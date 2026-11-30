package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/config"
)

func TestDeleteSaysWhichUnfinishedDeployItCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v1/deployments/qwen" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"operation":{"id":"delete-1","kind":"deployment.delete","status":"pending"},"created":true,"cancelled_operation":{"id":"deploy-1","kind":"deployment.converge","status":"cancelled"}}`))
	}))
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	output, err := captureStdout(t, func() error {
		return deleteAPICommand(context.Background(), cfg, []string{"qwen", "--yes", "--idempotency-key", "delete-1"})
	})
	if err != nil || !strings.Contains(output, "Cancelled the unfinished deploy operation deploy-1 first") || !strings.Contains(output, "delete-1") {
		t.Fatalf("output=%q err=%v", output, err)
	}
	output, err = captureStdout(t, func() error {
		return deleteAPICommand(context.Background(), cfg, []string{"qwen", "--yes", "--idempotency-key", "delete-1", "--output", "json"})
	})
	var document struct {
		CancelledOperation struct{ ID string } `json:"cancelled_operation"`
	}
	if err != nil || json.Unmarshal([]byte(output), &document) != nil || document.CancelledOperation.ID != "deploy-1" {
		t.Fatalf("output=%q err=%v", output, err)
	}
}

func TestDeleteForgetUnreachableSaysWhatWasLeftAtTheProvider(t *testing.T) {
	var deleteQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/deployments/qwen":
			deleteQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"operation":{"id":"delete-1","kind":"deployment.delete","status":"pending"},"created":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/operations/delete-1":
			_, _ = w.Write([]byte(`{"id":"delete-1","kind":"deployment.delete","status":"succeeded","progress":100,"result":{"deleted":true,"records_only":[{"ordinal":0,"provider":"retired-adapter","provider_resource_id":"cluster-r0","external_key":"qwen-r0"}]}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	output, err := captureStdout(t, func() error {
		return deleteAPICommand(context.Background(), cfg, []string{"qwen", "--yes", "--wait", "--forget-unreachable", "--idempotency-key", "delete-1"})
	})
	if err != nil || deleteQuery != "forget_unreachable=true" {
		t.Fatalf("query=%q output=%q err=%v", deleteQuery, output, err)
	}
	for _, want := range []string{"Removed from InferCrane's records only. Nothing at the provider was touched", "replica 0 on retired-adapter: cluster-r0", "delete anything still running there yourself"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output %q does not say %q", output, want)
		}
	}

	output, err = captureStdout(t, func() error {
		return deleteAPICommand(context.Background(), cfg, []string{"qwen", "--plan", "--forget-unreachable"})
	})
	if err != nil || !strings.Contains(output, "nothing at that provider is touched") || !strings.Contains(output, "a live deployment is refused with nothing changed") {
		t.Fatalf("plan output=%q err=%v", output, err)
	}
}

func TestDeleteForgetUnreachableOnALiveDeploymentReportsTheRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.RawQuery != "forget_unreachable=true" {
			t.Fatalf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"category":"conflict","code":"forget_requires_stalled_delete","message":"Nothing was changed. qwen is a live deployment, and forget_unreachable applies only to a deployment whose delete already failed.","retryable":false}}`))
	}))
	defer server.Close()
	_, err := captureStdout(t, func() error {
		return deleteAPICommand(context.Background(), config.Config{ControlURL: server.URL, APIKey: "secret"}, []string{"qwen", "--yes", "--forget-unreachable", "--idempotency-key", "delete-1"})
	})
	if err == nil || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Fatalf("err=%v", err)
	}
}
