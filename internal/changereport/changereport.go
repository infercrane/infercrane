// Package changereport assembles one summary, for a time window, of every
// change InferCrane tried on a workspace's models: kept, passed its Proof but
// not rolled out, refused, or not known, each with its recorded reason and
// the records that hold its evidence.
//
// It reads recorded state only: optimization runs and their setups' recorded
// decisions (through optimizationreport, so a setup's comparison, answer
// check and reason are the run report's own), deployment rollout events,
// Release Guard evaluations and its watch after a rollout. Nothing is
// measured, judged again, or priced here, and no number appears that a run
// report does not already hold. Missing or unreadable evidence reads not
// known; it never reads kept.
package changereport

import (
	"errors"
	"time"
)

// SchemaVersion identifies the report document.
const SchemaVersion = "infercrane.change-report/v1"

// Outcomes. Kept means rolled out and not undone since, by anything recorded
// up to the moment the report was read.
const (
	OutcomeKept = "kept"
	// OutcomeRollingOut: it passed its Proof and takes part of its
	// endpoint's traffic, or all of it while what it replaces still stands
	// by: a canary, or a migration that is not finished.
	OutcomeRollingOut = "rolling_out"
	// OutcomeProvenNotRolledOut: it passed its Proof and serves no traffic.
	OutcomeProvenNotRolledOut = "proven_not_rolled_out"
	OutcomeRefused            = "refused"
	OutcomeNotKnown           = "not_known"
)

// Kinds of change.
const (
	// KindSetup is a setup an optimization run measured against the current
	// one: an ordinary run, an upgrade Proof, or a migration.
	KindSetup = "setup"
	// KindRollout is a deployment revision rolled out or rejected outside any
	// run.
	KindRollout = "rollout"
)

// Standings: where a change stands when the report is read.
const (
	// StandingServing: it is the revision that serves, or it takes traffic on
	// its endpoint.
	StandingServing = "serving"
	// StandingWatching: it serves, and Release Guard's watch window is open.
	StandingWatching = "watching"
	// StandingReplaced: it served until a later rollout replaced it.
	StandingReplaced = "replaced"
	// StandingRolledOut: the run recorded the rollout after Release Guard's
	// watch window passed; what serves now is not read by this report.
	StandingRolledOut = "rolled_out"
	// StandingDeploymentDeleted: it served until its deployment was deleted.
	StandingDeploymentDeleted = "deployment_deleted"
	// StandingRolloutStarted: it passed, and a rollout was started that has
	// not finished; nothing shows it takes traffic yet.
	StandingRolloutStarted = "rollout_started"
	// StandingPrimary: it is its endpoint's primary, and the model it
	// replaces is still the fallback until the migration is finished.
	StandingPrimary = "primary"
	// StandingCanary: it passed, and its endpoint sends it part of the
	// traffic while the model it replaces takes the rest.
	StandingCanary = "canary"
	// StandingWaiting: it passed and waits for someone to roll it out.
	StandingWaiting = "waiting_for_rollout"
	// StandingApprovalEnded: it passed, and the run's approval ended before
	// anyone rolled it out.
	StandingApprovalEnded = "approval_ended"
	// StandingRunCancelled: it passed, and the run was cancelled before
	// anyone rolled it out.
	StandingRunCancelled = "run_cancelled"
	// StandingReleased: it passed, and its server was removed without a
	// rollout.
	StandingReleased = "released"
	// StandingRolledBack: it was rolled out and then rolled back.
	StandingRolledBack = "rolled_back"
	// StandingRollbackPending: Release Guard rejected it after the rollout,
	// and no rollback is recorded yet.
	StandingRollbackPending = "rollback_pending"
	// StandingNotServing: the run recorded a rollout, and the setup takes no
	// traffic on its endpoint now.
	StandingNotServing = "not_serving"
)

