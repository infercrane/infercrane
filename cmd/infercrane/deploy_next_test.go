package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/intentplan"
)

// testWorkspace is what a control plane says about the caller: who is signed
// in, the compute connections of the workspace, and the clouds its operator
// opened to it.
type testWorkspace struct {
	principal   string
	connections []map[string]string
	owned       []string
	// broken makes the compute lookups fail, as on an older control plane.
	broken bool
	asked  *[]string
}

// operatorWorkspace is the control plane's own operator, who deploys on the
// account the control plane is configured with.
var operatorWorkspace = testWorkspace{principal: "bootstrap"}

// answer serves the lookups `start` makes to word its next step, and reports
// whether the request was one of them.
func (workspace testWorkspace) answer(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/whoami":
		_ = json.NewEncoder(w).Encode(map[string]any{"principal": map[string]string{"id": workspace.principal}})
	case "/api/v1/compute/connections", "/api/v1/compute/providers":
		if workspace.broken {
			http.Error(w, `{"error":{"code":"internal","message":"unavailable"}}`, http.StatusInternalServerError)
			break
		}
		if r.URL.Path == "/api/v1/compute/connections" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": append([]map[string]string{}, workspace.connections...)})
			break
		}
		providers := []map[string]any{}
		for _, cloud := range []string{"runpod", "aws"} {
			owned := false
			for _, id := range workspace.owned {
				owned = owned || id == cloud
			}
			providers = append(providers, map[string]any{"id": cloud, "workspace_owned": owned})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": providers})
	default:
		return false
	}
	if workspace.asked != nil {
		*workspace.asked = append(*workspace.asked, r.URL.Path)
	}
	return true
}

// `start` ends with a deploy command that works for the workspace that ran
// it: the plain one for the operator, one that names the workspace's RunPod
// connection, or the step that comes first when no account is connected.
func TestStartEndsWithADeployCommandThatWorksForTheWorkspace(t *testing.T) {
	run := func(t *testing.T, workspace testWorkspace, cfg config.Config, args ...string) string {
		t.Helper()
		var received intentplan.Request
		server := startServerFor(t, &received, workspace)
		defer server.Close()
		cfg.ControlURL, cfg.APIKey = server.URL, "secret"
		output, err := captureStdout(t, func() error {
			return startCommand(context.Background(), cfg, append([]string{"qwen3-8b", "--gpu", "L4", "--cloud", "runpod"}, args...))
		})
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	member := func(connections ...map[string]string) testWorkspace {
		return testWorkspace{principal: "member-1", connections: connections}
	}
	connection := func(name, provider, status string) map[string]string {
		return map[string]string{"id": "conn-" + name, "name": name, "provider": provider, "status": status}
	}
	path := filepath.Join(t.TempDir(), "start.yaml")

	// The operator deploys on the control plane's own account, with one lookup.
	var asked []string
	operator := operatorWorkspace
	operator.asked = &asked
	if output := run(t, operator, config.Config{}); !strings.HasSuffix(output, "\nNext: add --spec start.yaml, then infercrane deploy start.yaml --wait\n") || strings.Join(asked, " ") != "/api/v1/whoami" {
		t.Fatalf("operator, asked %v:\n%s", asked, output)
	}

	// A workspace with no RunPod account connected is sent to connect one,
	// with the page when the dashboard is known, before any deploy command.
	output := run(t, member(), config.Config{ConsoleURL: "https://console.example.com"})
	if !strings.HasSuffix(output, "\nNext: Connect your RunPod account first, in the dashboard under Settings → Connections (https://console.example.com/settings/providers). Deployments run on your own account.\n      Then add --spec start.yaml, then infercrane deploy start.yaml --compute-connection LABEL --wait\n") {
		t.Fatalf("no connection:\n%s", output)
	}
	// An unverified connection, or one for another provider, does not count.
	output = run(t, member(connection("pending", "runpod", "failed"), connection("other", "aws", "verified")), config.Config{}, "--spec", path)
	if !strings.HasSuffix(output, "\nDeploymentSpec: "+path+"\nNext: Connect your RunPod account first, in the dashboard under Settings → Connections. Deployments run on your own account.\n      Then: infercrane deploy "+path+" --compute-connection LABEL --wait\n") {
		t.Fatalf("unusable connections:\n%s", output)
	}

	// A verified connection is named in the command; a second one is listed.
	second := filepath.Join(t.TempDir(), "start.yaml")
	output = run(t, member(connection("team-b", "runpod", "verified"), connection("my-runpod", "runpod", "verified")), config.Config{}, "--spec", second)
	if !strings.HasSuffix(output, "\nNext: infercrane deploy "+second+" --compute-connection my-runpod --wait\n      Your other connections: team-b\n") {
		t.Fatalf("two connections:\n%s", output)
	}
	if output = run(t, member(connection("my-runpod", "runpod", "verified")), config.Config{}); !strings.HasSuffix(output, "\nNext: add --spec start.yaml, then infercrane deploy start.yaml --compute-connection my-runpod --wait\n") {
		t.Fatalf("one connection:\n%s", output)
	}

	// A workspace the operator opened the cloud to deploys without a connection.
	granted := member()
	granted.owned = []string{"runpod"}
	if output = run(t, granted, config.Config{}); !strings.HasSuffix(output, "\nNext: add --spec start.yaml, then infercrane deploy start.yaml --wait\n") {
		t.Fatalf("operator grant:\n%s", output)
	}

	// A control plane that cannot answer leaves the plain command; the hint
	// never fails `start`.
	unknown := member()
	unknown.broken = true
	if output = run(t, unknown, config.Config{}); !strings.HasSuffix(output, "\nNext: add --spec start.yaml, then infercrane deploy start.yaml --wait\n") {
		t.Fatalf("lookup failed:\n%s", output)
	}
}

// A cloud a workspace cannot connect itself gets the two ways forward, not a
// RunPod connection that would not match the spec.
func TestDeployNextStepForACloudTheWorkspaceCannotConnect(t *testing.T) {
	var received intentplan.Request
	server := startServerFor(t, &received, testWorkspace{principal: "member-1", connections: []map[string]string{{"id": "c1", "name": "my-runpod", "provider": "runpod", "status": "verified"}}})
	defer server.Close()
	next := deployNextStep(context.Background(), config.Config{ControlURL: server.URL, APIKey: "secret"}, "aws.yaml", "aws")
	if got := next.lines(""); got != "Next: This workspace has no compute of its own on aws. Ask this control plane's operator to open it to your workspace, or run start again with --cloud runpod.\n      Then: infercrane deploy aws.yaml --wait" {
		t.Fatalf("aws: %q", got)
	}
}
