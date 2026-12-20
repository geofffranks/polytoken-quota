package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Synthetic, secret-free Mistral Beta Billing fixtures. Only structural
// shapes are exercised; no real account data, credentials, or identifiers.
const (
	mistralTestNow       = "2026-12-20T12:00:00Z"
	mistralTestResetAt   = "2027-01-01T00:00:00Z"
	mistralTestKeySecret = "synthetic-mistral-key"

	mistralTestBudgetBody = `{"api_budget":{"initial_budget":100,"usage_percentage":42.5,"currency":"EUR","reset_at":"` + mistralTestResetAt + `","payg_enabled":false,"windows":[{"name":"month","counts_for":"customer","amount":100,"used":42.5,"usage_percentage":42.5,"resets_at":"` + mistralTestResetAt + `"}]},"vibe_budget":{"initial_budget":50,"usage_percentage":10,"reset_at":"` + mistralTestResetAt + `"}}`

	mistralTestLimitsEmptyBody = `{"user":null,"api_keys":[],"blocked":{"api":null,"vibe":null}}`

	mistralTestLimitsBody = `{"user":{"exempt":false,"limits":[{"amount":100,"period":"day","period_count":1,"product":"api","products":["api"],"reached":false,"resets_at":"2026-12-21T00:00:00Z","used":10}]},"api_keys":[{"api_key_id":"synthetic-key-id","limits":[{"amount":200,"period":"week","period_count":2,"product":"all","products":[],"reached":false,"resets_at":"2027-01-03T00:00:00Z","used":30}]}],"blocked":{"api":null,"vibe":null}}`
)

// mistralStubTransport answers per request path and records call order.
type mistralStubTransport struct {
	bodies   map[string][]byte
	codes    map[string]int
	errs     map[string]error
	calls    []string
	requests []*http.Request
}

func (t *mistralStubTransport) Do(req *http.Request) (*http.Response, error) {
	t.calls = append(t.calls, req.URL.Path)
	t.requests = append(t.requests, req.Clone(context.Background()))
	if err := t.errs[req.URL.Path]; err != nil {
		return nil, err
	}
	code := 200
	if c, ok := t.codes[req.URL.Path]; ok {
		code = c
	}
	body := t.bodies[req.URL.Path]
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{},
	}, nil
}

func mistralStub() *mistralStubTransport {
	return &mistralStubTransport{
		bodies: map[string][]byte{
			"/v1/billing/budget":             []byte(mistralTestBudgetBody),
			"/v1/billing/spending-limits/me": []byte(mistralTestLimitsEmptyBody),
		},
		codes: map[string]int{},
		errs:  map[string]error{},
	}
}

// mistralTestSource builds a supported MistralSource with both mandatory
// contracts registered and the supplied transport. The enrolled mapping ID
// ("mistral-prod") deliberately differs from the adapter name.
func mistralTestSource(t *testing.T, doer *mistralStubTransport) (*MistralSource, *mistralStubTransport) {
	t.Helper()
	now, err := time.Parse(time.RFC3339, mistralTestNow)
	if err != nil {
		t.Fatalf("test now: %v", err)
	}
	reg := NewEvidenceRegistry()
	reg.Register(MistralBudgetEvidence(now))
	reg.Register(MistralSpendingLimitsEvidence(now))
	src := NewMistralSource("mistral-prod", &BoundedClient{Transport: doer, Timeout: time.Second, MaxBodyBytes: 1 << 20}, &fakeResolver{val: mistralTestKeySecret}, reg, now)
	return src, doer
}

func mistralFindWindow(ws []QuotaWindow, name string) *QuotaWindow {
	for i := range ws {
		if ws[i].Name == name {
			return &ws[i]
		}
	}
	return nil
}

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return v
}

// --- Request contract: two independent attempts, headers, counts ----------