// Standing bases: the record a standing was read from.
const (
	// BasisRolloutRecords: the deployment revision, Release Guard's
	// evaluation and watch, and rollback events, as they stand at the read.
	BasisRolloutRecords = "rollout_records"
	// BasisEndpointPlan: the endpoint's active plan at the read.
	BasisEndpointPlan = "endpoint_plan"
	// BasisRolloutOperation: the operation that rolls the setup out.
	BasisRolloutOperation = "rollout_operation"
	// BasisRunRecord: the run's own record of the setup. It is not a read of
	// what serves now.
	BasisRunRecord = "run_record"
)

// Bounds of one report.
const (
	// DefaultWindow is the window a request without one gets.
	DefaultWindow = 24 * time.Hour
	// MaxWindow is the longest window a request may ask for.
	MaxWindow = 31 * 24 * time.Hour
	// MaxRuns and MaxEvents bound what one report reads: the runs it loads,
	// those behind a rollout decision included, and the rollout decisions. A
	// window that holds more is cut at one moment for every kind of change
	// (Window.CoveredSince), and the report says so.
	MaxRuns   = 200
	MaxEvents = 500
)

// ErrInvalidRequest marks a request the report cannot serve.
var ErrInvalidRequest = errors.New("invalid change report request")

// ErrEndpointNotFound means the request names an endpoint the workspace does
// not have. It is an error, never an empty report: a mistyped name must not
// read as a window in which nothing was tried.
var ErrEndpointNotFound = errors.New("the endpoint was not found")

// Report is the change report of one workspace for one window.
type Report struct {
	SchemaVersion string `json:"schema_version"`
	Window        Window `json:"window"`
	// StandingAsOf is when the report was read. Every outcome and standing
	// is what the records said then, not at the window's end: a change kept
	// inside the window and rolled back after it reads refused.
	StandingAsOf time.Time `json:"standing_as_of"`
	Summary      Summary   `json:"summary"`
	// Changes are the decided changes, newest decision first.
	Changes []Change `json:"changes"`
	// InProgress are setups still being measured or judged, and the setups
	// of a run that was approved and has not started. They are counted in
	// none of the outcomes.
	InProgress []Pending `json:"in_progress"`
	// Truncated is true when the window held more runs or rollout decisions
	// than one report reads. The report then covers only the newest part of
	// the window, from Window.CoveredSince, and every count is of that part.
	Truncated bool `json:"truncated"`
	// NotCovered names what InferCrane does that this report does not read.
	NotCovered []string `json:"not_covered"`
}

// Window is the time the report covers. Endpoint is set when the report was
// narrowed to one endpoint or deployment.
type Window struct {
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until"`
	Default  bool      `json:"default"`
	Endpoint string    `json:"endpoint,omitempty"`
	// CoveredSince is set on a truncated report: only changes decided at or
	// after this moment are in it, whatever their kind. It is never later
	// than Until.
	CoveredSince *time.Time `json:"covered_since,omitempty"`
}

// Summary counts the changes by outcome. Tried is their sum; InProgress is
// counted apart. Headline states the counts in words and nothing else.
type Summary struct {
	Tried int `json:"tried"`
	Kept  int `json:"kept"`
	// KeptWithoutAcceptance counts the kept changes that serve, or served,
	// although Release Guard's latest evaluation did not accept them. They
	// are part of Kept and are counted here so Kept alone never hides them.
	KeptWithoutAcceptance int    `json:"kept_without_acceptance"`
	RollingOut            int    `json:"rolling_out"`
	ProvenNotRolledOut    int    `json:"proven_not_rolled_out"`
	Refused               int    `json:"refused"`
	NotKnown              int    `json:"not_known"`
	InProgress            int    `json:"in_progress"`
	Headline              string `json:"headline"`
}

