package priceingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/provideridentity"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestRunPodFeedUsesExactSecureCloudProviderPrice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "gpuCount: 1, secureCloud: true") {
			t.Fatalf("price query did not match the secure launch lane: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"gpuTypes":[{"id":"NVIDIA L40S","displayName":"L40S","lowestPrice":{"uninterruptablePrice":0.74}},{"id":"NVIDIA H100","displayName":"H100","lowestPrice":{"uninterruptablePrice":1.99}}]}}`))
	}))
	defer server.Close()
	now := time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC)
	catalog := pricing.NewDynamicCatalog(nil)
	feed := RunPodFeed{BaseURL: server.URL, Client: server.Client(), ValidFor: 2 * time.Minute, Now: func() time.Time { return now }}
	if err := feed.Refresh(context.Background(), catalog); err != nil {
		t.Fatal(err)
	}
	l40s, err := catalog.Estimate(context.Background(), pricing.Request{Cloud: "runpod", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1})
	if err != nil || l40s.Hourly != 0.74 || l40s.ObservedAt != now {
		t.Fatalf("unexpected live L40S offer: %#v err=%v", l40s, err)
	}
	if !l40s.ScalesLinearlyByReplica {
		t.Fatal("reviewed per-pod RunPod price was not marked replica-scalable")
	}
	h100, err := catalog.Estimate(context.Background(), pricing.Request{Cloud: "runpod", Region: "global", GPU: "NVIDIA H100", GPUCount: 1, Replicas: 1})
	if err != nil || h100.Hourly != 1.99 {
		t.Fatalf("unexpected H100 offer: %#v err=%v", h100, err)
	}
}

func TestRunPodFeedPricesAMDGPUsUnderTheirExactIDAndOnlyWhenOffered(t *testing.T) {
	// The shape RunPod returned on 2026-11-17: the MI300X listed with no
	// current secure-cloud offer, and an MI350X offer for this test.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"gpuTypes":[{"id":"AMD Instinct MI300X OAM","displayName":"MI300X","lowestPrice":{"uninterruptablePrice":null}},{"id":"AMD Instinct MI350 OAM","displayName":"MI350X","lowestPrice":{"uninterruptablePrice":5.49}},{"id":"NVIDIA L40S","displayName":"L40S","lowestPrice":{"uninterruptablePrice":0.74}}]}}`))
	}))
	defer server.Close()
	catalog := pricing.NewDynamicCatalog(nil)
	if err := (RunPodFeed{BaseURL: server.URL, Client: server.Client()}).Refresh(context.Background(), catalog); err != nil {
		t.Fatal(err)
	}
	mi350, err := catalog.Estimate(context.Background(), pricing.Request{Cloud: "runpod", Region: "global", GPU: provideridentity.GPUTypeID("runpod", "MI350X"), GPUCount: 1, Replicas: 1})
	if err != nil || mi350.Hourly != 5.49 || mi350.Authority != pricing.PriceAuthorityProviderAPI {
		t.Fatalf("MI350X offer=%#v err=%v", mi350, err)
	}
	// No current offer stays unknown: it is never filled from a list price.
	if mi300x, err := catalog.Estimate(context.Background(), pricing.Request{Cloud: "runpod", Region: "global", GPU: provideridentity.GPUTypeID("runpod", "MI300X"), GPUCount: 1, Replicas: 1}); err == nil {
		t.Fatalf("MI300X without an offer was priced: %#v", mi300x)
	}
}

func TestRunPodFeedDoesNotReplaceLastGoodSnapshotOnFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	catalog := pricing.NewDynamicCatalog(nil)
	key := pricing.Request{Cloud: "runpod", Region: "global", GPU: "L40S", GPUCount: 1, Replicas: 1}
	catalog.ReplaceProvider("runpod", map[pricing.Request]pricing.Estimate{key: {Hourly: 1, Currency: "USD", Source: "last-good", ObservedAt: time.Now(), StaleAfter: time.Minute}})
	if err := (RunPodFeed{BaseURL: server.URL, Client: server.Client()}).Refresh(context.Background(), catalog); err == nil {
		t.Fatal("expected provider transport error")
	}
	offer, err := catalog.Estimate(context.Background(), key)
	if err != nil || offer.Source != "last-good" {
		t.Fatalf("last good snapshot was lost: %#v err=%v", offer, err)
	}
}

func TestRunPodFeedNeverSendsCredentialToCustomEndpoint(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("untrusted endpoint must not receive a request")
	}))
	defer server.Close()
	err := (RunPodFeed{APIKey: "secret", BaseURL: server.URL, Client: server.Client()}).Refresh(context.Background(), pricing.NewDynamicCatalog(nil))
	if err == nil || !strings.Contains(err.Error(), "untrusted endpoint") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe credential-host result: %v", err)
	}
}