func TestMistralFetchAttemptContract(t *testing.T) {
	cases := []struct {
		name             string
		budget           func(*mistralStubTransport)
		limits           func(*mistralStubTransport)
		wantCalls        int
		wantStatus       SourceStatus
		wantAvailability QuotaAvailability
	}{
		{
			name:             "both succeed",
			wantCalls:        2,
			wantStatus:       SourceFresh,
			wantAvailability: QuotaAvailable,
		},
		{
			name: "budget fails, limits succeed",
			budget: func(d *mistralStubTransport) {
				d.codes["/v1/billing/budget"] = 500
			},
			wantCalls:        2,
			wantStatus:       SourcePartial,
			wantAvailability: QuotaAvailable,
		},
		{
			name: "limits fail, budget succeeds",
			limits: func(d *mistralStubTransport) {
				d.codes["/v1/billing/spending-limits/me"] = 500
			},
			wantCalls:        2,
			wantStatus:       SourcePartial,
			wantAvailability: QuotaAvailable,
		},
		{
			name: "both fail",
			budget: func(d *mistralStubTransport) {
				d.errs["/v1/billing/budget"] = errors.New("boom")
			},
			limits: func(d *mistralStubTransport) {
				d.codes["/v1/billing/spending-limits/me"] = 503
			},
			wantCalls:        2,
			wantStatus:       SourceFailed,
			wantAvailability: QuotaUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralStub()
			if tc.budget != nil {
				tc.budget(doer)
			}
			if tc.limits != nil {
				tc.limits(doer)
			}
			src, doer := mistralTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if len(doer.calls) != tc.wantCalls {
				t.Fatalf("calls=%v want %d attempts", doer.calls, tc.wantCalls)
			}
			if tc.wantStatus == SourceFailed {
				if err == nil || snap.Status != SourceFailed || snap.Availability != QuotaUnknown {
					t.Fatalf("snapshot=%+v err=%v want failed/unknown", snap, err)
				}
				// Both sanitized section diagnostics must surface.
				for _, want := range []string{"boom", "HTTP 503"} {
					if !strings.Contains(snap.Error, want) {
						t.Fatalf("failed snapshot error %q missing %q", snap.Error, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if snap.Status != tc.wantStatus || snap.Availability != tc.wantAvailability {
				t.Fatalf("status=%s availability=%s want %s/%s", snap.Status, snap.Availability, tc.wantStatus, tc.wantAvailability)
			}
			if snap.MappingID != "mistral-prod" {
				t.Fatalf("enrolled mapping id = %q, want the provider mapping id", snap.MappingID)
			}
		})
	}
}

func TestMistralRequestShapeAndHeaders(t *testing.T) {
	doer := mistralStub()
	src, _ := mistralTestSource(t, doer)
	if _, err := src.Fetch(context.Background()); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(doer.requests) != 2 {
		t.Fatalf("requests=%d want 2", len(doer.requests))
	}
	for i, req := range doer.requests {
		if req.Method != http.MethodGet {
			t.Fatalf("request %d method=%s want GET", i, req.Method)
		}
		wantURL := mistralBudgetEndpoint
		if i == 1 {
			wantURL = mistralSpendingLimitsEndpoint
		}
		if req.URL.String() != wantURL {
			t.Fatalf("request %d url=%s want %s", i, req.URL.String(), wantURL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer "+mistralTestKeySecret {
			t.Fatalf("request %d auth header wrong", i)
		}
		if got := req.Header.Get("Accept"); got != "application/json" {
			t.Fatalf("request %d accept=%q", i, got)
		}
		if got := req.Header.Get("User-Agent"); got != "polytoken-quota" {
			t.Fatalf("request %d user-agent=%q", i, got)
		}
	}
}

// --- Fail-closed prerequisites: zero HTTP ---------------------------------

func TestMistralPrerequisitesFailClosedWithZeroHTTP(t *testing.T) {
	doer := mistralStub()

	t.Run("budget evidence absent", func(t *testing.T) {
		reg := NewEvidenceRegistry()
		reg.Register(MistralSpendingLimitsEvidence(time.Time{}))
		src := NewMistralSource("m", &BoundedClient{Transport: doer}, &fakeResolver{val: mistralTestKeySecret}, reg, time.Time{})
		if src.Status().Supported {
			t.Fatal("missing budget contract must be unsupported")
		}
		snap, err := src.Fetch(context.Background())
		if err == nil || snap.Status != SourceFailed || len(doer.calls) != 0 {
			t.Fatalf("snapshot=%+v err=%v calls=%d want failed with zero HTTP", snap, err, len(doer.calls))
		}
	})

	t.Run("spending limits evidence absent", func(t *testing.T) {
		reg := NewEvidenceRegistry()
		reg.Register(MistralBudgetEvidence(time.Time{}))
		src := NewMistralSource("m", &BoundedClient{Transport: doer}, &fakeResolver{val: mistralTestKeySecret}, reg, time.Time{})
		if src.Status().Supported {
			t.Fatal("missing spending-limits contract must be unsupported")
		}
		snap, err := src.Fetch(context.Background())
		if err == nil || snap.Status != SourceFailed || len(doer.calls) != 0 {
			t.Fatalf("snapshot=%+v err=%v calls=%d want failed with zero HTTP", snap, err, len(doer.calls))
		}
	})

	t.Run("credential unresolvable", func(t *testing.T) {
		src, d := mistralTestSource(t, doer)
		src.Credentials = &fakeResolver{err: errors.New("no env")}
		snap, err := src.Fetch(context.Background())
		if err == nil || snap.Status != SourceFailed || len(d.calls) != 0 {
			t.Fatalf("snapshot=%+v err=%v calls=%d want failed with zero HTTP", snap, err, len(d.calls))
		}
		if !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
			t.Fatalf("credential diagnostic should name the env var: %v", err)
		}
	})

	t.Run("nil client and nil credentials", func(t *testing.T) {
		now := mustParseTime(t, mistralTestNow)
		reg := NewEvidenceRegistry()
		reg.Register(MistralBudgetEvidence(now))
		reg.Register(MistralSpendingLimitsEvidence(now))
		for name, src := range map[string]*MistralSource{
			"nil client":      {mappingID: "m", Credentials: &fakeResolver{val: "k"}, Evidence: reg, Now: func() time.Time { return now }},
			"nil credentials": {mappingID: "m", Client: &BoundedClient{Transport: doer}, Evidence: reg, Now: func() time.Time { return now }},
		} {
			t.Run(name, func(t *testing.T) {
				snap, err := src.Fetch(context.Background())
				if err == nil || snap.Status != SourceFailed || len(doer.calls) != 0 {
					t.Fatalf("snapshot=%+v err=%v calls=%d", snap, err, len(doer.calls))
				}
			})
		}
	})
}

// --- Parsing: windows, periods, resets -------------------------------------

func TestMistralBudgetWindowDecodes(t *testing.T) {
	src, _ := mistralTestSource(t, mistralStub())
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(snap.Windows) != 1 {
		t.Fatalf("windows=%d want the single budget window (empty limits envelope)", len(snap.Windows))
	}
	w := snap.Windows[0]
	if w.Name != mistralBudgetWindowName {
		t.Fatalf("window name=%q want adapter-fixed %q", w.Name, mistralBudgetWindowName)
	}
	if w.Used != nil || w.Limit == nil || *w.Limit != 100 {
		t.Fatalf("used=%v/limit=%v want Used unset with Limit 100 (reported percentage drives)", w.Used, w.Limit)
	}
	if w.UsagePercent == nil || *w.UsagePercent != 42.5 {
		t.Fatalf("usage percent=%v want the reported 42.5", w.UsagePercent)
	}
	if w.Period == nil || *w.Period != 31*24*time.Hour {
		t.Fatalf("period=%v want the assumed month (2027-01-01 minus one month = 31 days)", w.Period)
	}
	if w.ResetAt == nil || !w.ResetAt.Equal(mustParseTime(t, mistralTestResetAt)) {
		t.Fatalf("reset=%v want %s", w.ResetAt, mistralTestResetAt)
	}
	if rem := w.Remaining(); rem == nil || *rem <= 0.5 || *rem >= 0.6 {
		t.Fatalf("remaining=%v want ~0.575", rem)
	}
	if got := snap.Class(); got != ClassNormal {
		t.Fatalf("class=%s want normal", got)
	}
}

func TestMistralPeriodAndResetRules(t *testing.T) {
	cases := []struct {
		name        string
		limitJSON   string
		wantPeriod  *time.Duration
		wantReset   bool
		wantPartial bool
	}{
		{
			name:       "minute times count reaching 24h",
			limitJSON:  `{"amount":10,"period":"minute","period_count":1440,"product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}`,
			wantPeriod: periodPtr(24 * time.Hour),
			wantReset:  true,
		},
		{
			name:       "hour times count stays below a day",
			limitJSON:  `{"amount":10,"period":"hour","period_count":6,"product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}`,
			wantPeriod: periodPtr(6 * time.Hour),
			wantReset:  true,
		},
		{
			name:       "week times two",
			limitJSON:  `{"amount":10,"period":"week","period_count":2,"product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}`,
			wantPeriod: periodPtr(14 * 24 * time.Hour),
			wantReset:  true,
		},
		{
			name:      "calendar month never invents a duration",
			limitJSON: `{"amount":10,"period":"month","period_count":1,"product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}`,
			wantReset: true,
		},
		{
			name:      "year and none carry no period",
			limitJSON: `{"amount":10,"period":"year","product":"api","used":1}`,
			wantReset: false,
		},
		{
			name:       "absent period_count defaults to one",
			limitJSON:  `{"amount":10,"period":"day","product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}`,
			wantPeriod: periodPtr(24 * time.Hour),
			wantReset:  true,
		},
		{
			name:        "unparseable reset drops ResetAt and marks partial",
			limitJSON:   `{"amount":10,"period":"day","product":"api","used":1,"resets_at":"not-a-time"}`,
			wantPeriod:  periodPtr(24 * time.Hour),
			wantPartial: true,
		},
		{
			name:       "null reset decodes without ResetAt",
			limitJSON:  `{"amount":10,"period":"day","product":"api","used":1,"resets_at":null}`,
			wantPeriod: periodPtr(24 * time.Hour),
			wantReset:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralStub()
			doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":1,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":100,"used":1,"usage_percentage":1,"resets_at":"` + mistralTestResetAt + `"}]}}`)
			doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[` + tc.limitJSON + `]},"api_keys":[],"blocked":{"api":null}}`)
			src, _ := mistralTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			wantStatus := SourceFresh
			if tc.wantPartial {
				wantStatus = SourcePartial
			}
			if snap.Status != wantStatus {
				t.Fatalf("status=%s want %s", snap.Status, wantStatus)
			}
			var limit *QuotaWindow
			for i := range snap.Windows {
				if snap.Windows[i].Name == mistralLimitWindowName {
					limit = &snap.Windows[i]
				}
			}
			if limit == nil {
				t.Fatalf("no spending-limit window in %+v", snap.Windows)
			}
			if tc.wantPeriod == nil && limit.Period != nil {
				t.Fatalf("period=%v want nil", limit.Period)
			}
			if tc.wantPeriod != nil && (limit.Period == nil || *limit.Period != *tc.wantPeriod) {
				t.Fatalf("period=%v want %v", limit.Period, *tc.wantPeriod)
			}
			if tc.wantReset && limit.ResetAt == nil {
				t.Fatal("reset missing")
			}
			if !tc.wantReset && limit.ResetAt != nil {
				t.Fatalf("reset=%v want none", limit.ResetAt)
			}
		})
	}
}

