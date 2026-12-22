package quota

// Synthetic, secret-free Vibe-family tests. The vibe adapter shares the
// mistral adapter's wire contract, so these tests reuse the mistral stub
// transport and assert the family split: vibe_budget/blocked.vibe/vibe
// products drive the snapshot; api_budget/blocked.api/API-only limits are
// invisible to it.

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

const (
	// Both families ride the same budget response: the vibe adapter must
	// decode only vibe_budget and ignore api_budget entirely. The observed
	// vibe_budget shape carries no windows.
	mistralVibeTestBudgetBody = `{"api_budget":{"initial_budget":100,"usage_percentage":99,"reset_at":"` + mistralTestResetAt + `"},"vibe_budget":{"initial_budget":50,"usage_percentage":10,"currency":"EUR","reset_at":"` + mistralTestResetAt + `"}}`

	// API-side noise (an api-only reached limit and a blocked.api) that the
	// vibe adapter must ignore, plus a live vibe_code day limit.
	mistralVibeTestLimitsBody = `{"user":{"limits":[{"amount":20,"period":"day","period_count":1,"product":"vibe_code","products":["vibe_code"],"reached":false,"resets_at":"2026-12-23T00:00:00Z","used":5}]},"api_keys":[{"limits":[{"amount":10,"period":"day","period_count":1,"product":"api","products":["api"],"reached":true,"resets_at":"2026-12-23T00:00:00Z","used":10}]}],"blocked":{"api":{"reason":"api-blocked"},"vibe":null}}`
)

// mistralVibeStub starts from the shared mistral stub with Vibe-family
// bodies.
func mistralVibeStub() *mistralStubTransport {
	return &mistralStubTransport{
		bodies: map[string][]byte{
			"/v1/billing/budget":             []byte(mistralVibeTestBudgetBody),
			"/v1/billing/spending-limits/me": []byte(mistralTestLimitsEmptyBody),
		},
		codes: map[string]int{},
		errs:  map[string]error{},
	}
}

// mistralVibeTestSource builds a supported vibe-family source with both
// mandatory vibe contracts registered. The enrolled mapping ID ("local-vibe")
// deliberately differs from the adapter name.
func mistralVibeTestSource(t *testing.T, doer *mistralStubTransport) (*MistralSource, *mistralStubTransport) {
	t.Helper()
	now, err := time.Parse(time.RFC3339, mistralTestNow)
	if err != nil {
		t.Fatalf("test now: %v", err)
	}
	reg := NewEvidenceRegistry()
	reg.Register(MistralVibeBudgetEvidence(now))
	reg.Register(MistralVibeSpendingLimitsEvidence(now))
	src := NewMistralVibeSource("local-vibe", &BoundedClient{Transport: doer, Timeout: time.Second, MaxBodyBytes: 1 << 20}, &fakeResolver{val: mistralTestKeySecret}, reg, now)
	return src, doer
}

// --- Fetch contract ---------------------------------------------------------

func TestMistralVibeFetchAttemptContract(t *testing.T) {
	doer := mistralVibeStub()
	doer.bodies["/v1/billing/spending-limits/me"] = []byte(mistralVibeTestLimitsBody)
	src, doer := mistralVibeTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(doer.calls) != 2 || doer.calls[0] != "/v1/billing/budget" || doer.calls[1] != "/v1/billing/spending-limits/me" {
		t.Fatalf("calls=%v want both billing endpoints attempted", doer.calls)
	}
	for _, req := range doer.requests {
		if got := req.Header.Get("Authorization"); got != "Bearer "+mistralTestKeySecret {
			t.Fatalf("authorization=%q want the synthetic bearer key", got)
		}
	}
	if snap.MappingID != "local-vibe" {
		t.Fatalf("mapping id=%q want the enrolled provider mapping id", snap.MappingID)
	}
	if snap.Status != SourceFresh || snap.Availability != QuotaAvailable || snap.Condition != "" {
		t.Fatalf("snapshot=%+v want fresh/available", snap)
	}
	if st := src.Status(); !st.Supported {
		t.Fatalf("status=%+v want supported", st)
	}
}

// --- Family split -----------------------------------------------------------

