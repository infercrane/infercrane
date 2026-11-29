package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
)

// A create retried with the same request finds the run its key made; the
// same key with a setup edited under the same ID is a conflict, as the
// create itself decides; a key that made nothing finds nothing.
func TestARetriedCreateIsTheSameRequestOrAConflict(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	proposal := `{"schema_version":"infercrane.optimizer.proposal/v1","candidates":[{"id":"` + strings.Repeat("2", 64) + `","deployment":{"scaling":{"max_replicas":2}}}]}`
	request := domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "retry-" + suffix, InputDigest: strings.Repeat("5", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "interactive", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: proposal}
	setups := []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("2", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"qwen"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}}
	if _, found, err := s.RetriedOptimizationCampaign(ctx, request, len(setups)); err != nil || found {
		t.Fatalf("a key that made nothing: found=%v err=%v", found, err)
	}
	made, created, err := s.CreateOptimizationCampaign(ctx, request, setups)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	if again, found, err := s.RetriedOptimizationCampaign(ctx, request, len(setups)); err != nil || !found || again.ID != made.ID {
		t.Fatalf("the same request: %+v found=%v err=%v", again, found, err)
	}
	edited := request
	edited.ProposalJSON = strings.Replace(proposal, `"max_replicas":2`, `"max_replicas":3`, 1)
	if _, found, err := s.RetriedOptimizationCampaign(ctx, edited, len(setups)); found || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("a setup edited under the same key and ID: found=%v err=%v", found, err)
	}
	if _, _, err := s.CreateOptimizationCampaign(ctx, edited, setups); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("the create disagrees with the retry rule: %v", err)
	}
}
