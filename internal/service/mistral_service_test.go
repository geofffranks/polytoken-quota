package service

// Mistral service integration tests. The production evidence registry polls
// both Beta Billing endpoints under the enrolled provider mapping ID (which
// differs from the adapter name), doctor support requires BOTH contracts, the
// endpoint-failure matrix preserves last-good state only on a failed poll,
// and the provider gate evaluates the pre-poll state so a snapshot change —
// disable or recovery — applies from the following cycle.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/doctor"
	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

const mistralServiceNow = "2026-12-20T12:00:00Z"

// mistralPathTransport answers per request path and records call order.
// Mistral's two endpoints share one host, so path routing is required.
type mistralPathTransport struct {
	bodies map[string][]byte
	codes  map[string]int
	paths  []string
}

func (t *mistralPathTransport) Do(req *http.Request) (*http.Response, error) {
	t.paths = append(t.paths, req.URL.Path)
	code := 200
	if c, ok := t.codes[req.URL.Path]; ok {
		code = c
	}
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(bytes.NewReader(t.bodies[req.URL.Path])),
		Header:     http.Header{},
	}, nil
}

// mistralServiceSnapshot builds a synthetic Mistral-shaped snapshot with one
// budget window (used/limit out of 100).
func mistralServiceSnapshot(status quota.SourceStatus, availability quota.QuotaAvailability, used float64) quota.QuotaSnapshot {
	usedVal, limitVal, pct := used, 100.0, used
	checkedAt, _ := time.Parse(time.RFC3339, mistralServiceNow)
	return quota.QuotaSnapshot{
		MappingID:    "mistral-prod",
		Status:       status,
		Availability: availability,
		CheckedAt:    checkedAt,
		Windows:      []quota.QuotaWindow{{Name: "budget-month", Used: &usedVal, Limit: &limitVal, UsagePercent: &pct}},
	}
}

// mistralDesired is the provider-only desired policy: the enrolled mapping ID
// is a Polytoken provider ID, deliberately different from the adapter name.
func mistralDesired() policy.Desired {
	return policy.Desired{Providers: map[policy.MappingID]policy.Mapping{
		"mistral-prod": {Quota: &policy.QuotaConfig{Adapter: "mistral", FreshnessTTL: time.Hour}},
	}}
}

// TestMistralPollerProductionRegistry proves the production poller polls the
// mistral adapter under the enrolled mapping ID with both mandatory
// contracts, making exactly two endpoint attempts.
func TestMistralPollerProductionRegistry(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, mistralServiceNow)
	transport := &mistralPathTransport{
		bodies: map[string][]byte{
			"/v1/billing/budget":             []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":42.5,"reset_at":"2027-01-01T00:00:00Z","windows":[{"name":"month","amount":100,"used":42.5,"usage_percentage":42.5,"resets_at":"2027-01-01T00:00:00Z"}]}}`),
			"/v1/billing/spending-limits/me": []byte(`{"user":null,"api_keys":[],"blocked":{"api":null,"vibe":null}}`),
		},
		codes: map[string]int{},
	}
	poller := NewQuotaPoller()
	impl, ok := poller.(*QuotaPollerImpl)
	if !ok {
		t.Fatalf("factory returned %T", poller)
	}
	impl.Client = &quota.BoundedClient{Transport: transport}
	impl.Credentials = literalCreds{}
	impl.Now = func() time.Time { return now }

	out, err := poller.Poll(context.Background(), mistralDesired(), "", now)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	snap := out["mistral-prod"]
	if snap.Status != quota.SourceFresh || snap.Availability != quota.QuotaAvailable {
		t.Fatalf("snapshot=%+v want fresh/available", snap)
	}
	if len(snap.Windows) != 1 || snap.Windows[0].Name != "budget-month" {
		t.Fatalf("windows=%+v want the budget window", snap.Windows)
	}
	if len(transport.paths) != 2 {
		t.Fatalf("endpoint attempts=%v want exactly two", transport.paths)
	}

	// Single-endpoint failure: two attempts, one successful section.
	transport.codes["/v1/billing/budget"] = 500
	out, err = poller.Poll(context.Background(), mistralDesired(), "", now)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if out["mistral-prod"].Status != quota.SourcePartial || len(transport.paths) != 4 {
		t.Fatalf("partial poll: snapshot=%+v paths=%v", out["mistral-prod"], transport.paths)
	}

	// Both endpoints fail: SourceFailed.
	transport.codes["/v1/billing/spending-limits/me"] = 503
	out, err = poller.Poll(context.Background(), mistralDesired(), "", now)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if out["mistral-prod"].Status != quota.SourceFailed || len(transport.paths) != 6 {
		t.Fatalf("failed poll: snapshot=%+v paths=%v", out["mistral-prod"], transport.paths)
	}
}

