package controlapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/infercrane/infercrane/internal/computeconnection"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/provision"
)

// AWSConnectionService connects a workspace's own AWS account through an IAM
// role the customer creates from InferCrane's CloudFormation template.
type AWSConnectionService interface {
	ExternalID(tenant string) string
	AWSReady() bool
	CreateAWS(context.Context, string, computeconnection.CreateRequest) (domain.ComputeConnection, provision.AWSVerification, error)
	VerifyAWS(context.Context, string, string) (domain.ComputeConnection, provision.AWSVerification, error)
}

// AWSConnectionSetup is what the dashboard needs to send a customer to
// CloudFormation: the stack trusts PrincipalARN, and only with ExternalID.
type AWSConnectionSetup struct {
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	ExternalID     string `json:"external_id,omitempty"`
	PrincipalARN   string `json:"principal_arn,omitempty"`
	TemplateURL    string `json:"template_url,omitempty"`
	Region         string `json:"region,omitempty"`
	QuickCreateURL string `json:"quick_create_url,omitempty"`
	StackName      string `json:"stack_name,omitempty"`
}

var setupRegionPattern = regexp.MustCompile(`^[a-z]{2}(-gov)?-[a-z]+-[0-9]$`)

// awsConnectionStackName is the stack the quick-create link names. One stack
// per account and workspace is enough: the role is not region-bound.
const awsConnectionStackName = "InferCrane-Connection"

func (a API) awsSetupReason() string {
	switch {
	case a.ComputeConnections == nil:
		return "This control plane cannot store compute connections."
	case a.AWSConnections == nil || !a.AWSConnections.AWSReady():
		return "This control plane has no AWS identity to connect with."
	case a.AWSConnectionPrincipalARN == "" || a.AWSConnectionTemplateURL == "":
		return "This control plane has no published AWS connection template."
	}
	return ""
}

// awsConnectionSetup answers GET /api/v1/compute/connections/aws-setup.
func (a API) awsConnectionSetup(w http.ResponseWriter, r *http.Request) {
	if reason := a.awsSetupReason(); reason != "" {
		writeJSON(w, http.StatusOK, AWSConnectionSetup{State: "unavailable", Reason: reason})
		return
	}
	region := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("region")))
	if region == "" {
		region = "us-east-1"
	}
	if !setupRegionPattern.MatchString(region) {
		writeError(w, http.StatusBadRequest, "invalid_request", "region must look like us-east-1")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	externalID := a.AWSConnections.ExternalID(actor.TenantID)
	if externalID == "" {
		writeJSON(w, http.StatusOK, AWSConnectionSetup{State: "unavailable", Reason: "This control plane has no AWS identity to connect with."})
		return
	}
	writeJSON(w, http.StatusOK, AWSConnectionSetup{
		State: "ready", ExternalID: externalID, PrincipalARN: a.AWSConnectionPrincipalARN,
		TemplateURL: a.AWSConnectionTemplateURL, Region: region, StackName: awsConnectionStackName,
		QuickCreateURL: awsQuickCreateURL(region, a.AWSConnectionTemplateURL, externalID, a.AWSConnectionPrincipalARN),
	})
}

func awsQuickCreateURL(region, templateURL, externalID, principalARN string) string {
	query := url.Values{}
	query.Set("templateURL", templateURL)
	query.Set("stackName", awsConnectionStackName)
	query.Set("param_ExternalId", externalID)
	query.Set("param_InferCranePrincipalArn", principalARN)
	return "https://" + region + ".console.aws.amazon.com/cloudformation/home?region=" + region + "#/stacks/quickcreate?" + query.Encode()
}

func (a API) createAWSConnection(w http.ResponseWriter, r *http.Request, request computeconnection.CreateRequest) {
	if reason := a.awsSetupReason(); reason != "" {
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", reason)
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, verification, err := a.AWSConnections.CreateAWS(r.Context(), actor.TenantID, request)
	var notVerified computeconnection.ErrAWSNotVerified
	switch {
	case errors.As(err, &notVerified):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":        map[string]any{"code": "verification_failed", "category": "validation", "message": "The AWS role did not pass every check.", "retryable": false, "remediation": "Fix the failed checks listed in verification, then connect again."},
			"verification": notVerified.Verification,
		})
		return
	case errors.Is(err, domain.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	case errors.Is(err, computeconnection.ErrAWSUnavailable):
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", err.Error())
		return
	case err != nil:
		writeError(w, http.StatusUnprocessableEntity, "verification_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "compute_connection.create", ResourceType: "compute_connection", ResourceName: item.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"connection": computeConnectionResponse(item), "verification": verification})
}

// verifyComputeConnection answers POST /api/v1/compute/connections/{id}/verify:
// the AWS checks as they are now. It changes nothing in AWS or here.
func (a API) verifyComputeConnection(w http.ResponseWriter, r *http.Request) {
	if a.ComputeConnections == nil || a.AWSConnections == nil {
		writeError(w, http.StatusNotFound, "not_found", "compute connection was not found")
		return
	}
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<10)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is too large")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	id := r.PathValue("id")
	connection, err := a.ComputeConnections.Get(r.Context(), actor.TenantID, id)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "compute connection was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "compute connection could not be read")
		return
	}
	if connection.Provider != "aws" {
		writeError(w, http.StatusUnprocessableEntity, "verification_unavailable", "Only AWS connections are checked again here; a RunPod key is checked when it is added.")
		return
	}
	item, verification, err := a.AWSConnections.VerifyAWS(r.Context(), actor.TenantID, id)
	if err != nil {
		writeError(w, http.StatusBadGateway, "verification_unavailable", "The AWS connection could not be checked: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": computeConnectionResponse(item), "verification": verification})
}

// refuseUnopenedConnectionLaunch refuses a deployment or optimization run on a
// connection whose launch path is not open. An AWS connection proves access,
// launch permission, and quota; GPU servers in the customer's account are not
// started from here yet, because the hosted gateway has no qualified network
// path to them.
func refuseUnopenedConnectionLaunch(w http.ResponseWriter, connection domain.ComputeConnection) bool {
	if connection.Provider != "aws" {
		return false
	}
	writeErrorWithRemediation(w, http.StatusConflict, "compute_connection_launch_unavailable",
		"Your AWS account is connected and checked, but InferCrane does not start GPU servers in a connected AWS account yet.",
		"Deploy on a RunPod account you connect in Settings → Connections (--cloud runpod --compute-connection NAME), or run the InferCrane agent in your EKS cluster.")
	return true
}
