package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// AWSAccess is what a workspace's AWS compute connection holds: the role
// InferCrane assumes in the customer's account, the external ID that role
// requires, and where GPU servers would run. None of it is a long-lived secret;
// it is still stored encrypted because the external ID guards the role against
// other InferCrane workspaces naming it.
type AWSAccess struct {
	RoleARN          string   `json:"role_arn"`
	ExternalID       string   `json:"external_id"`
	Region           string   `json:"region"`
	SubnetIDs        []string `json:"subnet_ids,omitempty"`
	SecurityGroupIDs []string `json:"security_group_ids,omitempty"`
}

var (
	awsRoleARNPattern    = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):role/[\w+=,.@/-]{1,512}$`)
	awsRegionPattern     = regexp.MustCompile(`^[a-z]{2}(-gov)?-[a-z]+-[0-9]$`)
	awsSubnetPattern     = regexp.MustCompile(`^subnet-[0-9a-f]{8,17}$`)
	awsSecurityGroupPatt = regexp.MustCompile(`^sg-[0-9a-f]{8,17}$`)
	awsExternalIDPattern = regexp.MustCompile(`^[\w+=,.@:/-]{2,128}$`)
	awsErrorCodePattern  = regexp.MustCompile(`\(([A-Za-z.]+)\)`)
)

// Validate checks the shape of the access before any AWS call.
func (a AWSAccess) Validate() error {
	if !awsRoleARNPattern.MatchString(a.RoleARN) {
		return errors.New("the role ARN must look like arn:aws:iam::123456789012:role/NAME")
	}
	if !awsExternalIDPattern.MatchString(a.ExternalID) {
		return errors.New("the external ID is missing or invalid")
	}
	if !awsRegionPattern.MatchString(a.Region) {
		return errors.New("the AWS region must look like us-east-1")
	}
	if len(a.SubnetIDs) > 16 || len(a.SecurityGroupIDs) > 5 {
		return errors.New("at most 16 subnets and 5 security groups are accepted")
	}
	for _, id := range a.SubnetIDs {
		if !awsSubnetPattern.MatchString(id) {
			return fmt.Errorf("subnet %q must look like subnet-0123abcd", id)
		}
	}
	for _, id := range a.SecurityGroupIDs {
		if !awsSecurityGroupPatt.MatchString(id) {
			return fmt.Errorf("security group %q must look like sg-0123abcd", id)
		}
	}
	return nil
}

// AccountID is the 12-digit account the role lives in.
func (a AWSAccess) AccountID() string {
	match := awsRoleARNPattern.FindStringSubmatch(a.RoleARN)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

// AWSCheck is one plain result of verifying a connection. State is passed,
// failed, warning, or unknown; unknown is never shown as passed.
type AWSCheck struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// AWSGPUOption is one GPU server type and what the account's quota and the
// region's offerings say about it. Offered is not in stock: EC2 reports
// capacity only at launch, so Capacity stays "unknown".
type AWSGPUOption struct {
	GPU          string   `json:"gpu"`
	InstanceType string   `json:"instance_type"`
	VCPUs        int      `json:"vcpus"`
	QuotaFamily  string   `json:"quota_family"`
	Offered      string   `json:"offered"`
	Zones        []string `json:"zones,omitempty"`
	Quota        string   `json:"quota"`
	Capacity     string   `json:"capacity"`
}

// AWSVerification is the result of verifying a connection. Verified is true
// only when the role is assumable with the external ID, refuses without it,
// and is allowed to launch tagged EC2 instances.
type AWSVerification struct {
	Verified    bool           `json:"verified"`
	AccountID   string         `json:"account_id,omitempty"`
	Region      string         `json:"region"`
	Checks      []AWSCheck     `json:"checks"`
	Quotas      map[string]int `json:"quota_vcpus,omitempty"`
	GPUs        []AWSGPUOption `json:"gpus,omitempty"`
	CheckedAt   time.Time      `json:"checked_at"`
	Limitations []string       `json:"limitations"`
}

// awsGPUServer is the smallest single-GPU (or smallest) EC2 type per GPU the
// dashboard offers. Families G and P have separate on-demand vCPU quotas.
type awsGPUServer struct {
	GPU, InstanceType, Family string
	VCPUs                     int
}

var awsGPUServers = []awsGPUServer{
	{GPU: "L4", InstanceType: "g6.xlarge", Family: "G", VCPUs: 4},
	{GPU: "A10G", InstanceType: "g5.xlarge", Family: "G", VCPUs: 4},
	{GPU: "L40S", InstanceType: "g6e.xlarge", Family: "G", VCPUs: 4},
	{GPU: "T4", InstanceType: "g4dn.xlarge", Family: "G", VCPUs: 4},
	{GPU: "A100", InstanceType: "p4d.24xlarge", Family: "P", VCPUs: 96},
	{GPU: "H100", InstanceType: "p5.48xlarge", Family: "P", VCPUs: 192},
}

// Service Quotas codes for running on-demand instances, in vCPUs.
var awsQuotaCodes = map[string]string{"G": "L-DB2E81BA", "P": "L-417A185B"}

// awsGPUAMIParameter is the public SSM parameter for the AWS Deep Learning
// base GPU AMI. The launch-permission dry run uses it so the check proves the
// same image lookup a launch needs.
const awsGPUAMIParameter = "/aws/service/deeplearning/ami/x86_64/base-oss-nvidia-driver-gpu-ubuntu-22.04/latest/ami-id"

// AWSConnectionVerifier verifies a workspace's AWS role from the control
// plane's own AWS identity. Every call is read-only or an EC2 dry run; it never
// creates, changes, or reserves an AWS resource.
type AWSConnectionVerifier struct {
	Binary string
	Runner CommandRunner
	Now    func() time.Time
}

func (v AWSConnectionVerifier) runner() (CommandRunner, error) {
	if v.Runner != nil {
		return v.Runner, nil
	}
	binary := v.Binary
	if binary == "" {
		binary = "aws"
	}
	if _, err := exec.LookPath(binary); err != nil {
		return nil, errors.New("AWS CLI v2 is required on the control plane")
	}
	return execRunner{binary: binary}, nil
}

// VerifyAWS runs every check and reports each one. It returns an error only
// when the checks could not run at all.
func (v AWSConnectionVerifier) VerifyAWS(ctx context.Context, access AWSAccess) (AWSVerification, error) {
	now := time.Now().UTC()
	if v.Now != nil {
		now = v.Now().UTC()
	}
	result := AWSVerification{Region: access.Region, CheckedAt: now, Limitations: []string{
		"EC2 reports free GPU capacity only when an instance launches; offered in a zone is not in stock",
		"no GPU server was started and nothing was reserved",
	}}
	if err := access.Validate(); err != nil {
		return result, err
	}
	runner, err := v.runner()
	if err != nil {
		return result, err
	}
	add := func(name, state, message string) {
		result.Checks = append(result.Checks, AWSCheck{Name: name, State: state, Message: message})
	}

	// Independent calls run together: the dashboard waits on this answer, and
	// each AWS CLI call costs about a second. Checks are added in a fixed order.
	var (
		environment                []string
		assumeOutput, refuseOutput []byte
		assumeErr, refuseErr       error
	)
	var group sync.WaitGroup
	group.Go(func() { environment, assumeOutput, assumeErr = assumeAWSRole(ctx, runner, access, true) })
	group.Go(func() { _, refuseOutput, refuseErr = assumeAWSRole(ctx, runner, access, false) })
	group.Wait()
	if assumeErr != nil {
		add("assume_role", "failed", "InferCrane could not assume the role with this workspace's external ID. Check that the stack finished and the ARN is the stack's RoleArn output. "+awsErrorHint(assumeOutput))
		return result, nil
	}
	add("assume_role", "passed", "InferCrane can assume the role with this workspace's external ID.")

	if refuseErr == nil {
		add("external_id_required", "failed", "The role can be assumed without the external ID. Its trust policy must require sts:ExternalId; launch the InferCrane stack again or add the condition.")
	} else if awsDenied(refuseOutput) {
		add("external_id_required", "passed", "The role refuses InferCrane without the external ID.")
	} else {
		add("external_id_required", "unknown", "Could not confirm the role refuses a request without the external ID. "+awsErrorHint(refuseOutput))
	}

	var (
		identity                   []byte
		identityErr                error
		launchState, launchMessage string
		gQuota, pQuota             int
		gQuotaRead, pQuotaRead     bool
		offered                    map[string][]string
	)
	group.Go(func() {
		identity, identityErr = runner.Run(ctx, environment, "sts", "get-caller-identity", "--output", "json", "--no-cli-pager")
	})
	group.Go(func() { launchState, launchMessage = v.launchPermission(ctx, runner, environment, access) })
	group.Go(func() { gQuota, gQuotaRead = readAWSQuota(ctx, runner, environment, access.Region, awsQuotaCodes["G"]) })
	group.Go(func() { pQuota, pQuotaRead = readAWSQuota(ctx, runner, environment, access.Region, awsQuotaCodes["P"]) })
	group.Go(func() { offered = readAWSOfferings(ctx, runner, environment, access.Region) })
	group.Wait()

	var caller struct {
		Account string `json:"Account"`
	}
	if identityErr != nil || json.Unmarshal(identity, &caller) != nil || caller.Account == "" {
		add("account", "unknown", "Could not read which AWS account the role belongs to.")
	} else if caller.Account != access.AccountID() {
		add("account", "failed", "The assumed role belongs to a different AWS account than the ARN names.")
	} else {
		result.AccountID = caller.Account
		add("account", "passed", "The role is in AWS account "+caller.Account+".")
	}
	add("launch_permission", launchState, launchMessage)

	result.Quotas = map[string]int{}
	if gQuotaRead {
		result.Quotas["G"] = gQuota
	}
	if pQuotaRead {
		result.Quotas["P"] = pQuota
	}
	for _, server := range awsGPUServers {
		option := AWSGPUOption{GPU: server.GPU, InstanceType: server.InstanceType, VCPUs: server.VCPUs, QuotaFamily: server.Family, Offered: "unknown", Quota: "unknown", Capacity: "unknown"}
		if offered != nil {
			zones := offered[server.InstanceType]
			option.Zones = zones
			option.Offered = map[bool]string{true: "offered", false: "not_offered"}[len(zones) > 0]
		}
		if value, ok := result.Quotas[server.Family]; ok {
			option.Quota = map[bool]string{true: "enough", false: "too_low"}[value >= server.VCPUs]
		}
		result.GPUs = append(result.GPUs, option)
	}
	switch g, ok := result.Quotas["G"]; {
	case !ok:
		add("gpu_quota", "unknown", "Could not read the EC2 GPU quota (Service Quotas). GPU servers may still be refused at launch.")
	case g < 4:
		add("gpu_quota", "warning", fmt.Sprintf("The account can run %d vCPUs of G-family GPU servers in %s; the smallest needs 4. Request an increase for \"Running On-Demand G and VT instances\" in Service Quotas.", g, access.Region))
	default:
		add("gpu_quota", "passed", fmt.Sprintf("The account can run %d vCPUs of G-family GPU servers in %s.", g, access.Region))
	}
	if p, ok := result.Quotas["P"]; ok {
		add("gpu_quota_large", map[bool]string{true: "passed", false: "warning"}[p >= 96], fmt.Sprintf("The account can run %d vCPUs of P-family GPU servers (A100, H100) in %s; the smallest needs 96.", p, access.Region))
	} else {
		add("gpu_quota_large", "unknown", "Could not read the P-family (A100, H100) quota.")
	}
	if offered == nil {
		add("gpu_offerings", "unknown", "Could not read which GPU server types "+access.Region+" offers.")
	} else {
		names := []string{}
		for _, option := range result.GPUs {
			if option.Offered == "offered" {
				names = append(names, option.GPU)
			}
		}
		if len(names) == 0 {
			add("gpu_offerings", "warning", access.Region+" offers none of the GPU server types InferCrane uses.")
		} else {
			add("gpu_offerings", "passed", access.Region+" offers "+strings.Join(names, ", ")+". Free capacity is known only at launch.")
		}
	}
	result.Verified = checkState(result.Checks, "assume_role") == "passed" &&
		checkState(result.Checks, "external_id_required") == "passed" &&
		checkState(result.Checks, "account") != "failed" &&
		checkState(result.Checks, "launch_permission") == "passed"
	return result, nil
}

func checkState(checks []AWSCheck, name string) string {
	for _, check := range checks {
		if check.Name == name {
			return check.State
		}
	}
	return ""
}

// launchPermission dry-runs the tagged launch a GPU server would use. EC2
// answers DryRunOperation when the role may launch it, without launching.
func (v AWSConnectionVerifier) launchPermission(ctx context.Context, runner CommandRunner, environment []string, access AWSAccess) (string, string) {
	output, err := runner.Run(ctx, environment, "ssm", "get-parameter", "--region", access.Region, "--name", awsGPUAMIParameter, "--query", "Parameter.Value", "--output", "text", "--no-cli-pager")
	image := strings.TrimSpace(string(output))
	if err != nil || !strings.HasPrefix(image, "ami-") {
		return "failed", "The role could not read the AWS Deep Learning GPU image ID in " + access.Region + ". " + awsErrorHint(output)
	}
	tags := `[{"ResourceType":"instance","Tags":[{"Key":"infercrane:managed","Value":"true"},{"Key":"infercrane:external-key","Value":"connection-check"}]},{"ResourceType":"volume","Tags":[{"Key":"infercrane:managed","Value":"true"},{"Key":"infercrane:external-key","Value":"connection-check"}]}]`
	args := []string{"ec2", "run-instances", "--dry-run", "--region", access.Region, "--image-id", image, "--instance-type", "g6.xlarge", "--count", "1", "--tag-specifications", tags, "--output", "json", "--no-cli-pager"}
	if len(access.SubnetIDs) > 0 {
		network, _ := json.Marshal([]map[string]any{{"DeviceIndex": 0, "SubnetId": access.SubnetIDs[0], "Groups": access.SecurityGroupIDs}})
		args = append(args, "--network-interfaces", string(network))
	}
	output, err = runner.Run(ctx, environment, args...)
	message := strings.ToLower(string(output))
	switch {
	case err == nil, strings.Contains(message, "dryrunoperation"):
		return "passed", "The role may launch InferCrane-tagged GPU servers (checked with an EC2 dry run; nothing started)."
	case strings.Contains(message, "unauthorizedoperation"):
		return "failed", "The role may not launch InferCrane-tagged GPU servers. Launch the InferCrane stack again so the role has its launch permissions."
	case strings.Contains(message, "invalidsubnet"), strings.Contains(message, "invalidgroup"):
		return "failed", "A subnet or security group you gave does not exist in " + access.Region + "."
	case strings.Contains(message, "vpcidnotspecified"), strings.Contains(message, "novpc"), strings.Contains(message, "default vpc"):
		return "failed", "The account has no default VPC in " + access.Region + ". Give a subnet and security group to launch into."
	default:
		return "unknown", "The launch dry run did not answer clearly. " + awsErrorHint(output)
	}
}

func assumeAWSRole(ctx context.Context, runner CommandRunner, access AWSAccess, withExternalID bool) ([]string, []byte, error) {
	args := []string{"sts", "assume-role", "--role-arn", access.RoleARN, "--role-session-name", "infercrane-connection-check", "--duration-seconds", "900", "--output", "json", "--no-cli-pager"}
	if withExternalID {
		args = append(args, "--external-id", access.ExternalID)
	}
	output, err := runner.Run(ctx, nil, args...)
	if err != nil {
		return nil, output, err
	}
	var credentials awsCredentials
	if json.Unmarshal(output, &credentials) != nil || credentials.Credentials.AccessKeyID == "" || credentials.Credentials.SecretAccessKey == "" || credentials.Credentials.SessionToken == "" {
		return nil, nil, errors.New("AWS role assumption returned invalid temporary credentials")
	}
	return []string{"AWS_ACCESS_KEY_ID=" + credentials.Credentials.AccessKeyID, "AWS_SECRET_ACCESS_KEY=" + credentials.Credentials.SecretAccessKey, "AWS_SESSION_TOKEN=" + credentials.Credentials.SessionToken, "AWS_REGION=" + access.Region, "AWS_DEFAULT_REGION=" + access.Region}, nil, nil
}

func awsDenied(output []byte) bool {
	message := strings.ToLower(string(output))
	return strings.Contains(message, "accessdenied") || strings.Contains(message, "not authorized")
}

// awsErrorHint names the AWS error code only. Raw CLI output can carry
// account IDs, ARNs, and encoded authorization messages, so it is never kept.
func awsErrorHint(output []byte) string {
	match := awsErrorCodePattern.FindSubmatch(output)
	if len(match) != 2 {
		return ""
	}
	return "AWS said " + string(match[1]) + "."
}

func readAWSQuota(ctx context.Context, runner CommandRunner, environment []string, region, code string) (int, bool) {
	output, err := runner.Run(ctx, environment, "service-quotas", "get-service-quota", "--region", region, "--service-code", "ec2", "--quota-code", code, "--output", "json", "--no-cli-pager")
	if err != nil {
		return 0, false
	}
	var response struct {
		Quota struct {
			Value *float64 `json:"Value"`
		} `json:"Quota"`
	}
	if json.Unmarshal(output, &response) != nil || response.Quota.Value == nil || *response.Quota.Value < 0 {
		return 0, false
	}
	return int(*response.Quota.Value), true
}

// readAWSOfferings returns the zones offering each GPU server type, or nil
// when the region's offerings could not be read.
func readAWSOfferings(ctx context.Context, runner CommandRunner, environment []string, region string) map[string][]string {
	types := make([]string, 0, len(awsGPUServers))
	for _, server := range awsGPUServers {
		types = append(types, server.InstanceType)
	}
	output, err := runner.Run(ctx, environment, "ec2", "describe-instance-type-offerings", "--region", region, "--location-type", "availability-zone", "--filters", "Name=instance-type,Values="+strings.Join(types, ","), "--output", "json", "--no-cli-pager")
	if err != nil {
		return nil
	}
	var response struct {
		Offerings []struct {
			InstanceType string `json:"InstanceType"`
			Location     string `json:"Location"`
		} `json:"InstanceTypeOfferings"`
	}
	if json.Unmarshal(output, &response) != nil {
		return nil
	}
	zones := map[string][]string{}
	for _, offering := range response.Offerings {
		zones[offering.InstanceType] = append(zones[offering.InstanceType], offering.Location)
	}
	for key := range zones {
		sort.Strings(zones[key])
	}
	return zones
}

// AWSLaunchProbe answers the launch preflight for one GPU from a workspace's
// AWS connection: quota and zone offerings are read; capacity stays unknown.
type AWSLaunchProbe struct {
	Access   AWSAccess
	Verifier AWSConnectionVerifier
}

func (p AWSLaunchProbe) ProbeLaunch(ctx context.Context, request LaunchProbeRequest) (LaunchProbeEvidence, error) {
	result, err := p.Verifier.VerifyAWS(ctx, p.Access)
	evidence := LaunchProbeEvidence{
		Provider: "aws", Region: p.Access.Region, GPU: request.GPU, GPUCount: request.GPUCount,
		ConnectionState: "configured", AvailabilityState: "unknown", QuotaState: "unknown", Deployability: "unknown",
		Source: "aws.service-quotas+ec2.offerings", ObservedAt: result.CheckedAt, ExpiresAt: result.CheckedAt.Add(5 * time.Minute),
		Limitations: result.Limitations,
	}
	if err != nil {
		evidence.Message = "The AWS connection could not be checked: " + err.Error()
		return evidence, nil
	}
	if !result.Verified {
		evidence.ConnectionState = "connection-required"
		evidence.Deployability = "unavailable"
		evidence.Message = "The AWS connection no longer verifies; check it in Settings → Connections."
		return evidence, nil
	}
	for _, option := range result.GPUs {
		if !strings.EqualFold(option.GPU, request.GPU) {
			continue
		}
		// Offered in a zone is not in stock, so an offered type stays unknown.
		if option.Offered == "not_offered" {
			evidence.AvailabilityState = "unavailable"
		}
		count := request.GPUCount
		if count < 1 {
			count = 1
		}
		if value, ok := result.Quotas[option.QuotaFamily]; ok {
			if value >= option.VCPUs*count {
				evidence.QuotaState = "available"
			} else {
				evidence.QuotaState = "unavailable"
			}
		}
		switch {
		case evidence.AvailabilityState == "unavailable":
			evidence.Deployability = "unavailable"
			evidence.Message = fmt.Sprintf("%s does not offer %s (%s).", p.Access.Region, option.InstanceType, option.GPU)
		case evidence.QuotaState == "unavailable":
			evidence.Deployability = "unavailable"
			evidence.Message = fmt.Sprintf("The account's %s-family quota in %s is %d vCPUs; %s needs %d. Request an increase in Service Quotas before launching.", option.QuotaFamily, p.Access.Region, result.Quotas[option.QuotaFamily], option.InstanceType, option.VCPUs*count)
		default:
			evidence.Message = fmt.Sprintf("%s is offered in %s and the quota allows it. Free capacity is known only at launch.", option.InstanceType, p.Access.Region)
		}
		return evidence, nil
	}
	evidence.Message = "InferCrane has no AWS server type for " + request.GPU + "."
	return evidence, nil
}
