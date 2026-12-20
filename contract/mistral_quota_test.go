package contract

// Mistral Beta Billing contract suite: the two mandatory evidence records,
// the synthetic fixtures, and the acceptance tests replaying the fixtures
// through the real quota.MistralSource adapter. Everything here is synthetic
// and secret-free; the suite never targets live configuration.

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/quota"
)

// TestReleaseEvidenceRequiresBothMistralContracts proves release validation
// is metadata-driven for mistral: each of the two mandatory contracts alone
// is incomplete, and only both together validate fresh.
func TestReleaseEvidenceRequiresBothMistralContracts(t *testing.T) {
	now := time.Now()
	budget := quota.MistralBudgetEvidence(now)
	limits := quota.MistralSpendingLimitsEvidence(now)

	build := func(records ...quota.Evidence) *quota.EvidenceRegistry {
		reg := quota.NewEvidenceRegistry()
		for _, r := range records {
			reg.Register(r)
		}
		return reg
	}

	cases := []struct {
		name      string
		reg       *quota.EvidenceRegistry
		wantFresh bool
	}{
		{"both contracts", build(budget, limits), true},
		{"budget only", build(budget), false},
		{"spending limits only", build(limits), false},
		{"none", build(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statuses := quota.ValidateRelease(tc.reg, []string{"mistral"}, now)
			if len(statuses) != 2 {
				t.Fatalf("statuses=%+v want the two mandatory mistral contracts", statuses)
			}
			valid := true
			for _, s := range statuses {
				if s.State != quota.EvidenceFresh {
					valid = false
				}
			}
			if valid != tc.wantFresh {
				t.Fatalf("statuses=%+v want release valid=%v", statuses, tc.wantFresh)
			}
		})
	}
}

// mistralContractTransport answers Mistral's two endpoint paths with canned
// fixture bytes.
type mistralContractTransport struct {
	bodies map[string][]byte
}

func (t *mistralContractTransport) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(t.bodies[req.URL.Path])),
		Header:     http.Header{},
	}, nil
}

// mistralContractResolver returns a synthetic API key (no real secrets).
type mistralContractResolver struct{}

func (r *mistralContractResolver) Resolve(quota.CredentialRef) (string, error) {
	return "synthetic-mistral-key", nil
}

func loadMistralFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("testdata", "quota", "mistral", name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return b
}

func newMistralFixtureSource(t *testing.T) *quota.MistralSource {
	t.Helper()
	reg := quota.NewEvidenceRegistry()
	reg.Register(quota.MistralBudgetEvidence(contractNow))
	reg.Register(quota.MistralSpendingLimitsEvidence(contractNow))
	client := &quota.BoundedClient{
		Transport: &mistralContractTransport{bodies: map[string][]byte{
			"/v1/billing/budget":             loadMistralFixture(t, "budget.json"),
			"/v1/billing/spending-limits/me": loadMistralFixture(t, "spending_limits.json"),
		}},
		Timeout:      time.Second,
		MaxBodyBytes: 1 << 20,
	}
	return quota.NewMistralSource("mistral-acct1", client, &mistralContractResolver{}, reg, contractNow)
}

func TestMistralContractFixtures(t *testing.T) {
	src := newMistralFixtureSource(t)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.Status != quota.SourceFresh {
		t.Fatalf("status = %s, want fresh", snap.Status)
	}
	if snap.Availability != quota.QuotaAvailable {
		t.Fatalf("availability = %s, want available", snap.Availability)
	}
	if snap.MappingID != "mistral-acct1" {
		t.Fatalf("mapping id = %q, want the enrolled provider mapping id", snap.MappingID)
	}

	// Budget window: authoritative month window; the reported
	// usage_percentage drives usage and remaining quota (raw amounts are
	// validated but never replace it, so Used stays unset), no invented
	// calendar Period, reset published.
	budget := contractFindWindow(snap.Windows, "budget-month")
	if budget == nil {
		t.Fatal("missing budget-month window")
	}
	if budget.Used != nil || budget.Limit == nil || *budget.Limit != 30 {
		t.Fatalf("budget window = %+v, want Used unset with Limit 30 (reported percentage drives)", budget)
	}
	if budget.UsagePercent == nil || *budget.UsagePercent != 42.5 {
		t.Fatalf("budget usage percent = %v, want the reported 42.5", budget.UsagePercent)
	}
	if rem := budget.Remaining(); rem == nil || math.Abs(*rem-0.575) > 1e-9 {
		t.Fatalf("budget remaining = %v, want 0.575 (complement of the reported percentage)", rem)
	}
	if budget.Period == nil || *budget.Period != 31*24*time.Hour {
		t.Fatalf("budget period = %v, want the assumed month (31 days to 2027-01-01)", budget.Period)
	}
	if budget.ResetAt == nil || !budget.ResetAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("budget reset = %v", budget.ResetAt)
	}

	// Spending-limit windows: API-applicable limits only, with effective
	// durations (day → 24h; week × 2 → 14d) and published resets.
	var limitWindows []*quota.QuotaWindow
	for i := range snap.Windows {
		if snap.Windows[i].Name == "spending-limit" {
			limitWindows = append(limitWindows, &snap.Windows[i])
		}
	}
	if len(limitWindows) != 2 {
		t.Fatalf("spending-limit windows = %d, want 2", len(limitWindows))
	}
	day, week := limitWindows[0], limitWindows[1]
	if day.Period == nil || *day.Period != 24*time.Hour {
		t.Fatalf("day limit period = %v, want 24h", day.Period)
	}
	if week.Period == nil || *week.Period != 14*24*time.Hour {
		t.Fatalf("week limit period = %v, want 14d", week.Period)
	}

	// The generic reset anchor prefers the longest qualifying period: the
	// budget's assumed 31-day month now outranks the 14-day limit.
	anchor := snap.NextResetAt()
	if anchor == nil || !anchor.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("reset anchor = %v, want the budget month reset", anchor)
	}
}

// TestMistralContractFixturesAreSecretFree asserts the committed fixture
// files contain no bearer tokens, account-like identifiers beyond the
// all-zero placeholders, or key/value secrets.
func TestMistralContractFixturesAreSecretFree(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("testdata", "quota", "mistral"))
	if err != nil {
		t.Fatalf("read fixture dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		body := loadMistralFixture(t, e.Name())
		if secretPattern.MatchString(string(body)) {
			t.Fatalf("fixture %s contains a secret pattern", e.Name())
		}
	}
}
