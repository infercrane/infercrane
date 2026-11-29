package optimizationreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
)

// Store is the tenant-scoped, read-only evidence boundary of a report. Every
// method filters by tenant, so a report never reads another tenant's records.
// Evidence is read by the IDs the candidate runs recorded, never by deployment
// name: a campaign deletes its candidate deployments at cleanup, and a deleted
// deployment's name can be deployed again by something else.
type Store interface {
	OptimizationCampaign(context.Context, string, string) (domain.OptimizationCampaign, error)
	BenchmarksByIDs(context.Context, string, []string) (map[string]domain.BenchmarkResult, error)
	QualityEvidenceByIDs(context.Context, string, []string) (map[string]domain.QualityEvidence, error)
	ReleaseGuardEvaluationsByIDs(context.Context, string, []string) (map[string]domain.ReleaseGuardEvaluation, error)
	LabEvaluationsByIDs(context.Context, string, []string) (map[string]domain.LabEvaluation, error)
	ReplayTraceByDigest(context.Context, string, string) (domain.ReplayTrace, error)
}

// Options are what the report needs to know about the control plane that
// serves it.
type Options struct {
	// ManagedCompute: the control plane sells managed compute (InferCrane
	// Cloud); see Evidence.ManagedCompute.
	ManagedCompute bool
}

// Load reads one campaign and the evidence its candidates reference, then
// assembles the report. domain.ErrNotFound means the campaign does not exist
// for this tenant. A missing evidence record is not an error: the field that
// needs it stays unknown.
func Load(ctx context.Context, store Store, tenant, campaignID string, options Options) (Report, error) {
	campaign, err := store.OptimizationCampaign(ctx, tenant, campaignID)
	if err != nil {
		return Report{}, err
	}
	var benchmarkIDs, qualityIDs, guardIDs, rankingIDs []string
	for _, run := range campaign.Candidates {
		benchmarkIDs = append(benchmarkIDs, run.BenchmarkID)
		qualityIDs = append(qualityIDs, run.QualityEvidenceID)
		guardIDs = append(guardIDs, run.ReleaseGuardEvaluationID)
		rankingIDs = append(rankingIDs, run.LabEvaluationID)
	}
	var rows Records
	if rows.Benchmarks, err = store.BenchmarksByIDs(ctx, tenant, benchmarkIDs); err != nil {
		return Report{}, fmt.Errorf("read campaign benchmarks: %w", err)
	}
	if rows.Quality, err = store.QualityEvidenceByIDs(ctx, tenant, qualityIDs); err != nil {
		return Report{}, fmt.Errorf("read campaign quality evidence: %w", err)
	}
	if rows.ReleaseGuard, err = store.ReleaseGuardEvaluationsByIDs(ctx, tenant, guardIDs); err != nil {
		return Report{}, fmt.Errorf("read campaign Release Guard evidence: %w", err)
	}
	if rows.Rankings, err = store.LabEvaluationsByIDs(ctx, tenant, rankingIDs); err != nil {
		return Report{}, fmt.Errorf("read campaign rankings: %w", err)
	}
	return LoadCampaign(ctx, store, tenant, campaign, rows, options)
}

// Records are evidence rows already read by ID for one tenant: the rows a
// campaign's candidates name, and possibly other campaigns' of the same
// tenant. The report looks each row up by the ID a candidate recorded and
// never lists them, so rows it does not name change nothing.
type Records struct {
	Benchmarks   map[string]domain.BenchmarkResult
	Quality      map[string]domain.QualityEvidence
	ReleaseGuard map[string]domain.ReleaseGuardEvaluation
	Rankings     map[string]domain.LabEvaluation
}

// LoadCampaign assembles the report of a campaign that was already read,
// from evidence rows that were already read by ID. A reader of many
// campaigns reads their rows in one batch per kind and calls this for each,
// so every campaign's report is the one Load returns. It still reads what
// only one campaign has: its replayed traffic and, for a migration, its
// baseline and verdicts.
func LoadCampaign(ctx context.Context, store Store, tenant string, campaign domain.OptimizationCampaign, rows Records, options Options) (Report, error) {
	evidence := Evidence{Campaign: campaign, ManagedCompute: options.ManagedCompute, Benchmarks: rows.Benchmarks, Quality: rows.Quality, ReleaseGuard: rows.ReleaseGuard, Rankings: rows.Rankings}
	if digest, bound := replayDigest(campaign); bound {
		if digest == "" {
			evidence.ReplayReason = "the campaign names no valid replayed-traffic digest"
		} else {
			trace, lookupErr := store.ReplayTraceByDigest(ctx, tenant, digest)
			switch {
			case errors.Is(lookupErr, domain.ErrNotFound):
				evidence.ReplayReason = "the replayed traffic record was not found"
			case lookupErr != nil:
				return Report{}, fmt.Errorf("read campaign replayed traffic: %w", lookupErr)
			default:
				evidence.Replay = &trace
			}
		}
	}
	if migration := campaignMigration(campaign); migration != nil {
		current, currentErr := loadCurrentAPI(ctx, store, tenant, campaign, *migration)
		if currentErr != nil {
			return Report{}, currentErr
		}
		evidence.CurrentAPI = &current
	}
	return Assemble(evidence), nil
}