func periodPtr(d time.Duration) *time.Duration { return &d }

// TestMistralGenericSignalIntegration asserts decoded Mistral windows flow
// through the generic reset-anchor and remaining math: the budget window's
// assumed month period (31 days, one month before its 2027-01-01 reset)
// outranks the day-period limit's 24h, so the budget reset anchors the quota
// cycle both with and without the limit window present.
func TestMistralGenericSignalIntegration(t *testing.T) {
	doer := mistralStub()
	doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":100,"period":"day","period_count":1,"product":"api","used":10,"resets_at":"2026-12-21T00:00:00Z"}]},"api_keys":[],"blocked":{"api":null}}`)
	src, _ := mistralTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	asOf := mustParseTime(t, mistralTestNow)
	anchor := snap.NextResetAt()
	if anchor == nil || !anchor.Equal(mustParseTime(t, mistralTestResetAt)) {
		t.Fatalf("anchor=%v want the budget month reset (longest qualifying period)", anchor)
	}
	// Without the limit window, the budget reset still anchors: it is the
	// only qualifying quota-cycle window.
	doer.bodies["/v1/billing/spending-limits/me"] = []byte(mistralTestLimitsEmptyBody)
	snap, err = src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	fallback := snap.NextResetAt()
	if fallback == nil || !fallback.Equal(mustParseTime(t, mistralTestResetAt)) {
		t.Fatalf("fallback=%v want the budget reset as the quota-cycle anchor", fallback)
	}
	_ = asOf
}