func TestMistralVibeBudgetWindow(t *testing.T) {
	src, _ := mistralVibeTestSource(t, mistralVibeStub())
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(snap.Windows) != 1 {
		t.Fatalf("windows=%d want exactly the vibe budget window", len(snap.Windows))
	}
	w := mistralFindWindow(snap.Windows, "vibe-budget")
	if w == nil {
		t.Fatal("missing vibe-budget window")
	}
	// The reported percentage drives usage and remaining; raw amounts are
	// not published as Used. The budget month is assumed to start one
	// calendar month before reset_at (Dec 1 → Jan 1 = 31 days).
	if w.Used != nil || w.Limit == nil || *w.Limit != 50 {
		t.Fatalf("window=%+v want Used unset with Limit 50", w)
	}
	if w.UsagePercent == nil || *w.UsagePercent != 10 {
		t.Fatalf("usage percent=%v want 10", w.UsagePercent)
	}
	// Remaining() publishes the 0–1 remaining fraction: 10% used → 0.9.
	if rem := w.Remaining(); rem == nil || math.Abs(*rem-0.9) > 1e-9 {
		t.Fatalf("remaining=%v want 0.9", rem)
	}
	if w.ResetAt == nil || !w.ResetAt.Equal(mustParseTime(t, mistralTestResetAt)) {
		t.Fatalf("reset=%v want %s", w.ResetAt, mistralTestResetAt)
	}
	if w.Period == nil || *w.Period != 31*24*time.Hour {
		t.Fatalf("period=%v want the assumed 31-day month", w.Period)
	}
	for _, other := range []string{"budget-month", "spending-limit"} {
		if mistralFindWindow(snap.Windows, other) != nil {
			t.Fatalf("api-family window %q leaked into the vibe snapshot", other)
		}
	}
}

func TestMistralVibeBudgetWindowsPresent(t *testing.T) {
	doer := mistralVibeStub()
	doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":99},"vibe_budget":{"initial_budget":50,"usage_percentage":10,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":50,"used":5,"usage_percentage":10,"resets_at":"` + mistralTestResetAt + `"}]}}`)
	src, _ := mistralVibeTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.Status != SourceFresh {
		t.Fatalf("status=%s want fresh", snap.Status)
	}
	w := mistralFindWindow(snap.Windows, "vibe-budget")
	if w == nil || w.UsagePercent == nil || *w.UsagePercent != 10 || w.Limit == nil || *w.Limit != 50 {
		t.Fatalf("window=%+v want the month window's percentage and amount", w)
	}
}

func TestMistralVibeBudgetDuplicateConflictFailsSection(t *testing.T) {
	doer := mistralVibeStub()
	doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":1},"vibe_budget":{"initial_budget":50,"usage_percentage":90,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":50,"used":5,"usage_percentage":10,"resets_at":"` + mistralTestResetAt + `"}]}}`)
	src, _ := mistralVibeTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.Status != SourcePartial {
		t.Fatalf("status=%s want partial (limits section still succeeded)", snap.Status)
	}
	if snap.Error == "" || !strings.Contains(snap.Error, "conflicting duplicate budget usage") {
		t.Fatalf("error=%q want the sanitized duplicate diagnostic", snap.Error)
	}
}

func TestMistralVibeIgnoresAPISideNoise(t *testing.T) {
	doer := mistralVibeStub()
	doer.bodies["/v1/billing/spending-limits/me"] = []byte(mistralVibeTestLimitsBody)
	src, _ := mistralVibeTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	// A reached api-only limit and blocked.api must not disable the vibe
	// family; only the vibe_code day limit is published.
	if snap.Availability != QuotaAvailable || snap.Condition != "" {
		t.Fatalf("api-side signals must not disable: availability=%s condition=%q", snap.Availability, snap.Condition)
	}
	w := mistralFindWindow(snap.Windows, "vibe-spending-limit")
	if w == nil || w.Limit == nil || *w.Limit != 20 {
		t.Fatalf("vibe limit window=%+v want the vibe_code limit", w)
	}
	if w.Period == nil || *w.Period != 24*time.Hour {
		t.Fatalf("vibe limit period=%v want 24h", w.Period)
	}
}

// --- Availability precedence --------------------------------------------------