// Change is one change InferCrane tried and what became of it.
type Change struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Outcome     string `json:"outcome"`
	OutcomeText string `json:"outcome_text"`
	// Standing is empty for a change that was never rolled out and did not
	// pass its Proof.
	Standing     string `json:"standing,omitempty"`
	StandingText string `json:"standing_text,omitempty"`
	// StandingBasis says which record the standing was read from, so a
	// standing taken from a run's own record is never mistaken for a read of
	// what serves now. It is set whenever Standing is.
	StandingBasis string `json:"standing_basis,omitempty"`
	// DecidedAt is the recorded moment of the decision the outcome rests on:
	// the rollback of a rolled-back change, the rollout of a kept one, the
	// run's decision otherwise. It is null when no moment was recorded.
	DecidedAt *time.Time `json:"decided_at"`
	// ProofDecidedAt, RolledOutAt and UndoneAt are the recorded moments of
	// the run's decision, the rollout, and the rollback. A change is in the
	// window when any of them is.
	ProofDecidedAt *time.Time `json:"proof_decided_at,omitempty"`
	RolledOutAt    *time.Time `json:"rolled_out_at,omitempty"`
	UndoneAt       *time.Time `json:"undone_at,omitempty"`
	Model          string     `json:"model,omitempty"`
	// Endpoint is the endpoint the change is on. Deployment is the
	// deployment it was recorded on, when that has another name.
	Endpoint   string `json:"endpoint,omitempty"`
	Deployment string `json:"deployment,omitempty"`
	Label      string `json:"label"`
	// Canary is set while the change takes part of its endpoint's traffic:
	// the weights its endpoint's plan records.
	Canary *Canary `json:"canary,omitempty"`
	// endpoints are every endpoint bound to the change's deployment, for
	// narrowing a report to one endpoint.
	endpoints []string
	// Run is set for a setup; Rollout for a rollout, and for a setup that
	// was rolled out as a deployment revision.
	Run     *Run     `json:"run,omitempty"`
	Rollout *Rollout `json:"rollout,omitempty"`
	Reason  Reason   `json:"reason"`
	// Measured is the run report's own comparison of the setup with the
	// current one, with the caveats that go with it. It is null for a change
	// that was never measured.
	Measured *Measured  `json:"measured"`
	Answers  *Answers   `json:"answers"`
	Evidence []Evidence `json:"evidence"`
}

// Run names the optimization run that measured a setup, and why it ran.
type Run struct {
	ID          string `json:"id"`
	CandidateID string `json:"candidate_id"`
	// Purpose is optimize, upgrade, or migration.
	Purpose string `json:"purpose"`
	// Upgrade says what an upgrade Proof changed, in the proposal's words.
	Upgrade string `json:"upgrade,omitempty"`
	// Source is person, or stay_optimized for a run a Stay optimized check
	// proposed; Triggers then say what the check reacted to.
	Source   string    `json:"source"`
	Triggers []Trigger `json:"triggers,omitempty"`
}

// Canary is the share of an endpoint's traffic a change takes, as the
// endpoint's plan records it: Weight parts of Total.
type Canary struct {
	Weight int `json:"weight"`
	Total  int `json:"total"`
}

// Trigger is one thing a Stay optimized check reacted to.
type Trigger struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Rollout names the deployment revision a change was rolled out as.
type Rollout struct {
	Deployment     string `json:"deployment"`
	RevisionID     string `json:"revision_id"`
	RevisionNumber int    `json:"revision_number,omitempty"`
	// ReleaseGuard is the decision of the latest Release Guard evaluation of
	// the revision, and Watch the state of its watch after the rollout
	// (observing, accepted, rolled_back, failed). Each is empty when none is
	// recorded.
	ReleaseGuard string `json:"release_guard,omitempty"`
	Watch        string `json:"watch,omitempty"`
	// WithoutAcceptance is true for a revision that serves, or served,
	// although Release Guard's latest evaluation did not accept it: one
	// restored by a rollback, for example.
	WithoutAcceptance bool `json:"without_acceptance,omitempty"`
}

