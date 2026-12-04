package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapiproduct"
	"github.com/infercrane/infercrane/internal/modelapiqualification"
	"github.com/infercrane/infercrane/internal/modelapirouting"
	"github.com/infercrane/infercrane/internal/modelapisupply"
	"github.com/infercrane/infercrane/internal/modelapitarget"
	"github.com/infercrane/infercrane/internal/reconcile"
	"github.com/infercrane/infercrane/internal/supplieradapter"
)

func TestSupplierRateForOfferPinsExactImmutableCost(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	input, cached, output := int64(150_000), int64(20_000), int64(600_000)
	offer := modelapisupply.Offer{
		ID: "offer-1", Version: 7, TupleKey: "tuple-1", Supplier: "runpod", SupplierModelID: "org/model",
		CostRate: modelapisupply.CostRate{
			Currency: "USD", InputMicrousdPerMTok: &input, CachedInputMicrousdPerMTok: &cached,
			OutputMicrousdPerMTok: &output, Provenance: "invoice-contract-1",
			ValidFrom: now, ValidUntil: now.Add(time.Hour),
		},
	}
	rate, err := supplierRateForOffer(offer)
	if err != nil {
		t.Fatal(err)
	}
	if rate.ID != "offer-1/supplier-cost" || rate.Version != offer.Version || rate.OfferID != offer.ID ||
		rate.TupleKey != offer.TupleKey || !rate.HasCachedInputRate || rate.CachedInputMicrousdPerMillion != cached || rate.Digest == "" {
		t.Fatalf("supplier rate=%+v", rate)
	}
	offer.CostRate.OutputMicrousdPerMTok = nil
	if _, err = supplierRateForOffer(offer); err == nil {
		t.Fatal("incomplete supplier cost was accepted")
	}
}

