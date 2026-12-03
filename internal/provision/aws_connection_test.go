package provision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// awsConnectionRunner answers the AWS CLI calls a connection check makes. Each
// field changes one answer so a test can break one thing at a time.
type awsConnectionRunner struct {
	mu                 sync.Mutex
	calls              [][]string
	envs               [][]string
	assumeFails        bool
	noExternalIDWorks  bool
	account            string
	dryRun             string
	gQuota, pQuota     string
	offerings          string
	parameterForbidden bool
}

const assumedCredentials = `{"Credentials":{"AccessKeyId":"ASIAEXAMPLE","SecretAccessKey":"secret","SessionToken":"token"}}`

func (r *awsConnectionRunner) Run(_ context.Context, env []string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	r.envs = append(r.envs, env)
	joined := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(joined, "sts assume-role"):
		withExternalID := slices.Contains(args, "--external-id")
		if withExternalID && r.assumeFails || !withExternalID && !r.noExternalIDWorks {
			return []byte("An error occurred (AccessDenied) when calling the AssumeRole operation: User arn:aws:iam::999999999999:user/x is not authorized"), errors.New("exit 254")
		}
		return []byte(assumedCredentials), nil
	case strings.HasPrefix(joined, "sts get-caller-identity"):
		return []byte(`{"Account":"` + r.account + `","Arn":"arn:aws:sts::` + r.account + `:assumed-role/InferCrane/infercrane-connection-check"}`), nil
	case strings.HasPrefix(joined, "ssm get-parameter"):
		if r.parameterForbidden {
			return []byte("An error occurred (AccessDeniedException) when calling the GetParameter operation"), errors.New("exit 254")
		}
		return []byte("ami-0123456789abcdef0\n"), nil
	case strings.HasPrefix(joined, "ec2 run-instances"):
		if !slices.Contains(args, "--dry-run") {
			panic("a connection check must never launch an instance")
		}
		return []byte(r.dryRun), errors.New("exit 254")
	case strings.Contains(joined, "L-DB2E81BA"):
		if r.gQuota == "" {
			return []byte("An error occurred (AccessDeniedException)"), errors.New("exit 254")
		}
		return []byte(`{"Quota":{"Value":` + r.gQuota + `}}`), nil
	case strings.Contains(joined, "L-417A185B"):
		if r.pQuota == "" {
			return []byte("An error occurred (AccessDeniedException)"), errors.New("exit 254")
		}
		return []byte(`{"Quota":{"Value":` + r.pQuota + `}}`), nil
	case strings.HasPrefix(joined, "ec2 describe-instance-type-offerings"):
		return []byte(r.offerings), nil
	}
	return []byte("unexpected"), errors.New("unexpected AWS call " + joined)
}

func healthyAWSRunner() *awsConnectionRunner {
	return &awsConnectionRunner{
		account: "123456789012",
		dryRun:  "An error occurred (DryRunOperation) when calling the RunInstances operation: Request would have succeeded, but DryRun flag is set.",
		gQuota:  "8.0", pQuota: "0.0",
		offerings: `{"InstanceTypeOfferings":[{"InstanceType":"g6.xlarge","Location":"us-east-1b"},{"InstanceType":"g6.xlarge","Location":"us-east-1a"},{"InstanceType":"g5.xlarge","Location":"us-east-1a"}]}`,
	}
}

var testAWSAccess = AWSAccess{RoleARN: "arn:aws:iam::123456789012:role/InferCrane-Connection-InferCraneRole-ABC", ExternalID: "infercrane-0123456789abcdef0123456789abcdef", Region: "us-east-1"}

func checkNamed(t *testing.T, result AWSVerification, name string) AWSCheck {
	t.Helper()
	for _, check := range result.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no %s check in %#v", name, result.Checks)
	return AWSCheck{}
}