// TestMistralReportedPercentageDrivesUsage covers the reported
// usage_percentage precedence: the month window's reported percentage wins
// over the used/amount arithmetic, the top-level summary percentage is the
// fallback when the window reports none, and 100% reported exhausts the
// budget regardless of the raw-amount ratio.
func TestMistralReportedPercentageDrivesUsage(t *testing.T) {
	cases := []struct {
		name        string
		budgetBody  string
		wantPercent float64
		wantUsedSet bool
		wantAvail   QuotaAvailability
	}{
		{
			name: "reported percentage wins over used/amount ratio",
			// used 1.87 of 30 would be ~6.2%; the reported 42.5% must win.
			budgetBody:  `{"api_budget":{"initial_budget":30,"usage_percentage":42.5,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":30,"used":1.87,"usage_percentage":42.5,"resets_at":"` + mistralTestResetAt + `"}]}}`,
			wantPercent: 42.5,
			wantAvail:   QuotaAvailable,
		},
		{
			name: "top-level summary percentage is the fallback",
			budgetBody:  `{"api_budget":{"initial_budget":30,"usage_percentage":12.5,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":30,"used":1.87,"resets_at":"` + mistralTestResetAt + `"}]}}`,
			wantPercent: 12.5,
			wantAvail:   QuotaAvailable,
		},
		{
			name: "arithmetic fallback when no percentage is reported anywhere",
			budgetBody:  `{"api_budget":{"initial_budget":30,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":30,"used":1.87,"resets_at":"` + mistralTestResetAt + `"}]}}`,
			wantPercent: 1.87 / 30 * 100,
			wantUsedSet: true,
			wantAvail:   QuotaAvailable,
		},
		{
			name: "100% reported exhausts regardless of used/amount ratio",
			budgetBody:  `{"api_budget":{"initial_budget":30,"usage_percentage":100,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":30,"used":1.87,"usage_percentage":100,"resets_at":"` + mistralTestResetAt + `"}]}}`,
			wantPercent: 100,
			wantAvail:   QuotaUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralStub()
			doer.bodies["/v1/billing/budget"] = []byte(tc.budgetBody)
			src, _ := mistralTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			w := mistralFindWindow(snap.Windows, mistralBudgetWindowName)
			if w == nil {
				t.Fatal("missing budget window")
			}
			if (w.Used != nil) != tc.wantUsedSet {
				t.Fatalf("used=%v want set=%v (reported percentage leaves Used unset)", w.Used, tc.wantUsedSet)
			}
			if w.UsagePercent == nil || math.Abs(*w.UsagePercent-tc.wantPercent) > 1e-9 {
				t.Fatalf("usage percent=%v want %v", w.UsagePercent, tc.wantPercent)
			}
			// Remaining must be the complement of the reported percentage.
			rem := w.Remaining()
			if rem == nil || math.Abs(*rem-(100-tc.wantPercent)/100) > 1e-9 {
				t.Fatalf("remaining=%v want %v", rem, (100-tc.wantPercent)/100)
			}
			if snap.Availability != tc.wantAvail {
				t.Fatalf("availability=%s want %s", snap.Availability, tc.wantAvail)
			}
		})
	}
}

