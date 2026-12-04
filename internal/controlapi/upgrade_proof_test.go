package controlapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/spec"
)

// upgradeProofStore is a campaign store with one agent's endpoint and the
// uploaded eval sets.
type upgradeProofStore struct {
	*fakeOptimizationCampaignStore
	agent domain.Agent
	sets  map[string]string
}

func (s *upgradeProofStore) AgentForEndpoint(_ context.Context, _, endpoint string) (domain.Agent, error) {
	if s.agent.ID == "" {
		return domain.Agent{}, domain.ErrNotFound
	}
	return s.agent, nil
}

func (s *upgradeProofStore) RecordQualityEvalSet(context.Context, string, string, []byte) (domain.QualityEvalSet, bool, error) {
	return domain.QualityEvalSet{}, false, nil
}

func (s *upgradeProofStore) QualityEvalSet(_ context.Context, _, digest string) (domain.QualityEvalSet, error) {
	body, ok := s.sets[digest]
	if !ok {
		return domain.QualityEvalSet{}, domain.ErrNotFound
	}
	return domain.QualityEvalSet{Digest: digest, Body: body}, nil
}

func (s *upgradeProofStore) DeleteQualityEvalSet(context.Context, string, string) error { return nil }

func upgradeSpec(t *testing.T, cloud, gpu string) spec.Deployment {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spec.yaml")
	body := "apiVersion: infercrane.dev/v1\nkind: Deployment\nname: support-bot\nmodel:\n  id: Qwen/Qwen3-8B\n  revision: b968826d9c46dd6066d109eabc6255188de91218\nruntime:\n  engine: vllm\n  version: 0.22.1\n  args: [--enable-prefix-caching]\nresources:\n  gpu: " + gpu + "\nprovider:\n  cloud: " + cloud + "\n"
	if cloud == "aws" {
		body += "  region: eu-central-1\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := spec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

func upgradeAPI(t *testing.T, store *upgradeProofStore) func(body map[string]any, key string) *httptest.ResponseRecorder {
	t.Helper()
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	handler := (API{Store: store, APIKey: "secret", OptimizationCosts: fakeOptimizationCosts{}, Integrations: registry.Snapshot()}).Handler()
	return func(body map[string]any, key string) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(encoded)))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Idempotency-Key", key)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
}

// An engine upgrade on an agent's endpoint is created as a run the agent
// measures, with the live setup its operator declared, and only for that
// endpoint.
func TestEngineUpgradeOnAnAgentEndpointIsCreatedWithItsDeclaredSetup(t *testing.T) {
	current := upgradeSpec(t, "kubernetes", "NVIDIA-L4")
	proposed, err := optimizer.Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := optimizer.UpgradeSetups(optimizer.UpgradeComparison{Current: current, Proposed: proposed, Endpoint: "support-bot", Objective: "throughput"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, intent, target string
		status               int
		want                 string
	}{
		{"another endpoint", "evolve_endpoint", "other-bot", http.StatusUnprocessableEntity, "names that endpoint in target_endpoint"},
		{"no endpoint", "new_endpoint", "", http.StatusUnprocessableEntity, "names that endpoint in target_endpoint"},
		{"its own endpoint", "evolve_endpoint", "support-bot", http.StatusCreated, ""},
	} {
		store := &upgradeProofStore{fakeOptimizationCampaignStore: &fakeOptimizationCampaignStore{fakeStore: &fakeStore{}}, agent: domain.Agent{ID: "agent-1", State: "active"}}
		body := map[string]any{"proposal": proposal, "intent": test.intent}
		if test.target != "" {
			body["target_endpoint"] = test.target
		}
		response := upgradeAPI(t, store)(body, "upgrade-"+test.target)
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.want) {
			t.Fatalf("%s: status=%d body=%s", test.name, response.Code, response.Body.String())
		}
		if test.status != http.StatusCreated {
			continue
		}
		if store.campaign.AgentID != "agent-1" || store.campaign.TargetEndpoint != "support-bot" || store.campaign.Source != optimizer.UpgradeAlgorithmVersion {
			t.Fatalf("campaign %+v", store.campaign)
		}
		var stored optimizer.Proposal
		if err = json.Unmarshal([]byte(store.campaign.ProposalJSON), &stored); err != nil || stored.Upgrade == nil || stored.Input.StartingSetup == nil || stored.Input.StartingSetup.Version != "0.22.1" {
			t.Fatalf("stored proposal %+v %v", stored, err)
		}
	}
}

// taskSet is a task set of n items.
func taskSet(n int) string {
	items := make([]string, n)
	for index := range items {
		items[index] = fmt.Sprintf(`{"id":"q%d","prompt":"What is %d+2? End with Answer: N","expected":["%d"]}`, index, index, index+2)
	}
	return `{"schema":"infercrane.dev/quality-eval-set/v1","name":"support-tasks","version":"1","grading":"answer_line","prompts":[` + strings.Join(items, ",") + `]}`
}