// Reason is why the change has its outcome: the recorded code, the same
// thing in plain words, and any further recorded reasons.
type Reason struct {
	Code   string   `json:"code"`
	Text   string   `json:"text"`
	Detail []string `json:"detail,omitempty"`
}

// Measured is the comparison a run report holds for one setup against the
// current setup. The numbers are the run report's; nothing is computed here.
// They never travel without what qualifies them: the hardware the setup ran
// on and whether that was a CPU or simulated stand-in, how the two were
// compared, and whether a gain repeated on fresh servers.
type Measured struct {
	// Metric is the measured metric the comparison is on. RankedOn names
	// what the run ranked its setups on when that is something else: a run
	// for cost efficiency ranks on throughput per hourly cost, and the
	// comparison here is raw throughput. ComparesRankingMetric is false
	// then, and the comparison alone does not say why the run chose or
	// refused the setup.
	Metric                string `json:"metric,omitempty"`
	RankedOn              string `json:"ranked_on,omitempty"`
	ComparesRankingMetric bool   `json:"compares_ranking_metric"`
	// ChangePercent and NoiseFloorPercent are null when the run report holds
	// no comparison; NotComparable then says why.
	ChangePercent     *float64 `json:"change_percent"`
	NoiseFloorPercent *float64 `json:"noise_floor_percent"`
	// Decision is improved, regressed, no_measurable_difference, or unknown.
	Decision string `json:"decision"`
	// Basis is interleaved_control when each setup ran on its own server in
	// the same window, and unknown otherwise.
	Basis         string `json:"basis"`
	NotComparable string `json:"not_comparable,omitempty"`
	// Confirmation is held, did_not_hold, not_measured, or not_applicable
	// (nothing to confirm: the first window showed no gain).
	Confirmation       string        `json:"confirmation"`
	ConfirmationWindow *Confirmation `json:"confirmation_window,omitempty"`
	// Hardware is the accelerator the setup declares; HardwareClass is gpu,
	// simulated_cpu, or unknown. StandIn is true when the setup, or any
	// setup of its run, ran on a CPU or a simulated accelerator: the
	// comparison then proves the pipeline, never GPU speed.
	Hardware      string `json:"hardware,omitempty"`
	HardwareClass string `json:"hardware_class"`
	StandIn       bool   `json:"stand_in"`
	// Caveats say all of the above in plain words.
	Caveats []string `json:"caveats"`
}

// Confirmation is the same comparison measured again on fresh servers.
type Confirmation struct {
	ChangePercent     float64 `json:"change_percent"`
	NoiseFloorPercent float64 `json:"noise_floor_percent"`
	Decision          string  `json:"decision"`
}

// Answers is the setup's recorded answer check.
type Answers struct {
	Verdict string `json:"verdict"`
	// VerdictText says the verdict in words.
	VerdictText string `json:"verdict_text"`
	Source      string `json:"source,omitempty"`
	Reason      string `json:"reason"`
}

// Evidence names one record a change's outcome rests on. Href is the control
// API path that serves it, when one does.
type Evidence struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Href string `json:"href,omitempty"`
}

// Pending is a setup still being measured or judged, or one whose run was
// approved and has not started. StateText says its state in words.
type Pending struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	State     string `json:"state"`
	StateText string `json:"state_text"`
	Model     string `json:"model,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	Run       Run    `json:"run"`
	endpoints []string
}

// NotCovered is what the report does not read, said in the response so it
// never reads as complete.
var NotCovered = []string{
	"Stay optimized checks that tried nothing.",
	"Changes to an endpoint's traffic plan outside an optimization run, such as an adoption. A migration's later steps show only as where its setup stands now.",
	"Custom kernels switched off after an engine change.",
	"Deployment revisions still waiting for Release Guard outside an optimization run.",
	"What serves now on an endpoint an InferCrane agent serves, after a rollout the run recorded.",
	"Why a rolled-out setup on a new or migrated endpoint stopped taking traffic.",
	"Cost and savings: this report computes none; open a change's run report for them.",
}
