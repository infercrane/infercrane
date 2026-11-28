package curatedrecipe

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"
)

// measuredEvidence is the evidence class of a profile InferCrane measured,
// with a public receipt.
const measuredEvidence = "measured-by-infercrane"

// Where a starting setup's command comes from.
const (
	// SourcePublisherDocumented is the serving command the model's publisher
	// documents, with every change from it listed.
	SourcePublisherDocumented = "publisher_documented"
	// SourceMeasuredByInferCrane is a command InferCrane measured, with a
	// public receipt that names this exact model commit, image, GPU, and
	// arguments.
	SourceMeasuredByInferCrane = "measured_by_infercrane"
)

// StartingSetup marks a profile as a starting setup for a team that has never
// served the model: the publisher's documented vLLM command on one common
// GPU, or a command InferCrane measured. It carries where the command comes
// from and, for a measured command, what the receipt measured. It never
// carries an estimate: a number here is a measurement from a public receipt.
type StartingSetup struct {
	Source SetupSource `json:"source"`
	// Measured lists the receipt's operating points for exactly this setup:
	// output tokens per second at a fixed number of requests in flight.
	// Empty for a publisher's command InferCrane has not measured.
	Measured []MeasuredPoint `json:"measured,omitempty"`
	// LicenseNote says whether the model's license allows serving it in the
	// customer's own account, and when the license was read.
	LicenseNote string `json:"license_note"`
	// RanOn names where a measured setup's receipt ran, for a reference line:
	// for example "InferCrane's run on one L4 on Modal, no router".
	RanOn string `json:"ran_on,omitempty"`
	// Measurement is the receipt's own true sentence about how its figures
	// were taken.
	Measurement string `json:"measurement,omitempty"`
}

// SetupSource is where a starting setup's command comes from.
type SetupSource struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	// Date is when the receipt ran, or when InferCrane read the publisher's
	// command.
	Date string `json:"date"`
	// ReceiptURL is the public receipt of a measured setup, and EvidenceURL
	// the published evidence its measured points are read from.
	ReceiptURL  string `json:"receipt_url,omitempty"`
	EvidenceURL string `json:"evidence_url,omitempty"`
	// MeasuredImage is the image digest the receipt ran, and
	// MeasuredImageNote how it relates to the image this setup deploys.
	MeasuredImage     string `json:"measured_image,omitempty"`
	MeasuredImageNote string `json:"measured_image_note,omitempty"`
	// PublisherCommandURL is where the publisher documents its command.
	PublisherCommandURL string `json:"publisher_command_url"`
	// Differences lists, in words, every change from the publisher's
	// command. Empty when the setup runs it as documented.
	Differences []string `json:"differences"`
}

// MeasuredPoint is one traffic cell of a receipt: how many requests were in
// flight, their typical lengths, and the output speed of the whole server.
// Lengths are the cell's mean prompt and answer tokens as the evidence states
// them, or 0 when it does not, and then the cell is never compared with a
// workload. Latency is present only when the receipt's load generator ran
// beside the server.
type MeasuredPoint struct {
	Cell                  string   `json:"cell"`
	Concurrency           int      `json:"concurrency"`
	InputTokens           int      `json:"input_tokens"`
	OutputTokens          int      `json:"output_tokens"`
	OutputTokensPerSecond float64  `json:"output_tokens_per_second"`
	TTFTP95MS             *float64 `json:"ttft_p95_ms,omitempty"`
	InterTokenP95MS       *float64 `json:"inter_token_p95_ms,omitempty"`
}

// Starting is one starting setup with the catalog entry and profile it
// deploys. Starting setups sit beside the catalog's profiles, not among them:
// optimization campaigns start from the catalog's profiles, and a starting
// setup is for a first deploy. Entry.Revision is the commit the setup pins,
// which for a measured setup is the commit its receipt ran.
type Starting struct {
	Entry   Entry
	Profile ServingProfile
}