func TestMistralVibeAvailabilityPrecedence(t *testing.T) {
	cases := []struct {
		name             string
		budget           string
		limits           string
		wantAvailability QuotaAvailability
		wantCondition    string
	}{
		{
			name:             "exhausted vibe budget is in overage",
			budget:           `{"vibe_budget":{"initial_budget":50,"usage_percentage":100,"reset_at":"` + mistralTestResetAt + `"}}`,
			limits:           mistralTestLimitsEmptyBody,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionInOverage,
		},
		{
			name:             "reached vibe limit is in overage",
			budget:           mistralVibeTestBudgetBody,
			limits:           `{"user":{"limits":[{"amount":10,"product":"vibe_code","used":10,"reached":true}]},"api_keys":[],"blocked":{"api":null,"vibe":null}}`,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionInOverage,
		},
		{
			name:             "vibe_work product applies",
			budget:           mistralVibeTestBudgetBody,
			limits:           `{"user":{"limits":[{"amount":10,"product":"agents","products":["vibe_work"],"used":10,"reached":true}]},"api_keys":[],"blocked":{"api":null,"vibe":null}}`,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionInOverage,
		},
		{
			name:             "all product applies",
			budget:           mistralVibeTestBudgetBody,
			limits:           `{"user":{"limits":[{"amount":10,"product":"all","products":[],"used":10,"reached":true}]},"api_keys":[],"blocked":{"api":null,"vibe":null}}`,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionInOverage,
		},
		{
			name:             "blocked vibe is key blocked",
			budget:           mistralVibeTestBudgetBody,
			limits:           `{"user":null,"api_keys":[],"blocked":{"api":null,"vibe":{"reason":"vibe-blocked"}}}`,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionKeyBlocked,
		},
		{
			name:             "blocked vibe outranks reached limits and exhausted budget",
			budget:           `{"vibe_budget":{"initial_budget":50,"usage_percentage":100,"reset_at":"` + mistralTestResetAt + `"}}`,
			limits:           `{"user":{"limits":[{"amount":10,"product":"vibe_code","used":10,"reached":true}]},"api_keys":[],"blocked":{"api":null,"vibe":{"reason":"vibe-blocked"}}}`,
			wantAvailability: QuotaUnavailable,
			wantCondition:    ConditionKeyBlocked,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralVibeStub()
			doer.bodies["/v1/billing/budget"] = []byte(tc.budget)
			doer.bodies["/v1/billing/spending-limits/me"] = []byte(tc.limits)
			src, _ := mistralVibeTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if snap.Availability != tc.wantAvailability || snap.Condition != tc.wantCondition {
				t.Fatalf("availability=%s condition=%q want %s/%q", snap.Availability, snap.Condition, tc.wantAvailability, tc.wantCondition)
			}
		})
	}
}

// --- Section failures ---------------------------------------------------------

func TestMistralVibeSectionFailureCombos(t *testing.T) {
	cases := []struct {
		name          string
		budgetCode    int
		limitsCode    int
		wantStatus    SourceStatus
		wantErrSubstr string
	}{
		{"budget fails only", 500, 0, SourcePartial, "mistral-vibe: billing endpoint error (HTTP 500)"},
		{"limits fail only", 0, 500, SourcePartial, "mistral-vibe: billing endpoint error (HTTP 500)"},
		{"both fail", 401, 403, SourceFailed, "mistral-vibe: authentication failed; check MISTRAL_API_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralVibeStub()
			if tc.budgetCode != 0 {
				doer.codes["/v1/billing/budget"] = tc.budgetCode
			}
			if tc.limitsCode != 0 {
				doer.codes["/v1/billing/spending-limits/me"] = tc.limitsCode
			}
			src, _ := mistralVibeTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if snap.Status != tc.wantStatus {
				t.Fatalf("status=%s want %s", snap.Status, tc.wantStatus)
			}
			if !strings.Contains(snap.Error, tc.wantErrSubstr) {
				t.Fatalf("error=%q want substring %q", snap.Error, tc.wantErrSubstr)
			}
			if tc.wantStatus == SourceFailed && err == nil {
				t.Fatal("failed snapshot must carry a non-nil error")
			}
		})
	}
}

// --- Fail-closed prerequisites -----------------------------------------------