func TestModelAPISettlementPersistsPinnedSupplierCOGS(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "-")
	operator, customer := "cogs-operator-"+suffix, "cogs-customer-"+suffix
	for _, tenant := range []string{operator, customer} {
		if err := s.CreateTenant(ctx, tenant, tenant); err != nil {
			t.Fatal(err)
		}
	}
	secret, err := s.CreateSecretReference(ctx, operator, "cogs-secret-"+suffix, "env", "RUNPOD_API_KEY")
	if err != nil {
		t.Fatal(err)
	}

	product, err := s.ManagedModelAPIProduct(ctx, "glm-5.2")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	validUntil := now.Add(time.Hour)
	product.ID, product.DisplayName = "cogs-model-"+suffix, "COGS model"
	product.Availability = modelapiproduct.AvailabilityCatalogOnly
	for index := range product.Capabilities {
		if product.Capabilities[index].Name == "chat-completions" || product.Capabilities[index].Name == "streaming" {
			product.Capabilities[index].State = modelapiproduct.ClaimQualified
			product.Capabilities[index].EvidenceID = "capability-" + product.Capabilities[index].Name + "-" + suffix
			product.Capabilities[index].EvidenceUntil = &validUntil
		}
	}
	if product, err = s.SaveManagedModelAPIProduct(ctx, product); err != nil {
		t.Fatal(err)
	}

	target, err := s.AddTargetForTenant(ctx, operator, domain.Target{
		Name: "cogs-target-" + suffix, URL: "http://cogs-" + suffix + ":8000",
		Provider: "existing", Runtime: "vllm", UpstreamModel: product.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeploymentForTenant(ctx, operator, domain.Deployment{Name: "cogs-deployment-" + suffix, Model: product.ID}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	var servingPlanID string
	if err = s.QueryRowContext(ctx, `SELECT active_serving_plan_id FROM endpoints WHERE tenant_id=? AND id=?`, operator, deployment.ID+"-endpoint").Scan(&servingPlanID); err != nil {
		t.Fatal(err)
	}

	rate, err := modelapiproduct.NewRetailRate(modelapiproduct.RetailRateDraft{
		ID: product.ID + "-rate", ProductID: product.ID, Version: 1,
		InputMicrousdPerMillion: 200_000, OutputMicrousdPerMillion: 600_000,
		PublishedAt: now.Add(-4 * time.Hour), ValidFrom: now.Add(-3 * time.Hour), ValidUntil: validUntil,
		PublicProvenance: "integration retail rate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rate, err = s.PublishModelAPIRetailRate(ctx, rate); err != nil {
		t.Fatal(err)
	}

	inputCost, cachedCost, outputCost := int64(100_000), int64(20_000), int64(300_000)
	offer := modelapisupply.Offer{
		ID: "cogs-offer-" + suffix, Version: 1, OperatorTenantID: operator, ProductID: product.ID,
		Supplier: supplieradapter.RunPodSupplier, Adapter: supplieradapter.RunPodVLLMAdapterName,
		SupplierModelID: "org/cogs-model", Protocol: "openai", TupleKey: "sha256:" + strings.Repeat("c", 64),
		Region: "global", CredentialReference: secret.ID, State: modelapisupply.OfferActive,
		Capabilities: []string{"chat-completions", "streaming"}, Access: "ready", Availability: "available", Health: "healthy", ObservedAt: now,
		CostRate: modelapisupply.CostRate{
			Currency: "USD", InputMicrousdPerMTok: &inputCost, CachedInputMicrousdPerMTok: &cachedCost,
			OutputMicrousdPerMTok: &outputCost, Provenance: "integration supplier contract",
			ValidFrom: now.Add(-3 * time.Hour), ValidUntil: validUntil,
		},
		Commercial: modelapisupply.CommercialAuthorization{State: modelapisupply.CommercialReady, TermsRef: "contract://runpod-test", ValidUntil: validUntil},
	}
	if _, err = s.PublishModelAPISupplierOffer(ctx, operator, offer); err != nil {
		t.Fatal(err)
	}
	endpointReference := offer.Supplier + "/" + offer.Adapter
	endpoint := "https://api.runpod.ai/v2/cogs-endpoint/openai"
	endpointDigest, err := modelapitarget.EndpointConfigDigest(endpointReference, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := modelapitarget.NewBinding(modelapitarget.Draft{
		ID: "cogs-binding-" + suffix, OperatorTenantID: operator, ProductID: product.ID,
		Kind: modelapitarget.KindServerlessGPU, OfferID: offer.ID, OfferVersion: offer.Version,
		Adapter: offer.Adapter, SupplierModelID: offer.SupplierModelID, EndpointReference: endpointReference,
		EndpointConfigDigest: endpointDigest, Region: offer.Region, CreatedAt: now.Add(-4 * time.Hour),
		ValidFrom: now.Add(-3 * time.Hour), ValidUntil: validUntil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if binding, err = s.PublishModelAPITargetBinding(ctx, operator, binding); err != nil {
		t.Fatal(err)
	}

	measurement, err := modelapiqualification.Measure(modelapiqualification.Target{
		TupleKey: offer.TupleKey, Supplier: offer.Supplier, Adapter: offer.Adapter, SupplierModelID: offer.SupplierModelID,
		Operation: "chat-completions", Protocol: offer.Protocol, Region: offer.Region, Capabilities: offer.Capabilities,
	}, []modelapiqualification.Sample{{
		RequestID: "cogs-qualification", StartedAt: now.Add(-3 * time.Second), FirstTokenAt: now.Add(-2 * time.Second),
		CompletedAt: now.Add(-time.Second), InputTokens: 1_000, OutputTokens: 500,
	}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := s.PublishMeasuredModelAPISupplyQualification(ctx, operator, offer.ID, offer.Version, "cogs-qualification-"+suffix, "buffered and streaming", "artifact://cogs-test", measurement)
	if err != nil {
		t.Fatal(err)
	}
	planDraft := SupplyPlanDraft{
		ID: "cogs-plan-" + suffix, OperatorTenantID: operator, ProductID: product.ID,
		Request: modelapisupply.Request{
			ModelID: product.ID, Protocol: offer.Protocol, Capabilities: offer.Capabilities, Region: offer.Region,
			InputTokens: 1_000, OutputTokens: 500, MinimumGrossMarginBPS: modelapisupply.MinimumSafeGrossMarginBPS,
			MaximumObservationAge: time.Hour, MaximumEvidenceAge: time.Hour, MinimumEvidenceSamples: 1,
			MaximumFallbacks: 0, At: now,
		},
		Candidates: []SupplyCandidateReference{{
			CandidateID: "cogs-candidate-" + suffix, OfferID: offer.ID, OfferVersion: offer.Version,
			QualificationID: evidence.ID, RetailRateVersion: rate.Version, TrafficWeightBPS: 10_000,
		}},
	}
	plan, err := s.CompileAndPublishModelAPISupplyPlan(ctx, planDraft)
	if err != nil || plan.Primary == nil {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	publication := modelapiproduct.OperatorPublication{
		SchemaVersion: modelapiproduct.OperatorProjectionSchemaVersion,
		ProductID:     product.ID, OperatorWorkspaceID: operator, ServingPlanID: servingPlanID, SupplyPlanID: planDraft.ID,
		Qualification: modelapiproduct.RouteQualification{State: modelapiproduct.QualificationQualified, EvidenceID: evidence.ID, EvidenceUntil: &validUntil},
		RetailRate:    &rate,
	}
	if _, err = s.SaveModelAPIOperatorPublication(ctx, operator, publication); err != nil {
		t.Fatal(err)
	}
	product.Availability = modelapiproduct.AvailabilityAvailable
	if _, err = s.SaveManagedModelAPIProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	maxRequest := int64(10_000)
	entitlement := modelapiproduct.ProductEntitlement{
		SchemaVersion:       modelapiproduct.EntitlementSchemaVersion,
		CustomerWorkspaceID: customer, ProductID: product.ID, OperatorWorkspaceID: operator,
		ServingPlanID: servingPlanID, RetailRateID: rate.ID, RetailRateVersion: rate.Version,
		State: modelapiproduct.EntitlementActive, Limits: modelapiproduct.CustomerLimits{MaxRequestMicrousd: &maxRequest},
		ValidFrom: now.Add(-3 * time.Hour),
	}
	if entitlement, err = s.SaveModelAPIProductEntitlement(ctx, customer, entitlement); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreditManagedWallet(ctx, customer, "cogs-credit-"+suffix, "integration credit", 100_000); err != nil {
		t.Fatal(err)
	}

	reservation, err := s.ReserveModelAPIUsage(ctx, modelapirouting.ReservationRequest{
		ID: "cogs-reservation-" + suffix, RequestID: "cogs-request-" + suffix, TenantID: customer, ProductID: product.ID,
		EntitlementID: entitlement.ID, OperatorTenantID: operator, ServingPlanID: servingPlanID,
		SupplyPlanID: planDraft.ID, CandidateID: plan.Primary.CandidateID, OfferID: offer.ID, OfferVersion: offer.Version,
		Supplier: offer.Supplier, SupplierModelID: offer.SupplierModelID, TargetBindingID: binding.ID, TargetBindingDigest: binding.ContractDigest,
		RetailRate: modelapirouting.RetailRate{
			ID: rate.ID, ProductID: rate.ProductID, Version: rate.Version, ContractDigest: rate.ContractDigest,
			InputMicrousdPerMillion: rate.InputMicrousdPerMillion, OutputMicrousdPerMillion: rate.OutputMicrousdPerMillion,
			ValidFrom: rate.ValidFrom, ValidUntil: rate.ValidUntil,
		},
		MaxRequestMicrousd: maxRequest, CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if reservation.RequestID != "cogs-request-"+suffix || reservation.SupplierRateDigest == "" || reservation.TargetBindingDigest != binding.ContractDigest {
		t.Fatalf("reservation did not pin supplier and target contracts: %+v", reservation)
	}
	if err = s.MarkModelAPIUsageTransmitted(ctx, customer, reservation.ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	inputTokens, cachedTokens, outputTokens := 1_000, 400, 500
	settled, err := s.SettleModelAPIUsage(ctx, customer, reservation.ID, modelapirouting.Usage{
		StatusCode: 200, InputTokens: &inputTokens, CachedInputTokens: &cachedTokens, OutputTokens: &outputTokens,
	})
	if err != nil || settled.State != "settled" {
		t.Fatalf("settled=%+v err=%v", settled, err)
	}
	cogs, err := s.ModelAPISupplierCOGS(ctx, operator, reservation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cogs.SupplierRateDigest != reservation.SupplierRateDigest || cogs.CachedInputTokens != int64(cachedTokens) ||
		cogs.SupplierCOGSMicrousd <= 0 || cogs.RetailMicrousd != settled.ActualMicrousd || !cogs.GrossMarginDefined {
		t.Fatalf("supplier COGS does not reconcile the settled reservation: %+v", cogs)
	}
	if _, err = s.ModelAPISupplierCOGS(ctx, customer, reservation.ID); err == nil {
		t.Fatal("customer tenant read private supplier COGS")
	}

	// The customer billing ledger shows the hosted settlement next to the
	// credit, so the listed entries add up to the wallet balance.
	ledger, err := s.ManagedWalletLedger(ctx, customer, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger) != 2 || ledger[0].Kind != "settlement" || ledger[0].ReservationID != reservation.ID ||
		ledger[0].SpendReservationID != "" || ledger[0].AmountMicrousd != -settled.ActualMicrousd || ledger[0].TenantID != customer ||
		ledger[1].Kind != "credit" {
		t.Fatalf("customer ledger does not list the hosted settlement: %+v", ledger)
	}
	// Request inspection finds the call by the gateway request ID, for this
	// tenant only.
	hostedRequest, err := s.HostedModelAPIRequestForTenant(ctx, customer, "cogs-request-"+suffix)
	if err != nil || hostedRequest.State != "settled" || hostedRequest.Model != product.ID || hostedRequest.ChargedMicrousd == nil ||
		*hostedRequest.ChargedMicrousd != settled.ActualMicrousd || hostedRequest.InputTokens == nil || *hostedRequest.InputTokens != inputTokens ||
		hostedRequest.TransmittedAt == nil {
		t.Fatalf("hosted request=%+v err=%v", hostedRequest, err)
	}
	if _, err = s.HostedModelAPIRequestForTenant(ctx, operator, "cogs-request-"+suffix); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant found the hosted request: %v", err)
	}
	ledgerWallet, err := s.ManagedWallet(ctx, customer)
	if err != nil {
		t.Fatal(err)
	}
	if sum := ledger[0].AmountMicrousd + ledger[1].AmountMicrousd; sum != ledgerWallet.BalanceMicrousd {
		t.Fatalf("ledger sum %d does not equal wallet balance %d", sum, ledgerWallet.BalanceMicrousd)
	}

	walletBefore, err := s.ManagedWallet(ctx, customer)
	if err != nil {
		t.Fatal(err)
	}
	reserveAmbiguous := func(label string) modelapirouting.Reservation {
		t.Helper()
		row, reserveErr := s.ReserveModelAPIUsage(ctx, modelapirouting.ReservationRequest{
			ID: "cogs-reconcile-" + label + "-" + suffix, RequestID: "request-reconcile-" + label + "-" + suffix,
			TenantID: customer, ProductID: product.ID, EntitlementID: entitlement.ID, OperatorTenantID: operator,
			ServingPlanID: servingPlanID, SupplyPlanID: planDraft.ID, CandidateID: plan.Primary.CandidateID,
			OfferID: offer.ID, OfferVersion: offer.Version, Supplier: offer.Supplier, SupplierModelID: offer.SupplierModelID,
			TargetBindingID: binding.ID, TargetBindingDigest: binding.ContractDigest,
			RetailRate: modelapirouting.RetailRate{
				ID: rate.ID, ProductID: rate.ProductID, Version: rate.Version, ContractDigest: rate.ContractDigest,
				InputMicrousdPerMillion: rate.InputMicrousdPerMillion, OutputMicrousdPerMillion: rate.OutputMicrousdPerMillion,
				ValidFrom: rate.ValidFrom, ValidUntil: rate.ValidUntil,
			},
			MaxRequestMicrousd: maxRequest, CreatedAt: now.Add(10 * time.Second),
		})
		if reserveErr != nil {
			t.Fatal(reserveErr)
		}
		if transmitErr := s.MarkModelAPIUsageTransmitted(ctx, customer, row.ID, now.Add(11*time.Second)); transmitErr != nil {
			t.Fatal(transmitErr)
		}
		row, reserveErr = s.SettleModelAPIUsage(ctx, customer, row.ID, modelapirouting.Usage{})
		if reserveErr != nil || row.State != "pending_reconciliation" {
			t.Fatalf("ambiguous reservation=%+v err=%v", row, reserveErr)
		}
		return row
	}
	usageReservation := reserveAmbiguous("usage")
	noChargeReservation := reserveAmbiguous("no-charge")
	reconciledInput, reconciledCached, reconciledOutput := 1_000, 200, 500
	usageEvidence := modelapirouting.ReconciliationEvidence{
		ReservationID: usageReservation.ID, TenantID: customer, SupplierRequestID: "supplier-usage-" + suffix,
		Outcome: modelapirouting.ReconciliationUsage, Authority: modelapirouting.EvidenceOperatorVerified,
		Reference: "invoice://usage/" + suffix, InputTokens: &reconciledInput, CachedInputTokens: &reconciledCached,
		OutputTokens: &reconciledOutput, ObservedAt: now.Add(12 * time.Second),
	}
	if _, created, evidenceErr := s.RecordOperatorModelAPIUsageReconciliationEvidence(ctx, operator, "billing-operator", usageEvidence); evidenceErr != nil || !created {
		t.Fatalf("record usage evidence created=%t err=%v", created, evidenceErr)
	}
	noChargeEvidence := modelapirouting.ReconciliationEvidence{
		ReservationID: noChargeReservation.ID, TenantID: customer, SupplierRequestID: "supplier-free-" + suffix,
		Outcome: modelapirouting.ReconciliationNoCharge, Authority: modelapirouting.EvidenceOperatorVerified,
		Reference: "invoice://no-charge/" + suffix, ObservedAt: now.Add(12 * time.Second),
	}
	if _, created, evidenceErr := s.RecordOperatorModelAPIUsageReconciliationEvidence(ctx, operator, "billing-operator", noChargeEvidence); evidenceErr != nil || !created {
		t.Fatalf("record no-charge evidence created=%t err=%v", created, evidenceErr)
	}

	// Open a new Store and reconciler to prove the outcome survives process
	// restart and depends only on durable supplier evidence.
	restarted, err := Open(ctx, os.Getenv("INFERCRANE_TEST_DATABASE_URL"), Options{MaxOpenConns: 4, MaxIdleConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	registry, err := reconcile.NewSupplierUsageResolverRegistry(reconcile.StoredSupplierUsageResolver{Supplier: supplieradapter.RunPodSupplier, Source: restarted})
	if err != nil {
		t.Fatal(err)
	}
	usageReconciler := reconcile.ModelAPIUsageReconciler{Store: restarted, Resolver: registry, Limit: 10}
	if err = usageReconciler.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if err = usageReconciler.Once(ctx); err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	reconciledUsage, err := restarted.ModelAPIUsageReservation(ctx, customer, usageReservation.ID)
	if err != nil || reconciledUsage.State != "settled" || reconciledUsage.InputTokens == nil || *reconciledUsage.InputTokens != reconciledInput {
		t.Fatalf("reconciled usage=%+v err=%v", reconciledUsage, err)
	}
	reconciledNoCharge, err := restarted.ModelAPIUsageReservation(ctx, customer, noChargeReservation.ID)
	if err != nil || reconciledNoCharge.State != "released" || !strings.Contains(reconciledNoCharge.Resolution, "operator_verified") {
		t.Fatalf("reconciled no-charge=%+v err=%v", reconciledNoCharge, err)
	}
	walletAfter, err := restarted.ManagedWallet(ctx, customer)
	if err != nil || walletAfter.ReservedMicrousd != 0 || walletAfter.BalanceMicrousd != walletBefore.BalanceMicrousd-reconciledUsage.ActualMicrousd {
		t.Fatalf("wallet before=%+v after=%+v reconciled usage=%+v err=%v", walletBefore, walletAfter, reconciledUsage, err)
	}

	// Holds left open: two from September in pending_reconciliation, one
	// reserved row a crash left before transmission, and two recent holds.
	// Settlement checks the supplier rate at reservation time, so the hold
	// the operator settles is backdated only inside this fixture's rate
	// window.
	holdsBefore, err := restarted.ManagedWallet(ctx, customer)
	if err != nil {
		t.Fatal(err)
	}
	september := now.Add(-67 * 24 * time.Hour)
	backdate := func(id string, created time.Time, transmitted bool) {
		t.Helper()
		var execErr error
		if transmitted {
			_, execErr = s.ExecContext(ctx, `UPDATE model_api_usage_reservations SET created_at=?,transmitted_at=?,updated_at=? WHERE customer_tenant_id=? AND id=?`, created, created.Add(time.Second), created.Add(2*time.Second), customer, id)
		} else {
			_, execErr = s.ExecContext(ctx, `UPDATE model_api_usage_reservations SET created_at=?,updated_at=? WHERE customer_tenant_id=? AND id=?`, created, created, customer, id)
		}
		if execErr != nil {
			t.Fatal(execErr)
		}
	}
	releaseHold := reserveAmbiguous("hold-release")
	settleHold := reserveAmbiguous("hold-settle")
	expireHold := reserveAmbiguous("hold-expire")
	recentHold := reserveAmbiguous("hold-recent")
	backdate(releaseHold.ID, september, true)
	backdate(expireHold.ID, september.Add(2*time.Minute), true)
	unsent, err := s.ReserveModelAPIUsage(ctx, modelapirouting.ReservationRequest{
		ID: "cogs-hold-unsent-" + suffix, RequestID: "request-hold-unsent-" + suffix,
		TenantID: customer, ProductID: product.ID, EntitlementID: entitlement.ID, OperatorTenantID: operator,
		ServingPlanID: servingPlanID, SupplyPlanID: planDraft.ID, CandidateID: plan.Primary.CandidateID,
		OfferID: offer.ID, OfferVersion: offer.Version, Supplier: offer.Supplier, SupplierModelID: offer.SupplierModelID,
		TargetBindingID: binding.ID, TargetBindingDigest: binding.ContractDigest,
		RetailRate: modelapirouting.RetailRate{
			ID: rate.ID, ProductID: rate.ProductID, Version: rate.Version, ContractDigest: rate.ContractDigest,
			InputMicrousdPerMillion: rate.InputMicrousdPerMillion, OutputMicrousdPerMillion: rate.OutputMicrousdPerMillion,
			ValidFrom: rate.ValidFrom, ValidUntil: rate.ValidUntil,
		},
		MaxRequestMicrousd: maxRequest, CreatedAt: now.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	backdate(unsent.ID, now.Add(-3*time.Hour), false)

	listed, err := restarted.OperatorModelAPIUsageHolds(ctx, operator, time.Now().Add(-time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	var listedIDs []string
	for _, hold := range listed {
		listedIDs = append(listedIDs, hold.ID)
		if hold.HasEvidence || hold.ReservedMicrousd != maxRequest {
			t.Fatalf("listed hold=%+v", hold)
		}
	}
	if strings.Join(listedIDs, ",") != strings.Join([]string{releaseHold.ID, expireHold.ID, unsent.ID}, ",") {
		t.Fatalf("listed=%v, want the three old holds oldest first and not the recent ones", listedIDs)
	}
	if other, listErr := restarted.OperatorModelAPIUsageHolds(ctx, customer, time.Now(), 100); listErr != nil || len(other) != 0 {
		t.Fatalf("another workspace listed holds=%+v err=%v", other, listErr)
	}
	if _, lookupErr := restarted.OperatorModelAPIUsageReservation(ctx, customer, releaseHold.ID); !errors.Is(lookupErr, ErrNotFound) {
		t.Fatalf("another workspace read a hold: %v", lookupErr)
	}

	released, err := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", releaseHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionRelease, Reason: "September test hold, no supplier charge"})
	if err != nil || released.State != "released" || !strings.Contains(released.Resolution, "operator-release:September test hold") {
		t.Fatalf("released=%+v err=%v", released, err)
	}
	if again, againErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", releaseHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionRelease, Reason: "retry"}); againErr != nil || again.State != "released" {
		t.Fatalf("repeated release=%+v err=%v", again, againErr)
	}
	if _, settleErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", releaseHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionSettle, Reason: "x", InputTokens: &reconciledInput, OutputTokens: &reconciledOutput}); !errors.Is(settleErr, ErrConflict) {
		t.Fatalf("settling a released hold: %v", settleErr)
	}
	operatorInput, operatorOutput := 100, 20
	// A request that started minutes ago may still be running: refused.
	if _, recentErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", settleHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionSettle, Reason: "too early", InputTokens: &operatorInput, OutputTokens: &operatorOutput}); !errors.Is(recentErr, ErrConflict) || !strings.Contains(recentErr.Error(), "may still be running") {
		t.Fatalf("resolving a hold inside the operator grace: %v", recentErr)
	}
	backdate(settleHold.ID, now.Add(-time.Hour), true)
	settledHold, err := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", settleHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionSettle, Reason: "supplier ledger line 9", InputTokens: &operatorInput, OutputTokens: &operatorOutput})
	if err != nil || settledHold.State != "settled" || settledHold.ActualMicrousd <= 0 || settledHold.ActualMicrousd > maxRequest {
		t.Fatalf("settled=%+v err=%v", settledHold, err)
	}
	if again, againErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", settleHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionSettle, Reason: "retry", InputTokens: &operatorInput, OutputTokens: &operatorOutput}); againErr != nil || again.ActualMicrousd != settledHold.ActualMicrousd {
		t.Fatalf("repeated settle=%+v err=%v (must not charge twice)", again, againErr)
	}
	if _, settleErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, operator, "billing-operator", unsent.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionSettle, Reason: "x", InputTokens: &operatorInput, OutputTokens: &operatorOutput}); !errors.Is(settleErr, ErrConflict) {
		t.Fatalf("settling a hold that never reached the supplier: %v", settleErr)
	}
	if _, otherErr := restarted.ResolveOperatorModelAPIUsageHold(ctx, customer, "billing-operator", expireHold.ID, modelapirouting.HoldResolution{Action: modelapirouting.HoldActionRelease, Reason: "x"}); !errors.Is(otherErr, ErrNotFound) {
		t.Fatalf("another workspace resolved a hold: %v", otherErr)
	}

	// The reconciler expires the remaining old holds without evidence, and
	// leaves the recent one alone.
	expiring := reconcile.ModelAPIUsageReconciler{Store: restarted, Resolver: registry, Limit: 10, HoldExpiry: reconcile.DefaultModelAPIUsageHoldExpiry}
	if err = expiring.Once(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{expireHold.ID, unsent.ID} {
		row, rowErr := restarted.ModelAPIUsageReservation(ctx, customer, id)
		if rowErr != nil || row.State != "released" || !strings.Contains(row.Resolution, "hold expired after 2h0m0s") {
			t.Fatalf("expired hold=%+v err=%v", row, rowErr)
		}
	}
	if row, rowErr := restarted.ModelAPIUsageReservation(ctx, customer, recentHold.ID); rowErr != nil || row.State != "pending_reconciliation" {
		t.Fatalf("recent hold=%+v err=%v", row, rowErr)
	}
	if remaining, listErr := restarted.OperatorModelAPIUsageHolds(ctx, operator, time.Now().Add(-time.Hour), 100); listErr != nil || len(remaining) != 0 {
		t.Fatalf("remaining old holds=%+v err=%v", remaining, listErr)
	}
	holdsAfter, err := restarted.ManagedWallet(ctx, customer)
	if err != nil || holdsAfter.ReservedMicrousd != maxRequest || holdsAfter.BalanceMicrousd != holdsBefore.BalanceMicrousd-settledHold.ActualMicrousd {
		t.Fatalf("wallet before=%+v after=%+v settled=%d err=%v; only the recent hold may stay reserved", holdsBefore, holdsAfter, settledHold.ActualMicrousd, err)
	}
}