// startingDefinition names the catalog entry a starting setup deploys and,
// when the setup pins another commit than the entry, that commit and its
// license link.
type startingDefinition struct {
	entry      string
	revision   string
	licenseURL string
	profiles   func() []ServingProfile
}

var startingDefinitions = []startingDefinition{
	{entry: "qwen3.8-27b-fp8", revision: "c3a462cc3d38cf351f3b26cbd763469eeb74ef81", licenseURL: "https://huggingface.co/Qwen/Qwen3.8-27B-FP8/blob/c3a462cc3d38cf351f3b26cbd763469eeb74ef81/LICENSE", profiles: qwen38StartingProfiles},
	{entry: "qwen3-8b", profiles: qwen3StartingProfiles},
	{entry: "qwen3.5-9b", profiles: qwen35StartingProfiles},
	{entry: "glm-4.7-flash", profiles: glm47FlashStartingProfiles},
	{entry: "deepseek-r1-0528-qwen3-8b", profiles: deepSeekR1Qwen3StartingProfiles},
}

// ID names a starting setup in API answers.
func (s Starting) ID() string {
	return s.Entry.Name + "-" + strings.TrimPrefix(s.Profile.Name, "start-")
}

// StartingSetups returns every starting setup in catalog order, which is
// popularity order. Each call returns fresh copies.
func StartingSetups() []Starting {
	byEntry := map[string]startingDefinition{}
	for _, definition := range startingDefinitions {
		byEntry[definition.entry] = definition
	}
	out := []Starting{}
	for _, entry := range All() {
		definition, ok := byEntry[entry.Name]
		if !ok {
			continue
		}
		if definition.revision != "" {
			entry.Revision, entry.LicenseURL = definition.revision, definition.licenseURL
		}
		for _, profile := range definition.profiles() {
			out = append(out, Starting{Entry: cloneEntry(entry), Profile: profile})
		}
	}
	return out
}

// StartingPin reports whether a starting setup pins repository at commit, so
// recorded model sizes may cover it.
func StartingPin(repository, commit string) bool {
	for _, setup := range StartingSetups() {
		if strings.EqualFold(setup.Entry.Model, repository) && strings.EqualFold(setup.Entry.Revision, commit) {
			return true
		}
	}
	return false
}

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestImage   = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
)