func TestMistralVibeFailsClosedWithoutPrerequisites(t *testing.T) {
	t.Run("no evidence makes zero HTTP requests", func(t *testing.T) {
		doer := mistralVibeStub()
		now := mustParseTime(t, mistralTestNow)
		src := NewMistralVibeSource("local-vibe", &BoundedClient{Transport: doer, Timeout: time.Second}, &fakeResolver{val: mistralTestKeySecret}, NewEvidenceRegistry(), now)
		if st := src.Status(); st.Supported {
			t.Fatalf("status=%+v want unsupported", st)
		}
		snap, err := src.Fetch(context.Background())
		if err == nil {
			t.Fatal("unsupported source must fail closed")
		}
		if len(doer.calls) != 0 {
			t.Fatalf("calls=%v want zero HTTP", doer.calls)
		}
		if snap.Status != SourceFailed {
			t.Fatalf("status=%s want failed", snap.Status)
		}
	})

	t.Run("missing credential makes zero HTTP requests", func(t *testing.T) {
		doer := mistralVibeStub()
		now := mustParseTime(t, mistralTestNow)
		reg := NewEvidenceRegistry()
		reg.Register(MistralVibeBudgetEvidence(now))
		reg.Register(MistralVibeSpendingLimitsEvidence(now))
		src := NewMistralVibeSource("local-vibe", &BoundedClient{Transport: doer, Timeout: time.Second}, &fakeResolver{val: ""}, reg, now)
		snap, err := src.Fetch(context.Background())
		if err == nil || !strings.Contains(err.Error(), "could not resolve MISTRAL_API_KEY") {
			t.Fatalf("err=%v want the credential diagnostic", err)
		}
		if len(doer.calls) != 0 {
			t.Fatalf("calls=%v want zero HTTP", doer.calls)
		}
		if snap.Status != SourceFailed {
			t.Fatalf("status=%s want failed", snap.Status)
		}
	})
}

// TestMistralVibeEvidenceIsProviderKeyed proves the two billing families
// never share evidence records: each adapter's support check requires its own
// provider-keyed contracts.
func TestMistralVibeEvidenceIsProviderKeyed(t *testing.T) {
	now := mustParseTime(t, mistralTestNow)

	vibeOnly := NewEvidenceRegistry()
	vibeOnly.Register(MistralVibeBudgetEvidence(now))
	vibeOnly.Register(MistralVibeSpendingLimitsEvidence(now))
	vibeSrc := NewMistralVibeSource("local-vibe", &BoundedClient{Transport: mistralVibeStub(), Timeout: time.Second}, &fakeResolver{val: mistralTestKeySecret}, vibeOnly, now)
	if !vibeSrc.Status().Supported {
		t.Fatal("vibe source must be supported by vibe evidence")
	}
	apiSrc := NewMistralSource("mistral-prod", &BoundedClient{Transport: mistralVibeStub(), Timeout: time.Second}, &fakeResolver{val: mistralTestKeySecret}, vibeOnly, now)
	if apiSrc.Status().Supported {
		t.Fatal("api source must not be supported by vibe-only evidence")
	}

	apiOnly := NewEvidenceRegistry()
	apiOnly.Register(MistralBudgetEvidence(now))
	apiOnly.Register(MistralSpendingLimitsEvidence(now))
	apiSrc2 := NewMistralSource("mistral-prod", &BoundedClient{Transport: mistralVibeStub(), Timeout: time.Second}, &fakeResolver{val: mistralTestKeySecret}, apiOnly, now)
	if !apiSrc2.Status().Supported {
		t.Fatal("api source must be supported by api evidence")
	}
	vibeSrc2 := NewMistralVibeSource("local-vibe", &BoundedClient{Transport: mistralVibeStub(), Timeout: time.Second}, &fakeResolver{val: mistralTestKeySecret}, apiOnly, now)
	if vibeSrc2.Status().Supported {
		t.Fatal("vibe source must not be supported by api-only evidence")
	}
}

// TestMistralVibeBudgetMalformedFailsClosed covers the closed-section
// diagnostics for the vibe envelope.
func TestMistralVibeBudgetMalformedFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"missing envelope", `{"api_budget":{"initial_budget":100,"usage_percentage":1}}`, "budget response has no vibe_budget"},
		{"null envelope", `{"vibe_budget":null}`, "budget response has no vibe_budget"},
		{"invalid envelope", `{"vibe_budget":"nope"}`, "vibe_budget is invalid"},
		{"no usable signal", `{"vibe_budget":{}}`, "vibe_budget has no usable budget signal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralVibeStub()
			doer.bodies["/v1/billing/budget"] = []byte(tc.body)
			src, _ := mistralVibeTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if snap.Status != SourcePartial {
				t.Fatalf("status=%s want partial", snap.Status)
			}
			if !strings.Contains(snap.Error, tc.wantErr) {
				t.Fatalf("error=%q want substring %q", snap.Error, tc.wantErr)
			}
		})
	}
}
