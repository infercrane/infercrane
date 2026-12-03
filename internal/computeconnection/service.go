// Package computeconnection owns the write-only credential boundary for
// tenant-scoped infrastructure accounts.
package computeconnection

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/secretcipher"
)

var connectionNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`)

type Store interface {
	CreateComputeConnection(context.Context, string, domain.ComputeConnection) (domain.ComputeConnection, error)
	ComputeConnectionForTenant(context.Context, string, string) (domain.ComputeConnection, error)
	ComputeConnectionsForTenant(context.Context, string) ([]domain.ComputeConnection, error)
	DeleteComputeConnectionForTenant(context.Context, string, string) error
}

type CredentialVerifier interface {
	VerifyCredential(context.Context, string) error
}

// AWSVerifier checks a workspace's AWS role from the control plane's own AWS
// identity without creating anything in the account.
type AWSVerifier interface {
	VerifyAWS(context.Context, provision.AWSAccess) (provision.AWSVerification, error)
}

type Service struct {
	Store        Store
	Cipher       secretcipher.Cipher
	KeyReference string
	Verifiers    map[string]CredentialVerifier
	// AWS verifies AWS connections. ExternalIDKey derives each workspace's
	// external ID; both are needed for AWS connections.
	AWS           AWSVerifier
	ExternalIDKey []byte
	Now           func() time.Time
}

type CreateRequest struct {
	Name       string `json:"name"`
	Provider   string `json:"provider"`
	Credential string `json:"credential,omitempty"`
	// AWS only: the role the InferCrane stack created, the region GPU servers
	// run in, and an optional subnet and security groups to launch into.
	RoleARN          string   `json:"role_arn,omitempty"`
	Region           string   `json:"region,omitempty"`
	SubnetIDs        []string `json:"subnet_ids,omitempty"`
	SecurityGroupIDs []string `json:"security_group_ids,omitempty"`
}

// ErrAWSUnavailable is returned when this control plane cannot connect AWS
// accounts: no credential storage, no AWS identity, or no external ID key.
var ErrAWSUnavailable = errors.New("this control plane cannot connect AWS accounts")

// ErrAWSNotVerified carries a verification that did not pass, so the caller
// can show which check failed.
type ErrAWSNotVerified struct{ Verification provision.AWSVerification }

func (e ErrAWSNotVerified) Error() string { return "the AWS role did not pass verification" }

// ExternalID is the workspace's AWS external ID. It is derived, not chosen:
// a workspace cannot name another workspace's ID, which is what stops one
// InferCrane customer from using a role another one created (the confused
// deputy). It is stable, so the stack can be launched before connecting.
func (s Service) ExternalID(tenant string) string {
	if tenant == "" || len(s.ExternalIDKey) < 32 {
		return ""
	}
	mac := hmac.New(sha256.New, s.ExternalIDKey)
	mac.Write([]byte("infercrane.aws-external-id.v1\x00" + tenant))
	return "infercrane-" + hex.EncodeToString(mac.Sum(nil))[:32]
}

// AWSReady says whether AWS connections can be created here.
func (s Service) AWSReady() bool {
	return s.Store != nil && s.KeyReference != "" && s.AWS != nil && len(s.ExternalIDKey) >= 32
}

func (s Service) awsAccess(tenant string, request CreateRequest) provision.AWSAccess {
	return provision.AWSAccess{
		RoleARN: strings.TrimSpace(request.RoleARN), ExternalID: s.ExternalID(tenant),
		Region: strings.TrimSpace(strings.ToLower(request.Region)), SubnetIDs: request.SubnetIDs, SecurityGroupIDs: request.SecurityGroupIDs,
	}
}

// CreateAWS verifies the role and stores the connection only when it passes.
// A failed verification returns ErrAWSNotVerified with every check.
func (s Service) CreateAWS(ctx context.Context, tenant string, request CreateRequest) (domain.ComputeConnection, provision.AWSVerification, error) {
	request.Name = strings.TrimSpace(strings.ToLower(request.Name))
	if tenant == "" || !connectionNamePattern.MatchString(request.Name) {
		return domain.ComputeConnection{}, provision.AWSVerification{}, errors.New("tenant and a valid connection name are required")
	}
	if request.Credential != "" {
		return domain.ComputeConnection{}, provision.AWSVerification{}, errors.New("an AWS connection takes a role ARN, never an access key")
	}
	if !s.AWSReady() {
		return domain.ComputeConnection{}, provision.AWSVerification{}, ErrAWSUnavailable
	}
	access := s.awsAccess(tenant, request)
	if err := access.Validate(); err != nil {
		return domain.ComputeConnection{}, provision.AWSVerification{}, err
	}
	verification, err := s.AWS.VerifyAWS(ctx, access)
	if err != nil {
		return domain.ComputeConnection{}, verification, fmt.Errorf("the AWS role could not be checked: %w", err)
	}
	if !verification.Verified {
		return domain.ComputeConnection{}, verification, ErrAWSNotVerified{Verification: verification}
	}
	plaintext, _ := json.Marshal(access)
	ciphertext, nonce, err := s.Cipher.Encrypt(plaintext, associatedData(tenant, "aws", request.Name))
	if err != nil {
		return domain.ComputeConnection{}, verification, errors.New("AWS connection encryption failed")
	}
	item, err := s.Store.CreateComputeConnection(ctx, tenant, domain.ComputeConnection{
		Name: request.Name, Provider: "aws", Adapter: "aws-ec2", Status: "verified",
		CredentialCiphertext: ciphertext, CredentialNonce: nonce,
		CredentialKeyReference: s.KeyReference, VerifiedAt: s.now(),
	})
	return item, verification, err
}

// VerifyAWS checks a stored AWS connection again: role, launch permission,
// quota, and GPU offerings, as they are now.
func (s Service) VerifyAWS(ctx context.Context, tenant, id string) (domain.ComputeConnection, provision.AWSVerification, error) {
	if s.AWS == nil {
		return domain.ComputeConnection{}, provision.AWSVerification{}, ErrAWSUnavailable
	}
	item, credential, err := s.Resolve(ctx, tenant, id, "aws")
	if err != nil {
		return item, provision.AWSVerification{}, err
	}
	access, err := DecodeAWSAccess(credential)
	if err != nil {
		return item, provision.AWSVerification{}, err
	}
	verification, err := s.AWS.VerifyAWS(ctx, access)
	return item, verification, err
}

// DecodeAWSAccess reads a stored AWS connection.
func DecodeAWSAccess(credential string) (provision.AWSAccess, error) {
	var access provision.AWSAccess
	if err := json.Unmarshal([]byte(credential), &access); err != nil || access.Validate() != nil {
		return provision.AWSAccess{}, errors.New("stored AWS connection is unreadable")
	}
	return access, nil
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s Service) Create(ctx context.Context, tenant string, request CreateRequest) (domain.ComputeConnection, error) {
	request.Name = strings.TrimSpace(strings.ToLower(request.Name))
	request.Provider = strings.TrimSpace(strings.ToLower(request.Provider))
	request.Credential = strings.TrimSpace(request.Credential)
	if tenant == "" || !connectionNamePattern.MatchString(request.Name) {
		return domain.ComputeConnection{}, errors.New("tenant and a valid connection name are required")
	}
	if len(request.Credential) < 16 || len(request.Credential) > 4096 {
		return domain.ComputeConnection{}, errors.New("provider credential length is invalid")
	}
	if request.Provider != "runpod" {
		return domain.ComputeConnection{}, errors.New("this provider connects with its own fields; a key connects only RunPod")
	}
	if request.RoleARN != "" || request.Region != "" || len(request.SubnetIDs) > 0 || len(request.SecurityGroupIDs) > 0 {
		return domain.ComputeConnection{}, errors.New("role, region, subnet, and security group fields are for AWS connections")
	}
	verifier := s.Verifiers[request.Provider]
	if verifier == nil {
		return domain.ComputeConnection{}, fmt.Errorf("provider %q does not support self-serve compute connections", request.Provider)
	}
	if s.Store == nil || s.KeyReference == "" {
		return domain.ComputeConnection{}, errors.New("compute credential storage is not configured")
	}
	if err := verifier.VerifyCredential(ctx, request.Credential); err != nil {
		return domain.ComputeConnection{}, fmt.Errorf("provider credential verification failed: %w", err)
	}
	ciphertext, nonce, err := s.Cipher.Encrypt([]byte(request.Credential), associatedData(tenant, request.Provider, request.Name))
	if err != nil {
		return domain.ComputeConnection{}, errors.New("provider credential encryption failed")
	}
	return s.Store.CreateComputeConnection(ctx, tenant, domain.ComputeConnection{
		Name: request.Name, Provider: request.Provider, Adapter: "runpod-pods", Status: "verified",
		CredentialCiphertext: ciphertext, CredentialNonce: nonce,
		CredentialKeyReference: s.KeyReference, VerifiedAt: s.now(),
	})
}

func (s Service) Resolve(ctx context.Context, tenant, id, provider string) (domain.ComputeConnection, string, error) {
	if s.Store == nil || tenant == "" || id == "" || provider == "" {
		return domain.ComputeConnection{}, "", errors.New("compute connection identity is required")
	}
	item, err := s.Store.ComputeConnectionForTenant(ctx, tenant, id)
	if err != nil {
		return domain.ComputeConnection{}, "", err
	}
	if item.Status != "verified" || item.Provider != provider {
		return domain.ComputeConnection{}, "", errors.New("compute connection does not match the requested provider")
	}
	if item.CredentialKeyReference != s.KeyReference {
		return domain.ComputeConnection{}, "", errors.New("compute connection uses an unavailable encryption key")
	}
	plaintext, err := s.Cipher.Decrypt(item.CredentialCiphertext, item.CredentialNonce, associatedData(item.TenantID, item.Provider, item.Name))
	if err != nil {
		return domain.ComputeConnection{}, "", errors.New("compute credential decryption failed")
	}
	return item, string(plaintext), nil
}

func (s Service) Get(ctx context.Context, tenant, id string) (domain.ComputeConnection, error) {
	if s.Store == nil || tenant == "" || id == "" {
		return domain.ComputeConnection{}, errors.New("compute connection identity is required")
	}
	return s.Store.ComputeConnectionForTenant(ctx, tenant, id)
}

func (s Service) List(ctx context.Context, tenant string) ([]domain.ComputeConnection, error) {
	if s.Store == nil || tenant == "" {
		return nil, errors.New("tenant is required")
	}
	items, err := s.Store.ComputeConnectionsForTenant(ctx, tenant)
	if items == nil && err == nil {
		items = make([]domain.ComputeConnection, 0)
	}
	return items, err
}

func (s Service) Delete(ctx context.Context, tenant, id string) error {
	if s.Store == nil || tenant == "" || id == "" {
		return errors.New("compute connection identity is required")
	}
	return s.Store.DeleteComputeConnectionForTenant(ctx, tenant, id)
}

func associatedData(tenant, provider, name string) []byte {
	return []byte("infercrane.compute-credential.v1\x00" + tenant + "\x00" + provider + "\x00" + name)
}