// Validate checks that a starting setup says where its command comes from
// in a form a person can check: a known source kind, https links, a date, a
// receipt and measured points only for a measured setup, the model pinned
// by commit, and the runtime release named.
func (s Starting) Validate(now time.Time) error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(s.ID()+": "+format, args...)) }
	setup := s.Profile.Starting
	if setup == nil {
		return fmt.Errorf("%s: not a starting setup", s.ID())
	}
	if !commitPattern.MatchString(s.Entry.Revision) {
		add("the model must be pinned by a 40-character commit")
	}
	if s.Profile.Runtime != "vllm" || s.Profile.RuntimeVersion == "" {
		add("a starting setup runs a named vLLM release")
	}
	if s.Profile.Workload.Image != "" && !digestImage.MatchString(s.Profile.Workload.Image) {
		add("a custom image must be pinned by digest")
	}
	if s.Profile.GPUHint == "" || s.Profile.GPUCount < 1 || len(s.Profile.CompatibleGPUs) != 1 || s.Profile.CompatibleGPUs[0] != s.Profile.GPUHint {
		add("a starting setup names exactly one GPU and a count")
	}
	date, err := time.Parse(time.DateOnly, setup.Source.Date)
	if err != nil {
		add("source date: %v", err)
	} else if date.After(now) {
		add("source date is in the future")
	}
	if !strings.HasPrefix(setup.Source.PublisherCommandURL, "https://") {
		add("publisher_command_url must be an https link")
	}
	if strings.TrimSpace(setup.LicenseNote) == "" || !strings.HasPrefix(s.Entry.LicenseURL, "https://") {
		add("the license and a note on serving it in your own account are required")
	}
	for _, difference := range setup.Source.Differences {
		if strings.TrimSpace(difference) == "" || !strings.HasSuffix(difference, ".") {
			add("each difference is one sentence")
		}
	}
	switch setup.Source.Kind {
	case SourceMeasuredByInferCrane:
		if setup.Source.Label != "Measured by InferCrane" || !strings.HasPrefix(setup.Source.ReceiptURL, receiptBase) || !strings.HasPrefix(setup.Source.EvidenceURL, receiptBase+"evidence/") {
			add("a measured setup links its public receipt and evidence in the docs")
		}
		if strings.TrimSpace(setup.RanOn) == "" || strings.TrimSpace(setup.Measurement) == "" || !digestImage.MatchString(setup.Source.MeasuredImage) || strings.TrimSpace(setup.Source.MeasuredImageNote) == "" {
			add("a measured setup says where it ran, how it was measured, and which image digest it ran")
		}
		if len(setup.Measured) == 0 {
			add("a measured setup lists the receipt's operating points")
		}
	case SourcePublisherDocumented:
		if setup.Source.Label != "Publisher's documented command" || setup.Source.ReceiptURL != "" || setup.Source.EvidenceURL != "" || len(setup.Measured) != 0 {
			add("a publisher's command carries no receipt and no measured points")
		}
	default:
		add("unknown source kind %q", setup.Source.Kind)
	}
	for _, point := range setup.Measured {
		if strings.TrimSpace(point.Cell) == "" || point.Concurrency < 1 || point.InputTokens < 0 || point.OutputTokens < 0 || (point.InputTokens == 0) != (point.OutputTokens == 0) || point.OutputTokensPerSecond <= 0 {
			add("measured point %q needs a cell, its load, both lengths or neither, and a positive speed", point.Cell)
		}
		if point.TTFTP95MS != nil && *point.TTFTP95MS <= 0 || point.InterTokenP95MS != nil && *point.InterTokenP95MS <= 0 {
			add("measured point %q has a latency that is not positive", point.Cell)
		}
	}
	return errors.Join(problems...)
}

// startingProfile is a starting setup on one GPU type. It deploys like any
// other vLLM profile: the runtime's pinned image for that release, with the
// given extra arguments and engine environment.
func startingProfile(gpu string, gpuCount int, args []string, env map[string]string, setup StartingSetup, limitations ...string) ServingProfile {
	name := "start-" + strings.ToLower(gpu)
	display := "Starting setup on " + gpu
	if gpuCount > 1 {
		name += fmt.Sprintf("-x%d", gpuCount)
		display = fmt.Sprintf("Starting setup on %d × %s", gpuCount, gpu)
	}
	evidence, scope := configurationEvidence, startingScope
	if setup.Source.Kind == SourceMeasuredByInferCrane {
		evidence, scope = measuredEvidence, measuredStartingScope
	}
	return ServingProfile{
		Name: name, DisplayName: display,
		Description:    "A starting setup: " + strings.ToLower(setup.Source.Label[:1]) + setup.Source.Label[1:] + " on " + display[len("Starting setup on "):] + ". The Proof on your own traffic confirms or refuses it.",
		Runtime:        "vllm",
		RuntimeVersion: "0.34.0",
		ComputeMode:    "elastic", GPUHint: gpu, CompatibleGPUs: []string{gpu}, GPUCount: gpuCount,
		MinReplicas: 1, MaxReplicas: 1,
		RuntimeArgs:   append([]string{}, args...),
		RuntimeEnv:    maps.Clone(env),
		EvidenceClass: evidence, QualificationScope: scope,
		Limitations: append([]string{"Provider capacity, latency at your load, and answer quality on your prompts are unknown until the Proof runs on your traffic."}, limitations...),
		Starting:    &setup,
	}
}

const startingScope = "The publisher's documented vLLM command, read at the pinned model commit and checked against vLLM 0.34.0's arguments and parsers. InferCrane has not measured it; GPU fit is InferCrane's estimate, and speed, latency, and price are not claims."