func TestAWSConnectionVerifierPassesAHealthyRoleWithoutCreatingAnything(t *testing.T) {
	runner := healthyAWSRunner()
	verifier := AWSConnectionVerifier{Runner: runner, Now: func() time.Time { return time.Unix(1000, 0) }}
	result, err := verifier.VerifyAWS(context.Background(), testAWSAccess)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Verified || result.AccountID != "123456789012" || result.Quotas["G"] != 8 || result.Quotas["P"] != 0 {
		t.Fatalf("result=%#v", result)
	}
	for name, state := range map[string]string{"assume_role": "passed", "external_id_required": "passed", "account": "passed", "launch_permission": "passed", "gpu_quota": "passed", "gpu_quota_large": "warning", "gpu_offerings": "passed"} {
		if got := checkNamed(t, result, name); got.State != state {
			t.Fatalf("%s=%#v", name, got)
		}
	}
	l4 := result.GPUs[0]
	if l4.GPU != "L4" || l4.Offered != "offered" || l4.Quota != "enough" || l4.Capacity != "unknown" || strings.Join(l4.Zones, ",") != "us-east-1a,us-east-1b" {
		t.Fatalf("L4=%#v", l4)
	}
	h100 := result.GPUs[len(result.GPUs)-1]
	if h100.GPU != "H100" || h100.Offered != "not_offered" || h100.Quota != "too_low" {
		t.Fatalf("H100=%#v", h100)
	}
	// The probe under the assumed role carries only temporary credentials and
	// the region; the assume call itself uses the control plane's identity.
	for index, call := range runner.calls {
		if call[0] == "sts" && call[1] == "assume-role" {
			if runner.envs[index] != nil {
				t.Fatalf("assume-role ran with env %v", runner.envs[index])
			}
			continue
		}
		if !slices.Contains(runner.envs[index], "AWS_SESSION_TOKEN=token") || !slices.Contains(runner.envs[index], "AWS_REGION=us-east-1") {
			t.Fatalf("%v ran without the assumed role: %v", call, runner.envs[index])
		}
	}
	if len(result.Limitations) == 0 || !strings.Contains(strings.Join(result.Limitations, " "), "only when an instance launches") {
		t.Fatalf("limitations=%v", result.Limitations)
	}
}

func TestAWSConnectionVerifierRefusesARoleThatDoesNotRequireTheExternalID(t *testing.T) {
	runner := healthyAWSRunner()
	runner.noExternalIDWorks = true
	result, err := AWSConnectionVerifier{Runner: runner}.VerifyAWS(context.Background(), testAWSAccess)
	if err != nil {
		t.Fatal(err)
	}
	if result.Verified || checkNamed(t, result, "external_id_required").State != "failed" {
		t.Fatalf("result=%#v", result)
	}
}

func TestAWSConnectionVerifierStopsWhenTheRoleCannotBeAssumed(t *testing.T) {
	runner := healthyAWSRunner()
	runner.assumeFails = true
	result, err := AWSConnectionVerifier{Runner: runner}.VerifyAWS(context.Background(), testAWSAccess)
	if err != nil {
		t.Fatal(err)
	}
	check := checkNamed(t, result, "assume_role")
	if result.Verified || check.State != "failed" || !strings.Contains(check.Message, "AWS said AccessDenied") || len(result.Checks) != 1 {
		t.Fatalf("result=%#v", result)
	}
	if strings.Contains(check.Message, "999999999999") {
		t.Fatalf("the check repeats an account from AWS's raw error: %q", check.Message)
	}
}

func TestAWSConnectionVerifierReportsLaunchPermissionAndQuotaPlainly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*awsConnectionRunner)
		check  string
		state  string
		passes bool
		words  string
	}{
		{"launch denied", func(r *awsConnectionRunner) {
			r.dryRun = "An error occurred (UnauthorizedOperation) when calling the RunInstances operation: You are not authorized. Encoded authorization failure message: abc"
		}, "launch_permission", "failed", false, "may not launch"},
		{"image unreadable", func(r *awsConnectionRunner) { r.parameterForbidden = true }, "launch_permission", "failed", false, "could not read the AWS Deep Learning GPU image"},
		{"no default vpc", func(r *awsConnectionRunner) {
			r.dryRun = "An error occurred (VPCIdNotSpecified) when calling the RunInstances operation: No default VPC for this user"
		}, "launch_permission", "failed", false, "no default VPC"},
		{"no g quota", func(r *awsConnectionRunner) { r.gQuota = "0.0" }, "gpu_quota", "warning", true, "Request an increase"},
		{"quota unreadable", func(r *awsConnectionRunner) { r.gQuota = "" }, "gpu_quota", "unknown", true, "Could not read"},
		{"wrong account", func(r *awsConnectionRunner) { r.account = "210987654321" }, "account", "failed", false, "different AWS account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := healthyAWSRunner()
			tc.change(runner)
			result, err := AWSConnectionVerifier{Runner: runner}.VerifyAWS(context.Background(), testAWSAccess)
			if err != nil {
				t.Fatal(err)
			}
			check := checkNamed(t, result, tc.check)
			if result.Verified != tc.passes || check.State != tc.state || !strings.Contains(check.Message, tc.words) {
				t.Fatalf("verified=%v check=%#v", result.Verified, check)
			}
			if strings.Contains(check.Message, "Encoded authorization") {
				t.Fatalf("raw AWS output leaked: %q", check.Message)
			}
		})
	}
}

