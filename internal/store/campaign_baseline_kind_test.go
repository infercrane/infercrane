package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
)

// A migration campaign keeps the baseline kind recorded when it was created.
// Any other campaign, and one created before the kind was recorded, reads
// none; the column takes no other value.
func TestCampaignKeepsItsMigrationBaselineKind(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	create := func(key, kind string) (domain.OptimizationCampaign, error) {
		campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "baseline-kind-" + key + "-" + suffix, InputDigest: strings.Repeat("7", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "interactive", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`, MigrationBaselineKind: kind},
			[]domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("6", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"qwen"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}})
		return campaign, err
	}
	for key, kind := range map[string]string{"deployment": domain.MigrationBaselineDeployment, "closed-api": domain.MigrationBaselineClosedAPI, "none": ""} {
		created, err := create(key, kind)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		read, err := s.OptimizationCampaign(ctx, "global", created.ID)
		if err != nil || read.MigrationBaselineKind != kind {
			t.Fatalf("%s: read %q, want %q (%v)", key, read.MigrationBaselineKind, kind, err)
		}
	}
	if _, err := create("binding-kind", "external"); err == nil {
		t.Fatal("a baseline kind other than closed_api or deployment was stored")
	}
}