const measuredStartingScope = "A command InferCrane measured on this GPU, model commit, and vLLM image, with a public receipt. The receipt's load and prompts are not yours: speed at your load, latency, and answer quality on your prompts are confirmed only by the Proof on your traffic."

func publisherDocumented(url, date, licenseNote string, differences ...string) StartingSetup {
	return StartingSetup{Source: SetupSource{Kind: SourcePublisherDocumented, Label: "Publisher's documented command", Date: date, PublisherCommandURL: url, Differences: append([]string{}, differences...)}, LicenseNote: licenseNote}
}

func measuredByInferCrane(receipt, evidence, publisherURL, date, licenseNote string, measured []MeasuredPoint, differences ...string) StartingSetup {
	return StartingSetup{Source: SetupSource{Kind: SourceMeasuredByInferCrane, Label: "Measured by InferCrane", Date: date, ReceiptURL: receiptBase + receipt, EvidenceURL: receiptBase + "evidence/" + evidence, PublisherCommandURL: publisherURL, Differences: append([]string{}, differences...)}, Measured: append([]MeasuredPoint{}, measured...), LicenseNote: licenseNote}
}

func ms(value float64) *float64 { return &value }

const (
	apacheServingNote = "Apache-2.0, read from the model card at the pinned commit on 2026-11-28: it allows serving the model in your own account, commercially included, if you keep its license notice."
	mitServingNote    = "MIT, read from the model card at the pinned commit on 2026-11-28: it allows serving the model in your own account, commercially included, if you keep its license notice."
	glmServingNote    = "MIT, declared in the model card's metadata at the pinned commit (the repository has no LICENSE file), read 2026-11-28: it allows serving the model in your own account, commercially included, if you keep its license notice."
	receiptBase       = "https://github.com/infercrane/infercrane/blob/main/docs/testing/"
)

// qwen3Reasoning is the Qwen3 card's command in vLLM 0.34.0 terms. The card
// documents `--enable-reasoning --reasoning-parser deepseek_r1`; vLLM 0.34.0
// has no --enable-reasoning (vllm/engine/arg_utils.py at v0.34.0), and the
// reasoning parser alone turns reasoning output on.
var qwen3Reasoning = []string{"--reasoning-parser", "deepseek_r1"}

const qwen3DropsEnableReasoning = "Leaves out the card's --enable-reasoning, which vLLM 0.34.0 no longer has; --reasoning-parser alone turns reasoning output on."