// --- Availability and conditions -------------------------------------------

func TestMistralAvailabilitySemantics(t *testing.T) {
	t.Run("blocked api", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":null,"api_keys":[],"blocked":{"api":{"reason":"spend_limit_reached","message":"hostile message never persisted","limit":null},"vibe":null}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionKeyBlocked {
			t.Fatalf("availability=%s condition=%q want unavailable/key blocked", snap.Availability, snap.Condition)
		}
		if snap.Status != SourceFresh {
			t.Fatalf("blocked state is a successful observation, status=%s", snap.Status)
		}
	})

	t.Run("reached limit disables with in overage", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":50,"product":"api","used":50,"reached":true}]},"api_keys":[],"blocked":{"api":null}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionInOverage {
			t.Fatalf("availability=%s condition=%q", snap.Availability, snap.Condition)
		}
	})

	t.Run("used beyond amount treated as reached", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":50,"product":"api","used":55}]},"api_keys":[],"blocked":{"api":null}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionInOverage {
			t.Fatalf("availability=%s condition=%q", snap.Availability, snap.Condition)
		}
	})

	t.Run("fixed limit without resets_at and reached disables", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":20,"product":"all","used":20,"reached":true,"resets_at":null}]},"api_keys":[],"blocked":{"api":null}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionInOverage {
			t.Fatalf("availability=%s condition=%q", snap.Availability, snap.Condition)
		}
	})

	t.Run("budget exhaustion disables regardless of PAYG and publishes the window", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":100,"payg_enabled":true,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":100,"used":100,"usage_percentage":100,"resets_at":"` + mistralTestResetAt + `"}]}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionInOverage {
			t.Fatalf("availability=%s condition=%q", snap.Availability, snap.Condition)
		}
		w := mistralFindWindow(snap.Windows, mistralBudgetWindowName)
		if w == nil {
			t.Fatal("exhausted budget window must be published")
		}
		if rem := w.Remaining(); rem == nil || *rem != 0 {
			t.Fatalf("exhausted window remaining=%v want 0", rem)
		}
		if got := snap.Class(); got != ClassExhausted {
			t.Fatalf("class=%s want exhausted", got)
		}
	})

	t.Run("vibe budget and vibe limits are ignored", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":1,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":100,"used":1,"usage_percentage":1,"resets_at":"` + mistralTestResetAt + `"}]},"vibe_budget":{"initial_budget":10,"usage_percentage":100,"reset_at":"` + mistralTestResetAt + `"}}`)
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":10,"product":"vibe_code","used":10,"reached":true},{"amount":10,"product":"vibe_work","used":10,"reached":true}]},"api_keys":[{"limits":[{"amount":10,"product":"ai_studio","products":["vibe_code"],"used":10,"reached":true}]}],"blocked":{"api":null,"vibe":{"reason":"vibe-blocked"}}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaAvailable || snap.Condition != "" {
			t.Fatalf("vibe-only signals must not disable: availability=%s condition=%q", snap.Availability, snap.Condition)
		}
	})

	t.Run("products containing api are applicable", func(t *testing.T) {
		doer := mistralStub()
		doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":10,"product":"agents","products":["api","agents"],"used":10,"reached":true}]},"api_keys":[],"blocked":{"api":null}}`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if snap.Availability != QuotaUnavailable || snap.Condition != ConditionInOverage {
			t.Fatalf("availability=%s condition=%q", snap.Availability, snap.Condition)
		}
	})
}

