package contract

// Mistral Vibe contract suite: the two mandatory evidence records, the
// synthetic fixtures, and the acceptance tests replaying the fixtures through
// the real vibe-family MistralSource. Everything here is synthetic and
// secret-free; the suite never targets live configuration. The vibe family
// shares the mistral adapter's endpoints and transport stubs; only the
// decoded family differs.

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/quota"
)

// TestReleaseEvidenceRequiresBothMistralVibeContracts proves release
// validation is metadata-driven for mistral-vibe: each of the two mandatory
// contracts alone is incomplete, and only both together validate fresh.
func TestReleaseEvidenceRequiresBothMistralVibeContracts(t *testing.T) {
	now := time.Now()
	budget := quota.MistralVibeBudgetEvidence(now)
	limits := quota.MistralVibeSpendingLimitsEvidence(now)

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
			statuses := quota.ValidateRelease(tc.reg, []string{"mistral-vibe"}, now)
			if len(statuses) != 2 {
				t.Fatalf("statuses=%+v want the two mandatory mistral-vibe contracts", statuses)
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

func loadMistralVibeFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("testdata", "quota", "mistral-vibe", name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return b
}

func newMistralVibeFixtureSource(t *testing.T) *quota.MistralSource {
	t.Helper()
	reg := quota.NewEvidenceRegistry()
	reg.Register(quota.MistralVibeBudgetEvidence(contractNow))
	reg.Register(quota.MistralVibeSpendingLimitsEvidence(contractNow))
	client := &quota.BoundedClient{
		Transport: &mistralContractTransport{bodies: map[string][]byte{
			"/v1/billing/budget":             loadMistralVibeFixture(t, "budget.json"),
			"/v1/billing/spending-limits/me": loadMistralVibeFixture(t, "spending_limits.json"),
		}},
		Timeout:      time.Second,
		MaxBodyBytes: 1 << 20,
	}
	return quota.NewMistralVibeSource("local-vibe", client, &mistralContractResolver{}, reg, contractNow)
}

func TestMistralVibeContractFixtures(t *testing.T) {
	src := newMistralVibeFixtureSource(t)
	snap, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.Status != quota.SourceFresh {
		t.Fatalf("status = %s, want fresh", snap.Status)
	}
	// The api-only reached limit and the exhausted api_budget in the
	// fixtures must not disable the vibe family.
	if snap.Availability != quota.QuotaAvailable {
		t.Fatalf("availability = %s, want available", snap.Availability)
	}
	if snap.MappingID != "local-vibe" {
		t.Fatalf("mapping id = %q, want the enrolled provider mapping id", snap.MappingID)
	}

	// Vibe budget window: the top-level summary is the observation (the
	// observed vibe_budget shape carries no windows); the reported
	// usage_percentage drives usage and remaining quota, Used stays unset,
	// and the budget month is assumed to start one calendar month before
	// reset_at (Dec 1 → Jan 1 = 31 days). api_budget is never decoded.
	budget := contractFindWindow(snap.Windows, "vibe-budget")
	if budget == nil {
		t.Fatal("missing vibe-budget window")
	}
	if budget.Used != nil || budget.Limit == nil || *budget.Limit != 50 {
		t.Fatalf("budget window = %+v, want Used unset with Limit 50 (reported percentage drives)", budget)
	}
	if budget.UsagePercent == nil || *budget.UsagePercent != 10 {
		t.Fatalf("budget usage percent = %v, want the reported 10", budget.UsagePercent)
	}
	if rem := budget.Remaining(); rem == nil || math.Abs(*rem-0.9) > 1e-9 {
		t.Fatalf("budget remaining = %v, want 0.9 (complement of the reported percentage)", rem)
	}
	if budget.Period == nil || *budget.Period != 31*24*time.Hour {
		t.Fatalf("budget period = %v, want the assumed month (31 days to 2027-01-01)", budget.Period)
	}
	if budget.ResetAt == nil || !budget.ResetAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("budget reset = %v", budget.ResetAt)
	}
	if contractFindWindow(snap.Windows, "budget-month") != nil {
		t.Fatal("api_budget leaked into the vibe snapshot")
	}

	// Spending-limit windows: Vibe-applicable limits only — the vibe_code
	// day limit (24h) and the universal week×2 limit (14d). The reached
	// api-only limit is excluded.
	var limitWindows []*quota.QuotaWindow
	for i := range snap.Windows {
		if snap.Windows[i].Name == "vibe-spending-limit" {
			limitWindows = append(limitWindows, &snap.Windows[i])
		}
	}
	if len(limitWindows) != 2 {
		t.Fatalf("vibe spending-limit windows = %d, want 2", len(limitWindows))
	}
	day, week := limitWindows[0], limitWindows[1]
	if day.Period == nil || *day.Period != 24*time.Hour {
		t.Fatalf("vibe day limit period = %v, want 24h", day.Period)
	}
	if week.Period == nil || *week.Period != 14*24*time.Hour {
		t.Fatalf("vibe week limit period = %v, want 14d", week.Period)
	}

	// The generic reset anchor prefers the longest qualifying period: the
	// budget's assumed 31-day month outranks the 14-day limit.
	anchor := snap.NextResetAt()
	if anchor == nil || !anchor.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("reset anchor = %v, want the vibe budget month reset", anchor)
	}
}

// TestMistralVibeContractFixturesAreSecretFree asserts the committed fixture
// files contain no bearer tokens, account-like identifiers beyond the
// all-zero placeholders, or key/value secrets.
func TestMistralVibeContractFixturesAreSecretFree(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("testdata", "quota", "mistral-vibe"))
	if err != nil {
		t.Fatalf("read fixture dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		body := loadMistralVibeFixture(t, e.Name())
		if secretPattern.MatchString(string(body)) {
			t.Fatalf("fixture %s contains a secret pattern", e.Name())
		}
	}
}