// qwen3StartingProfiles are Qwen3-8B's starting setups. The L4 one is what
// InferCrane measured on 26 Nov 2026 as the current setup: vLLM 0.34.0's
// defaults with an 8,192-token context, at the pinned commit, in BF16.
func qwen3StartingProfiles() []ServingProfile {
	publisher := "https://huggingface.co/Qwen/Qwen3-8B/blob/b968826d9c46dd6066d109eabc6255188de91218/README.md"
	// Each point is the median of the three servers of the "defaults" setup
	// in the receipt's packed evidence: mean prompt and answer tokens, output
	// tokens per second, and p95 time to first token and between tokens. The
	// load generator ran in each server's container, reasoning off.
	l4 := measuredByInferCrane("qwen3-8b-fp8-l4-confirmation-2026-11-26.md", "qwen3-8b-fp8-l4-confirmation-2026-11-26.json", publisher, "2026-11-26", apacheServingNote,
		[]MeasuredPoint{
			{Cell: "short chat", Concurrency: 16, InputTokens: 43, OutputTokens: 264, OutputTokensPerSecond: 242.7, TTFTP95MS: ms(218.1), InterTokenP95MS: ms(65.5)},
			{Cell: "short chat", Concurrency: 64, InputTokens: 42, OutputTokens: 269, OutputTokensPerSecond: 791.2, TTFTP95MS: ms(286.9), InterTokenP95MS: ms(81.1)},
			{Cell: "long context", Concurrency: 4, InputTokens: 3901, OutputTokens: 295, OutputTokensPerSecond: 45.7, TTFTP95MS: ms(1379.5), InterTokenP95MS: ms(83.3)},
			{Cell: "long context", Concurrency: 16, InputTokens: 3914, OutputTokens: 295, OutputTokensPerSecond: 60.0, TTFTP95MS: ms(52624.3), InterTokenP95MS: ms(96.3)},
			{Cell: "long output", Concurrency: 16, InputTokens: 770, OutputTokens: 1301, OutputTokensPerSecond: 199.8, TTFTP95MS: ms(2032.7), InterTokenP95MS: ms(81.5)},
		},
		"Leaves out the card's --enable-reasoning --reasoning-parser deepseek_r1, as the measured run did: answers carry the model's reasoning inline, so add --reasoning-parser deepseek_r1 if your application reads it separately.",
		"Adds --max-model-len 8192: the model's own 40,960-token context needs more KV cache than one L4 holds next to BF16 weights, and vLLM refuses to start then.",
	)
	l4.RanOn = "InferCrane's run on one L4 on Modal, no router"
	l4.Measurement = "Three fresh servers on Modal, each with one L4; the load generator ran in each server's container, with no router; each figure is the median of the three servers, with reasoning off."
	l4.Source.MeasuredImage = "vllm/vllm-openai@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484"
	l4.Source.MeasuredImageNote = "The receipt ran sha256:cf5b2fdd…, the amd64 image of the list sha256:20fdb089… that this setup deploys."
	a10g := publisherDocumented(publisher, "2026-11-28", apacheServingNote, qwen3DropsEnableReasoning,
		"Adds --max-model-len 8192: the model's own 40,960-token context does not fit next to BF16 weights on 24 GB, as InferCrane measured on an L4 with the same limit.")
	large := publisherDocumented(publisher, "2026-11-28", apacheServingNote, qwen3DropsEnableReasoning)
	return []ServingProfile{
		startingProfile("L4", 1, []string{"--max-model-len", "8192"}, nil, l4, "The receipt measured BF16 weights; FP8 weights served faster on the same L4 but scored lower on 1,000 graded tasks and were refused."),
		startingProfile("A10G", 1, append(append([]string{}, qwen3Reasoning...), "--max-model-len", "8192"), nil, a10g),
		startingProfile("L40S", 1, qwen3Reasoning, nil, large),
		startingProfile("H100", 1, qwen3Reasoning, nil, large, "InferCrane's H100 receipt for this model measured FP8 weights, not this BF16 command, so it is not this setup's source."),
	}
}

// deepSeekR1Qwen3StartingProfiles run DeepSeek-R1-0528-Qwen3-8B as its card
// says: "in the same manner as Qwen3-8B".
func deepSeekR1Qwen3StartingProfiles() []ServingProfile {
	setup := publisherDocumented("https://huggingface.co/deepseek-ai/DeepSeek-R1-0528-Qwen3-8B/blob/6e8885a6ff5c1dc5201574c8fd700323f23c25fa/README.md", "2026-11-28", mitServingNote,
		"The card says to run it the same way as Qwen3-8B; this is Qwen3-8B's documented vLLM command.", qwen3DropsEnableReasoning)
	reasoning := "Reasoning answers run long; the model's own 131,072-token context is what its card describes, and shorter limits cut its reasoning."
	return []ServingProfile{
		startingProfile("L40S", 1, qwen3Reasoning, nil, setup, reasoning),
		startingProfile("H100", 1, qwen3Reasoning, nil, setup, reasoning),
	}
}