func TestAWSConnectionVerifierDryRunsIntoTheGivenSubnet(t *testing.T) {
	runner := healthyAWSRunner()
	access := testAWSAccess
	access.SubnetIDs, access.SecurityGroupIDs = []string{"subnet-0123abcd"}, []string{"sg-0123abcd"}
	if _, err := (AWSConnectionVerifier{Runner: runner}).VerifyAWS(context.Background(), access); err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.calls {
		if call[0] == "ec2" && call[1] == "run-instances" {
			joined := strings.Join(call, " ")
			if !strings.Contains(joined, `"SubnetId":"subnet-0123abcd"`) || !strings.Contains(joined, `"sg-0123abcd"`) || !strings.Contains(joined, "infercrane:managed") {
				t.Fatalf("dry run %s", joined)
			}
			return
		}
	}
	t.Fatal("no dry run")
}

func TestAWSAccessValidation(t *testing.T) {
	for _, access := range []AWSAccess{
		{RoleARN: "arn:aws:iam::123:role/x", ExternalID: testAWSAccess.ExternalID, Region: "us-east-1"},
		{RoleARN: testAWSAccess.RoleARN, ExternalID: "", Region: "us-east-1"},
		{RoleARN: testAWSAccess.RoleARN, ExternalID: testAWSAccess.ExternalID, Region: "US East"},
		{RoleARN: testAWSAccess.RoleARN, ExternalID: testAWSAccess.ExternalID, Region: "us-east-1", SubnetIDs: []string{"vpc-1"}},
		{RoleARN: testAWSAccess.RoleARN, ExternalID: testAWSAccess.ExternalID, Region: "us-east-1", SecurityGroupIDs: []string{"sg-x"}},
	} {
		if access.Validate() == nil {
			t.Fatalf("accepted %#v", access)
		}
	}
	if testAWSAccess.Validate() != nil || testAWSAccess.AccountID() != "123456789012" {
		t.Fatal("rejected a valid access")
	}
}

func TestAWSLaunchProbeExplainsQuotaBeforeALaunch(t *testing.T) {
	probe := func(t *testing.T, runner *awsConnectionRunner, gpu string) LaunchProbeEvidence {
		t.Helper()
		evidence, err := AWSLaunchProbe{Access: testAWSAccess, Verifier: AWSConnectionVerifier{Runner: runner}}.ProbeLaunch(context.Background(), LaunchProbeRequest{Provider: "aws", GPU: gpu, GPUCount: 1})
		if err != nil {
			t.Fatal(err)
		}
		return evidence
	}
	evidence := probe(t, healthyAWSRunner(), "L4")
	if evidence.QuotaState != "available" || evidence.AvailabilityState != "unknown" || evidence.Deployability != "unknown" || !strings.Contains(evidence.Message, "known only at launch") {
		t.Fatalf("L4 %#v", evidence)
	}
	evidence = probe(t, healthyAWSRunner(), "H100")
	if evidence.AvailabilityState != "unavailable" || evidence.Deployability != "unavailable" {
		t.Fatalf("H100 %#v", evidence)
	}
	runner := healthyAWSRunner()
	runner.offerings = `{"InstanceTypeOfferings":[{"InstanceType":"p5.48xlarge","Location":"us-east-1a"}]}`
	evidence = probe(t, runner, "H100")
	if evidence.QuotaState != "unavailable" || evidence.Deployability != "unavailable" || !strings.Contains(evidence.Message, "Request an increase") {
		t.Fatalf("H100 quota %#v", evidence)
	}
	runner = healthyAWSRunner()
	runner.assumeFails = true
	evidence = probe(t, runner, "L4")
	if evidence.ConnectionState != "connection-required" || evidence.Deployability != "unavailable" {
		t.Fatalf("broken role %#v", evidence)
	}
}
