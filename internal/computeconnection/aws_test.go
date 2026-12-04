package computeconnection

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/secretcipher"
)

type awsVerifier struct {
	mu       sync.Mutex
	verified bool
	seen     []provision.AWSAccess
}

func (v *awsVerifier) VerifyAWS(_ context.Context, access provision.AWSAccess) (provision.AWSVerification, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.seen = append(v.seen, access)
	return provision.AWSVerification{Verified: v.verified, Region: access.Region, Checks: []provision.AWSCheck{{Name: "assume_role", State: map[bool]string{true: "passed", false: "failed"}[v.verified]}}}, nil
}

func awsService(t *testing.T, verifier AWSVerifier) (Service, *memoryStore) {
	t.Helper()
	cipher, err := secretcipher.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryStore{}
	return Service{Store: store, Cipher: cipher, KeyReference: "key-v1", AWS: verifier, ExternalIDKey: []byte("0123456789abcdef0123456789abcdef")}, store
}

const testRoleARN = "arn:aws:iam::123456789012:role/InferCrane-Connection-InferCraneRole-ABC"

func TestExternalIDIsDerivedPerWorkspaceAndNeverChosen(t *testing.T) {
	service, _ := awsService(t, &awsVerifier{verified: true})
	first, again, other := service.ExternalID("tenant-1"), service.ExternalID("tenant-1"), service.ExternalID("tenant-2")
	if first == "" || first != again || first == other || !strings.HasPrefix(first, "infercrane-") || len(first) != len("infercrane-")+32 {
		t.Fatalf("first=%q again=%q other=%q", first, again, other)
	}
	service.ExternalIDKey = []byte("short")
	if service.ExternalID("tenant-1") != "" || service.AWSReady() {
		t.Fatal("a short key must not derive external IDs")
	}
}

func TestCreateAWSVerifiesThenStoresTheRoleEncrypted(t *testing.T) {
	verifier := &awsVerifier{verified: true}
	service, store := awsService(t, verifier)
	item, verification, err := service.CreateAWS(context.Background(), "tenant-1", CreateRequest{Name: "Prod-AWS", Provider: "aws", RoleARN: testRoleARN, Region: "US-EAST-1", SubnetIDs: []string{"subnet-0123abcd"}, SecurityGroupIDs: []string{"sg-0123abcd"}})
	if err != nil {
		t.Fatal(err)
	}
	if !verification.Verified || item.Provider != "aws" || item.Adapter != "aws-ec2" || item.Name != "prod-aws" || item.Status != "verified" {
		t.Fatalf("item=%#v verification=%#v", item, verification)
	}
	if len(verifier.seen) != 1 || verifier.seen[0].ExternalID != service.ExternalID("tenant-1") || verifier.seen[0].Region != "us-east-1" {
		t.Fatalf("verified %#v", verifier.seen)
	}
	if strings.Contains(string(store.item.CredentialCiphertext), "InferCrane") {
		t.Fatal("the role is stored in the clear")
	}
	_, credential, err := service.Resolve(context.Background(), "tenant-1", item.ID, "aws")
	if err != nil {
		t.Fatal(err)
	}
	access, err := DecodeAWSAccess(credential)
	if err != nil || access.RoleARN != testRoleARN || access.SubnetIDs[0] != "subnet-0123abcd" || access.ExternalID != service.ExternalID("tenant-1") {
		t.Fatalf("access=%#v err=%v", access, err)
	}
	_, again, err := service.VerifyAWS(context.Background(), "tenant-1", item.ID)
	if err != nil || !again.Verified || len(verifier.seen) != 2 {
		t.Fatalf("again=%#v err=%v", again, err)
	}
	if _, _, err := service.VerifyAWS(context.Background(), "tenant-2", item.ID); err == nil {
		t.Fatal("another workspace re-verified this connection")
	}
}

func TestCreateAWSRefusesKeysUnverifiedRolesAndMissingSetup(t *testing.T) {
	service, store := awsService(t, &awsVerifier{verified: false})
	_, verification, err := service.CreateAWS(context.Background(), "tenant-1", CreateRequest{Name: "aws", Provider: "aws", RoleARN: testRoleARN, Region: "us-east-1"})
	var notVerified ErrAWSNotVerified
	if !errors.As(err, &notVerified) || verification.Verified || len(notVerified.Verification.Checks) != 1 || store.item.ID != "" {
		t.Fatalf("err=%v stored=%#v", err, store.item)
	}
	service, _ = awsService(t, &awsVerifier{verified: true})
	if _, _, err := service.CreateAWS(context.Background(), "tenant-1", CreateRequest{Name: "aws", Provider: "aws", RoleARN: testRoleARN, Region: "us-east-1", Credential: "AKIAEXAMPLEEXAMPLE"}); err == nil || !strings.Contains(err.Error(), "never an access key") {
		t.Fatalf("an access key was accepted: %v", err)
	}
	if _, _, err := service.CreateAWS(context.Background(), "tenant-1", CreateRequest{Name: "aws", Provider: "aws", RoleARN: "not-an-arn", Region: "us-east-1"}); err == nil {
		t.Fatal("an invalid ARN was accepted")
	}
	service.AWS = nil
	if _, _, err := service.CreateAWS(context.Background(), "tenant-1", CreateRequest{Name: "aws", Provider: "aws", RoleARN: testRoleARN, Region: "us-east-1"}); !errors.Is(err, ErrAWSUnavailable) {
		t.Fatalf("err=%v", err)
	}
	if _, err := service.Create(context.Background(), "tenant-1", CreateRequest{Name: "pod", Provider: "runpod", Credential: "runpod-secret-token", RoleARN: testRoleARN}); err == nil {
		t.Fatal("a RunPod connection accepted AWS fields")
	}
}