// qwen35StartingProfiles are Qwen3.5-9B's card command with tool calling, on
// GPUs where its BF16 weights leave room for the KV cache.
func qwen35StartingProfiles() []ServingProfile {
	setup := publisherDocumented("https://huggingface.co/Qwen/Qwen3.5-9B/blob/c202236235762e1c871ad0ccb60c8ee5ba337b9a/README.md", "2026-11-28", apacheServingNote)
	args := []string{"--tensor-parallel-size", "1", "--max-model-len", "262144", "--reasoning-parser", "qwen3", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder"}
	return []ServingProfile{
		startingProfile("L40S", 1, args, nil, setup),
		startingProfile("H100", 1, args, nil, setup),
	}
}

// qwen38StartingProfiles is the setup InferCrane measured on 23 Nov 2026 as
// the current setup: the publisher's command for one H100 in FP8 from vLLM's
// recipe page, with --max-num-seqs 512, on vLLM's Rust front end.
func qwen38StartingProfiles() []ServingProfile {
	// The point is the receipt's current setup: the mean output tokens per
	// second of one window's turns on one server, at 32 requests at once. The
	// evidence records the replayed trace's shape, not the measured turns'
	// lengths, so the point has none and is never compared with a workload.
	// Its latency crossed a tunnel, so none is recorded.
	setup := measuredByInferCrane("qwen38-27b-fp8-h100-campaign-2026-11-23.md", "qwen38-27b-fp8-h100-campaign-2026-11-23.json", "https://recipes.vllm.ai/Qwen/Qwen3.8-27B", "2026-11-23", apacheServingNote,
		[]MeasuredPoint{{Cell: "replayed chat trace", Concurrency: 32, OutputTokensPerSecond: 792}},
		"Adds --max-num-seqs 512: the published command's 1,024 does not start on one H100 with vLLM 0.34.0.",
		"Runs vLLM's Rust front end (VLLM_USE_RUST_FRONTEND=1), as the measured run did.",
	)
	setup.RanOn = "InferCrane's run on one H100 on Modal, through InferCrane's gateway and a tunnel"
	setup.Measurement = "One server with one H100 on Modal, measured through InferCrane's gateway in a laptop cluster and a tunnel; 792 output tokens a second is the mean of one window's turns on that server, and the lengths of those turns are not recorded."
	setup.Source.MeasuredImage = "vllm/vllm-openai@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1"
	setup.Source.MeasuredImageNote = "The receipt ran the list sha256:20fdb089… that this setup deploys."
	return []ServingProfile{startingProfile("H100", 1,
		[]string{"--tensor-parallel-size", "1", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder", "--reasoning-parser", "qwen3", "--mm-encoder-tp-mode", "data", "--max-num-seqs", "512"},
		map[string]string{"VLLM_USE_RUST_FRONTEND": "1"}, setup,
		"The receipt's latency went through a tunnel from a laptop, so it publishes no absolute latency.",
		"The Rust front end is an engine environment variable: RunPod Pods, AWS EC2, Google Cloud, and Kubernetes pass it; RunPod Serverless, SkyPilot, and Dynamo refuse the setup before launch.",
		"The publisher's speculation option served about a third more output in the same receipt, with a worse p95 time to first token; it is not in this setup.")}
}

// glm47FlashStartingProfiles is GLM-4.7-Flash's card command on one H100.
func glm47FlashStartingProfiles() []ServingProfile {
	setup := publisherDocumented("https://huggingface.co/zai-org/GLM-4.7-Flash/blob/7dd20894a642a0aa287e9827cb1a1f7f91386b67/README.md", "2026-11-28", glmServingNote,
		"Runs on one H100 with --tensor-parallel-size 1; the card's command uses 4 GPUs.",
		"Writes the speculation option as one JSON value; the card sets the same two fields with dotted flags.",
		"Leaves out --served-model-name glm-4.7-flash: InferCrane serves every model under its repository name.",
	)
	return []ServingProfile{startingProfile("H100", 1,
		[]string{"--tensor-parallel-size", "1", "--speculative-config", `{"method":"mtp","num_speculative_tokens":1}`, "--tool-call-parser", "glm47", "--reasoning-parser", "glm45", "--enable-auto-tool-choice"},
		nil, setup,
		"Its BF16 weights take most of one H100, so InferCrane bounds the context at deploy when one full-length request does not fit next to them.")}
}