func TestRunPodFeedRevalidatesCredentialAgainstTrustedProviderEndpoint(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Scheme != "https" || request.URL.Host != "api.runpod.io" || request.URL.Path != "/graphql" || request.URL.Query().Get("api_key") != "tenant-secret" || request.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected provider request destination or authentication")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(`{"data":{"gpuTypes":[{"id":"NVIDIA L40S","lowestPrice":{"uninterruptablePrice":0.74}}]}}`))}, nil
	})}
	catalog := pricing.NewDynamicCatalog(nil)
	if err := (RunPodFeed{APIKey: "tenant-secret", Client: client}).Refresh(t.Context(), catalog); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("expected one credential revalidation request, got %d", requests)
	}
}

func TestRunPodFeedFallsBackToBearerOnlyAfterOfficialHostRejectsQueryAuthentication(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Scheme != "https" || request.URL.Host != "api.runpod.io" || request.URL.Path != "/graphql" {
			t.Fatalf("unexpected provider destination: %s", request.URL)
		}
		if requests == 1 {
			if request.URL.Query().Get("api_key") != "tenant-secret" || request.Header.Get("Authorization") != "" {
				t.Fatal("first request did not use documented query authentication")
			}
			return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("forbidden tenant-secret"))}, nil
		}
		if request.URL.Query().Get("api_key") != "" || request.Header.Get("Authorization") != "Bearer tenant-secret" {
			t.Fatal("fallback request did not use isolated Bearer authentication")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":{"gpuTypes":[{"id":"NVIDIA L40S","lowestPrice":{"uninterruptablePrice":1.09}}]}}`))}, nil
	})}
	catalog := pricing.NewDynamicCatalog(nil)
	if err := (RunPodFeed{APIKey: "tenant-secret", Client: client}).Refresh(t.Context(), catalog); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("expected query auth plus one Bearer retry, got %d requests", requests)
	}
}

func TestRunPodFeedRejectsInvalidCredentialWithoutLeakingIt(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(`forbidden tenant-secret`))}, nil
	})}
	err := (RunPodFeed{APIKey: "tenant-secret", Client: client}).Refresh(t.Context(), pricing.NewDynamicCatalog(nil))
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "tenant-secret") {
		t.Fatalf("invalid credential result was not safe: %v", err)
	}
	if !errors.Is(err, pricing.ErrCredentialRejected) {
		t.Fatalf("a refused key must be told apart from an outage: %v", err)
	}
}

func TestRunPodFeedTellsARefusedQueryFromAnOutageAndNotesThePublicList(t *testing.T) {
	rejected := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(`{"errors":[{"message":"not allowed"}]}`))}, nil
	})}
	err := (RunPodFeed{APIKey: "tenant-secret", Client: rejected}).Refresh(t.Context(), pricing.NewDynamicCatalog(nil))
	if !errors.Is(err, pricing.ErrCredentialRejected) {
		t.Fatalf("a query refused for a key: %v", err)
	}
	outage := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(`bad gateway`))}, nil
	})}
	if err = (RunPodFeed{APIKey: "tenant-secret", Client: outage}).Refresh(t.Context(), pricing.NewDynamicCatalog(nil)); err == nil || errors.Is(err, pricing.ErrCredentialRejected) {
		t.Fatalf("an outage is not a refused key: %v", err)
	}
	priced := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(`{"data":{"gpuTypes":[{"id":"NVIDIA L40S","lowestPrice":{"uninterruptablePrice":1.09}}]}}`))}, nil
	})}
	catalog := pricing.NewDynamicCatalog(nil)
	if err = (RunPodFeed{Client: priced, SourceNote: "public-list-price"}).Refresh(t.Context(), catalog); err != nil {
		t.Fatal(err)
	}
	estimate, err := catalog.Estimate(t.Context(), pricing.Request{Cloud: "runpod", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1})
	if err != nil || estimate.Hourly != 1.09 || !strings.HasSuffix(estimate.Source, ";public-list-price") {
		t.Fatalf("public list price estimate=%+v err=%v", estimate, err)
	}
}

func TestProviderFeedJitterStaysWithinTenPercent(t *testing.T) {
	for range 100 {
		got := jittered(time.Minute)
		if got < 54*time.Second || got >= 66*time.Second {
			t.Fatalf("jitter outside expected range: %s", got)
		}
	}
}