// --- Malformed payloads fail closed ----------------------------------------

func TestMistralMalformedPayloads(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*mistralStubTransport)
	}{
		{"api_budget null", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{"api_budget":null}`)
		}},
		{"api_budget absent", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{}`)
		}},
		{"budget invalid json", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{oops`)
		}},
		{"budget numeric type violation", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":"100","usage_percentage":1}}`)
		}},
		{"budget used exceeds amount", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":110,"windows":[{"name":"month","amount":100,"used":120}]}}`)
		}},
		{"budget negative amount", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":-5,"usage_percentage":10,"reset_at":"` + mistralTestResetAt + `"}}`)
		}},
		{"duplicate month usage conflict", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":10,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"month","amount":100,"used":1,"usage_percentage":99,"resets_at":"` + mistralTestResetAt + `"}]}}`)
		}},
		{"limits invalid json", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/spending-limits/me"] = []byte(`{nope`)
		}},
		{"limit numeric type violation", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":"100","product":"api","used":1}]},"blocked":{"api":null}}`)
		}},
		{"limit invalid period_count", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":10,"period":"day","period_count":0,"product":"api","used":1}]},"blocked":{"api":null}}`)
		}},
		{"limit period_count overflow", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"amount":10,"period":"week","period_count":100000000000,"product":"api","used":1}]},"blocked":{"api":null}}`)
		}},
		{"limits empty body", func(d *mistralStubTransport) {
			d.bodies["/v1/billing/spending-limits/me"] = []byte(``)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralStub()
			tc.mutate(doer)
			src, _ := mistralTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			// A single section failure returns a partial snapshot without an
			// error (the poller replaces last-good with it); the sanitized
			// section diagnostic travels on the snapshot.
			if err != nil {
				t.Fatalf("single-section failure must not error, got %v", err)
			}
			if snap.Status != SourcePartial {
				t.Fatalf("status=%s want partial", snap.Status)
			}
			if snap.Error == "" {
				t.Fatal("partial snapshot must carry the sanitized section diagnostic")
			}
		})
	}
}

// --- Non-2xx and transport errors ------------------------------------------

func TestMistralErrorMessages(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		contains string
	}{
		{"401", http.StatusUnauthorized, "authentication failed"},
		{"403", http.StatusForbidden, "authentication failed"},
		{"429", http.StatusTooManyRequests, "rate limited"},
		{"500", http.StatusInternalServerError, "HTTP 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := mistralStub()
			doer.codes["/v1/billing/budget"] = tc.code
			src, _ := mistralTestSource(t, doer)
			snap, err := src.Fetch(context.Background())
			if err != nil || snap.Status != SourcePartial {
				t.Fatalf("snapshot=%+v err=%v want partial without error", snap, err)
			}
			if !strings.Contains(snap.Error, tc.contains) {
				t.Fatalf("error=%q want sanitized %q message", snap.Error, tc.contains)
			}
			if snap.Availability != QuotaAvailable {
				t.Fatalf("limits section still succeeds: availability=%s", snap.Availability)
			}
		})
	}

	t.Run("transport error is sanitized", func(t *testing.T) {
		doer := mistralStub()
		doer.errs["/v1/billing/budget"] = fmt.Errorf(`Get "https://user:hunter2@api.mistral.ai/v1/billing/budget": connection refused`)
		src, _ := mistralTestSource(t, doer)
		snap, err := src.Fetch(context.Background())
		if err != nil || snap.Status != SourcePartial {
			t.Fatalf("snapshot=%+v err=%v want partial without error", snap, err)
		}
		for _, prohibited := range []string{"hunter2", "user:"} {
			if strings.Contains(snap.Error, prohibited) {
				t.Fatalf("error leaks %q: %q", prohibited, snap.Error)
			}
		}
	})
}

// --- Sanitization: hostile provider strings and secrets never persist ------

func TestMistralSnapshotSanitization(t *testing.T) {
	doer := mistralStub()
	doer.bodies["/v1/billing/budget"] = []byte(`{"api_budget":{"initial_budget":100,"usage_percentage":5,"reset_at":"` + mistralTestResetAt + `","windows":[{"name":"5h-hostile <script>","reason":"hostile reason","message":"hostile message","amount":100,"used":5,"usage_percentage":5,"resets_at":"` + mistralTestResetAt + `"}]}}`)
	doer.bodies["/v1/billing/spending-limits/me"] = []byte(`{"user":{"limits":[{"id":"limit-id-hostile","amount":10,"product":"api","used":1,"resets_at":"` + mistralTestResetAt + `"}]},"api_keys":[{"api_key_id":"key-id-hostile","user_group_id":"group-id-hostile","limits":[{"id":"key-limit-id-hostile","amount":20,"product":"api","used":2}]}],"blocked":{"api":{"reason":"spend_limit_x","message":"hostile blocked message","limit":{"amount":5}},"vibe":null}}`)
	src, _ := mistralTestSource(t, doer)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	persisted := fmt.Sprintf("%+v", snap)
	marshaled, merr := json.Marshal(snap)
	if merr != nil {
		t.Fatalf("marshal snapshot: %v", merr)
	}
	for _, prohibited := range []string{
		"5h-hostile", "hostile reason", "hostile message", "hostile blocked message",
		"limit-id-hostile", "key-id-hostile", "group-id-hostile", "key-limit-id-hostile",
		mistralTestKeySecret, "spend_limit_x",
	} {
		if strings.Contains(persisted, prohibited) || strings.Contains(string(marshaled), prohibited) {
			t.Fatalf("snapshot persists prohibited %q", prohibited)
		}
	}
	for _, w := range snap.Windows {
		if w.Name != mistralBudgetWindowName && w.Name != mistralLimitWindowName {
			t.Fatalf("window name %q is not adapter-fixed", w.Name)
		}
	}
}

// --- Evidence ages never gate runtime --------------------------------------

func TestMistralEvidenceAgeDoesNotBlockValidRequests(t *testing.T) {
	for _, contract := range []struct {
		name  string
		build func(time.Time) Evidence
	}{{"budget", MistralBudgetEvidence}, {"spending-limits", MistralSpendingLimitsEvidence}} {
		t.Run(contract.name, func(t *testing.T) {
			deadline := contract.build(time.Time{}).ReviewBy
			for _, now := range []time.Time{deadline, deadline.AddDate(100, 0, 0)} {
				doer := mistralStub()
				reg := NewEvidenceRegistry()
				reg.Register(MistralBudgetEvidence(now))
				reg.Register(MistralSpendingLimitsEvidence(now))
				src := NewMistralSource("m", &BoundedClient{Transport: doer}, &fakeResolver{val: mistralTestKeySecret}, reg, now)
				if snap, err := src.Fetch(context.Background()); err != nil || snap.Status != SourceFresh || len(doer.calls) != 2 {
					t.Fatalf("at %s: snapshot=%+v calls=%d err=%v", now.Format("2006"), snap, len(doer.calls), err)
				}
			}
		})
	}
}