// TestMistralDoctorSupportRequiresBothContracts proves doctor support for the
// mistral adapter requires both mandatory contracts; either absent is
// unsupported with a sanitized diagnostic naming the missing contract.
func TestMistralDoctorSupportRequiresBothContracts(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, mistralServiceNow)
	desired := mistralDesired()
	observed := state.State{Providers: map[string]state.ProviderState{}}

	build := func(reg *quota.EvidenceRegistry) doctor.QuotaProbe {
		probes := buildDoctorQuotaProbes(doctorQuotaInputs{
			observed: observed, desired: desired, now: now, evidence: reg,
		})
		if len(probes) != 1 {
			t.Fatalf("probes=%+v want exactly one", probes)
		}
		return probes[0]
	}

	full := quota.NewEvidenceRegistry()
	quota.RegisterBuiltInEvidence(full, now)
	if probe := build(full); !probe.Supported {
		t.Fatalf("probe=%+v want supported with both contracts", probe)
	}

	onlyBudget := quota.NewEvidenceRegistry()
	onlyBudget.Register(quota.MistralBudgetEvidence(now))
	if probe := build(onlyBudget); probe.Supported || !strings.Contains(probe.SupportReason, "spending_limits") {
		t.Fatalf("probe=%+v want unsupported naming the spending_limits contract", probe)
	}

	onlyLimits := quota.NewEvidenceRegistry()
	onlyLimits.Register(quota.MistralSpendingLimitsEvidence(now))
	if probe := build(onlyLimits); probe.Supported {
		t.Fatalf("probe=%+v want unsupported with the budget contract absent", probe)
	}

	if probe := build(quota.NewEvidenceRegistry()); probe.Supported {
		t.Fatal("empty registry must be unsupported")
	}
}

// TestMistralObservationMatrix pins the endpoint-failure durable-state matrix:
// a failed poll preserves the last-good snapshot (attempt still recorded); a
// non-failed partial poll replaces it.
func TestMistralObservationMatrix(t *testing.T) {
	desired := mistralDesired()
	priorGood := mistralServiceSnapshot(quota.SourceFresh, quota.QuotaAvailable, 10)
	observed := state.State{Providers: map[string]state.ProviderState{
		"mistral-prod": {QuotaSnapshot: &priorGood},
	}}

	failed := mistralServiceSnapshot(quota.SourceFailed, quota.QuotaUnknown, 0)
	failed.Error = "mistral: billing endpoint error (HTTP 503)"
	next := applyQuotaObservations(observed, desired, map[string]quota.QuotaSnapshot{"mistral-prod": failed})
	saved := next.Providers["mistral-prod"]
	if saved.QuotaAttempt == nil || saved.QuotaAttempt.Status != quota.SourceFailed {
		t.Fatalf("attempt=%+v want the failed poll recorded", saved.QuotaAttempt)
	}
	if saved.QuotaSnapshot == nil || saved.QuotaSnapshot.Status != quota.SourceFresh || *saved.QuotaSnapshot.Windows[0].Used != 10 {
		t.Fatalf("last-good snapshot not preserved on failed poll: %+v", saved.QuotaSnapshot)
	}

	partial := mistralServiceSnapshot(quota.SourcePartial, quota.QuotaAvailable, 50)
	next = applyQuotaObservations(observed, desired, map[string]quota.QuotaSnapshot{"mistral-prod": partial})
	saved = next.Providers["mistral-prod"]
	if saved.QuotaSnapshot == nil || saved.QuotaSnapshot.Status != quota.SourcePartial || *saved.QuotaSnapshot.Windows[0].Used != 50 {
		t.Fatalf("partial poll must replace last-good: %+v", saved.QuotaSnapshot)
	}
}