// A model change run by the control plane needs an uploaded task set large
// enough to resolve its 1-point rule; one an agent measures is judged on the
// kind of set its answers name.
func TestModelChangeNeedsAnUploadedTaskSet(t *testing.T) {
	task := taskSet(optimizer.ModelChangeMinItems)
	agreement := string(qualitycheck.DefaultSuiteBytes())
	current := upgradeSpec(t, "aws", "L40S")
	proposed, err := optimizer.Upgraded(current, "", "", "Qwen/Qwen3.5-9B@0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		set    string
		upload bool
		status int
		code   string
	}{
		{"not uploaded", task, false, http.StatusUnprocessableEntity, "quality_eval_set_not_found"},
		{"agreement prompts", agreement, true, http.StatusUnprocessableEntity, "quality_eval_set_not_task_set"},
		{"too few items", taskSet(1), true, http.StatusUnprocessableEntity, "quality_eval_set_too_small"},
		{"task set", task, true, http.StatusCreated, ""},
	} {
		digest := qualitycheck.Digest([]byte(test.set))
		proposal, err := optimizer.UpgradeSetups(optimizer.UpgradeComparison{Current: current, Proposed: proposed, Objective: "throughput", QualityEvalSet: digest})
		if err != nil {
			t.Fatal(err)
		}
		store := &upgradeProofStore{fakeOptimizationCampaignStore: &fakeOptimizationCampaignStore{fakeStore: &fakeStore{}}, sets: map[string]string{}}
		if test.upload {
			store.sets[digest] = test.set
		}
		response := upgradeAPI(t, store)(map[string]any{"proposal": proposal}, "model-change")
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) {
			t.Fatalf("%s: status=%d body=%s", test.name, response.Code, response.Body.String())
		}
	}
}

// A declaration a proposal carries is checked like one the proposal API
// records: never a secret, only reviewed engine arguments.
func TestProposalDeclaredSetupIsCheckedLikeADeclaration(t *testing.T) {
	proposal := func(setup optimizer.StartingSetup) optimizer.Proposal {
		return optimizer.Proposal{Input: optimizer.Request{StartingSetup: &setup}}
	}
	if refused := proposalDeclaredSetup(proposal(optimizer.StartingSetup{Endpoint: "support-bot", Engine: "vllm", Version: "0.22.1", Env: map[string]string{"HF_TOKEN": "hf_x"}}), "support-bot"); !strings.Contains(refused, "must not carry a secret") {
		t.Fatalf("secret: %q", refused)
	}
	if refused := proposalDeclaredSetup(proposal(optimizer.StartingSetup{Endpoint: "support-bot", Engine: "vllm", Version: "0.22.1", Args: []string{"--trust-remote-code"}}), "support-bot"); !strings.Contains(refused, "--trust-remote-code") {
		t.Fatalf("refused argument: %q", refused)
	}
	if refused := proposalDeclaredSetup(proposal(optimizer.StartingSetup{Endpoint: "support-bot", Engine: "vllm", Version: "0.22.1"}), "support-bot"); refused != "" {
		t.Fatalf("a plain declaration: %q", refused)
	}
	if refused := proposalDeclaredSetup(optimizer.Proposal{}, ""); refused != "" {
		t.Fatalf("no declaration: %q", refused)
	}
}

// registeredUpgradeStore is the agent's endpoint store that also reads Data
// registrations and answers retries by the store's rule.
type registeredUpgradeStore struct {
	*upgradeProofStore
	registered map[string]domain.Dataset
}

func (s *registeredUpgradeStore) Dataset(_ context.Context, _, digest string) (domain.Dataset, error) {
	item, ok := s.registered[digest]
	if !ok {
		return domain.Dataset{}, domain.ErrNotFound
	}
	return item, nil
}

func (s *registeredUpgradeStore) RetriedOptimizationCampaign(_ context.Context, requested domain.OptimizationCampaign, setups int) (domain.OptimizationCampaign, bool, error) {
	if s.campaign.ID == "" || s.campaign.IdempotencyKey != requested.IdempotencyKey {
		return domain.OptimizationCampaign{}, false, nil
	}
	if !optimizationcampaign.SameRequest(s.campaign, requested, setups) {
		return s.campaign, false, domain.ErrConflict
	}
	return s.campaign, true, nil
}

// A run on an agent's endpoint is a retry once its agent is read: made while
// its eval set was kept, its retried create returns it after the set
// expired, before the set is checked again.
func TestARetriedAgentRunReturnsItAfterItsSetExpired(t *testing.T) {
	digest := "sha256:" + strings.Repeat("e", 64)
	current := upgradeSpec(t, "kubernetes", "NVIDIA-L4")
	proposed, err := optimizer.Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := optimizer.UpgradeSetups(optimizer.UpgradeComparison{Current: current, Proposed: proposed, Endpoint: "support-bot", Objective: "throughput", QualityEvalSet: digest})
	if err != nil {
		t.Fatal(err)
	}
	kept := time.Now().UTC().Add(time.Hour)
	store := &registeredUpgradeStore{upgradeProofStore: &upgradeProofStore{fakeOptimizationCampaignStore: &fakeOptimizationCampaignStore{fakeStore: &fakeStore{}}, agent: domain.Agent{ID: "agent-1", State: "active"}},
		registered: map[string]domain.Dataset{digest: {ContentDigest: digest, Name: "support-tasks", Kind: "task_set", ExpiresAt: &kept, Manifest: json.RawMessage(`{"uses":["evaluation"]}`)}}}
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	handler := (API{Store: store, APIKey: "secret", OptimizationCosts: fakeOptimizationCosts{}, Integrations: registry.Snapshot()}).Handler()
	create := func(body map[string]any) *httptest.ResponseRecorder {
		encoded, _ := json.Marshal(body)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(encoded)))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Idempotency-Key", "agent-run")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	body := map[string]any{"proposal": proposal, "intent": "evolve_endpoint", "target_endpoint": "support-bot"}
	if response := create(body); response.Code != http.StatusCreated {
		t.Fatalf("the run while its set was kept: %d %s", response.Code, response.Body.String())
	}
	expired := time.Now().UTC().Add(-time.Hour)
	item := store.registered[digest]
	item.ExpiresAt = &expired
	store.registered[digest] = item
	if response := create(body); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"created":false`) || !strings.Contains(response.Body.String(), `"id":"campaign-1"`) {
		t.Fatalf("its retry after the set expired: %d %s", response.Code, response.Body.String())
	}
}