// CurrentAPIStore reads the baseline of a migration campaign: a closed API,
// or an open model the endpoint already serves. A store without it reports
// the current API as unknown.
type CurrentAPIStore interface {
	MigrationBaseline(context.Context, string, string, string) (domain.MigrationBaseline, error)
	BindingRateCard(context.Context, string, string) (*apibaseline.RateCard, error)
	MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error)
}

func campaignMigration(campaign domain.OptimizationCampaign) *optimizer.MigrationBaseline {
	var proposal optimizer.Proposal
	if json.Unmarshal([]byte(campaign.ProposalJSON), &proposal) != nil {
		return nil
	}
	return proposal.Input.Migration
}

// migrationVerdictReader reads a campaign's signed migration verdicts.
type migrationVerdictReader interface {
	MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error)
}

// LoadMigrationVerdicts reads a campaign's signed migration verdicts for a
// reader of migration setups. A store without them, or a failed read, leaves
// them unread, which every reader shows as not known instead of failing.
func LoadMigrationVerdicts(ctx context.Context, store Store, tenant string, campaign domain.OptimizationCampaign) optimizationcampaign.MigrationVerdicts {
	reader, ok := store.(migrationVerdictReader)
	if !ok {
		return optimizationcampaign.MigrationVerdicts{}
	}
	rows, err := reader.MigrationVerdictsForCampaign(ctx, tenant, campaign.ID)
	if err != nil {
		slog.Default().Warn("migration verdicts could not be read for a report", "tenant", tenant, "campaign", campaign.ID, "error", err)
		return optimizationcampaign.MigrationVerdicts{}
	}
	return optimizationcampaign.MigrationVerdicts{Rows: rows, Read: true}
}

func loadCurrentAPI(ctx context.Context, store Store, tenant string, campaign domain.OptimizationCampaign, migration optimizer.MigrationBaseline) (CurrentAPIEvidence, error) {
	current := CurrentAPIEvidence{Endpoint: migration.Endpoint, Binding: migration.Binding, Now: time.Now().UTC()}
	// The verdicts come first and on their own: a baseline that no longer
	// resolves still has the verdicts its setups were judged by.
	verdicts := LoadMigrationVerdicts(ctx, store, tenant, campaign)
	current.Verdicts, current.VerdictsUnread = verdicts.Rows, !verdicts.Read
	reader, ok := store.(CurrentAPIStore)
	if !ok {
		current.Reason = "the current API's evidence is not readable here"
		return current, nil
	}
	baseline, err := reader.MigrationBaseline(ctx, tenant, migration.Endpoint, migration.Binding)
	if errors.Is(err, domain.ErrNotFound) {
		current.Reason = "the current API's binding no longer exists"
		return current, nil
	}
	if err != nil {
		return current, fmt.Errorf("read the current API: %w", err)
	}
	// An open model the endpoint serves has no rate card, so its cost stays
	// unknown in the report, which says so.
	current.BindingID, current.Model, current.BindingKind = baseline.Binding.ID, baseline.Target.UpstreamModel, baseline.Binding.Kind
	if baseline.Binding.Kind == BaselineKindDeployment {
		current.Model = baseline.Spec.Model
	}
	if current.RateCard, err = reader.BindingRateCard(ctx, tenant, baseline.Binding.ID); err != nil {
		return current, fmt.Errorf("read the current API's rate card: %w", err)
	}
	return current, nil
}

// replayDigest returns the Replay shape digest a customer-observed campaign
// is bound to. bound is false when the campaign replayed no customer traffic.
func replayDigest(campaign domain.OptimizationCampaign) (string, bool) {
	var proposal optimizer.Proposal
	if json.Unmarshal([]byte(campaign.ProposalJSON), &proposal) != nil || proposal.Input.WorkloadSource != optimizer.WorkloadSourceCustomerObserved {
		return "", false
	}
	digest := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(proposal.Input.WorkloadFingerprint), "sha256:"))
	if len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return "", true
	}
	return digest, true
}