// presetPoller returns the same preset snapshot for every quota-configured
// mapping.
type presetPoller struct{ snap quota.QuotaSnapshot }

func (p *presetPoller) Poll(_ context.Context, desired policy.Desired, _ string, _ time.Time) (map[string]quota.QuotaSnapshot, error) {
	out := map[string]quota.QuotaSnapshot{}
	for id, m := range desired.Providers {
		if m.Quota == nil {
			continue
		}
		s := p.snap
		s.MappingID = string(id)
		out[string(id)] = s
	}
	return out, nil
}

// TestMistralGateAppliesSnapshotChangesFromFollowingCycle pins the gate lag:
// the provider gate in the same run evaluates the pre-poll state, so a
// disable takes effect from the following cycle. The freshly polled snapshot
// is persisted now but does not gate this run.
func TestMistralGateAppliesSnapshotChangesFromFollowingCycle(t *testing.T) {
	f := newGateFixture(t, []string{"gp"}, nil)
	// Enroll gp with the provider-only mistral adapter: enrolled mapping ID
	// ("gp") deliberately differs from the adapter name.
	f.desired.Providers["gp"] = policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "mistral", FreshnessTTL: time.Hour}}
	clockTime := f.clock.Now()

	healthy := mistralServiceSnapshot(quota.SourceFresh, quota.QuotaAvailable, 10)
	healthy.MappingID = "gp"
	healthy.CheckedAt = clockTime
	exhausted := mistralServiceSnapshot(quota.SourceFresh, quota.QuotaUnavailable, 100)
	exhausted.MappingID = "gp"
	exhausted.CheckedAt = clockTime
	exhausted.Condition = quota.ConditionInOverage

	c := f.coordinator()
	c.QuotaPoller = &presetPoller{snap: exhausted}

	f.seedState(1, map[string]state.ProviderState{
		"gp": {Quota: state.QuotaNormal, Availability: state.Available, QuotaSnapshot: &healthy},
	}, nil)

	// Cycle 1: the poll observes exhaustion and persists it, but the gate
	// evaluated the pre-poll (healthy) state, so gp is NOT disabled here.
	out1 := c.QuotaCheck(context.Background(), "", true, false)
	if out1.Error != nil {
		t.Fatalf("cycle 1: %v", out1.Error)
	}
	if len(out1.Targets) == 0 {
		t.Fatalf("cycle 1 outcomes=%+v", out1.Targets)
	}
	if row := gateRow(t, out1.Targets[0], "gp"); row.Action == GateActionDisabled {
		t.Fatalf("cycle 1 gated on the fresh poll instead of pre-poll state: %+v", row)
	}
	saved := f.loadState()
	if snap := saved.Providers["gp"].QuotaSnapshot; snap == nil || snap.Availability != quota.QuotaUnavailable {
		t.Fatalf("cycle 1 did not persist the exhausted snapshot: %+v", saved.Providers["gp"].QuotaSnapshot)
	}

	// Cycle 2: the persisted exhausted snapshot now gates the disable.
	out2 := c.QuotaCheck(context.Background(), "", true, false)
	if out2.Error != nil {
		t.Fatalf("cycle 2: %v", out2.Error)
	}
	if row := gateRow(t, out2.Targets[0], "gp"); row.Action != GateActionDisabled {
		t.Fatalf("cycle 2 gate row = %+v, want disabled", row)
	}
	if !strings.Contains(f.readGlobalConfig(), "enabled: false") {
		t.Fatalf("cycle 2 did not write enabled=false:\n%s", f.readGlobalConfig())
	}
}
