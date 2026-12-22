// mistral_vibe.go implements the Mistral Vibe provider-only quota adapter.
//
// The Vibe family rides the same two read-only Beta Billing endpoints as the
// API family — GET /v1/billing/budget and GET
// /v1/billing/spending-limits/me — authenticated with the same
// MISTRAL_API_KEY bearer credential (operator decision, 2026-12-22: same
// Mistral account). Where the mistral adapter decodes the API-key family,
// this adapter decodes the Vibe family and ignores the API family entirely:
//
//   - vibe_budget is the budget observation; api_budget is never decoded.
//     When the envelope carries windows, the shared budget semantics apply
//     unchanged (first "month" window authoritative, top-level summary
//     cross-checked duplicate at the 0.05 tolerance); the observed fixture
//     shape carries no windows and the top-level summary is then the
//     observation. The reported usage_percentage drives usage, remaining,
//     and exhaustion. The vibe budget month is assumed to start one calendar
//     month before reset_at (the same operator decision as the API budget),
//     giving the window a real Period that drives the pace signal and can
//     anchor the quota cycle.
//   - Spending limits are filtered to Vibe-applicable products: the
//     universal "all" product, or any product in the vibe family (the
//     observed family shares the "vibe" prefix: vibe, vibe_code, vibe_work).
//     API-only limits are excluded.
//   - blocked.vibe non-null means Vibe requests are refused now; blocked.api
//     is ignored.
//
// Availability precedence mirrors the mistral adapter exactly:
//
//  1. blocked.vibe non-null        → unavailable, "key blocked"
//  2. any Vibe-applicable limit that is reached (including fixed
//     non-resetting limits, and used > amount arithmetic)
//     → unavailable, "in overage"
//  3. vibe budget ≥ 100% used      → unavailable, "in overage", with the
//     exhausted budget window published (remaining 0)
//  4. otherwise                    → available with usable windows
//
// Both endpoints are always attempted independently on every fetch — a
// failure of one never suppresses the other's attempt — and one usable
// section is SourcePartial, two is SourceFresh, and no usable signal from
// either is SourceFailed.
//
// Window names are adapter-fixed ("vibe-budget", "vibe-spending-limit");
// provider-supplied names, blocked reasons/messages, limit and key IDs, and
// user-group IDs are never decoded into observable fields.
//
// Credentials are transient: MISTRAL_API_KEY is resolved once per fetch,
// attached as a Bearer header to both requests, and discarded. Evidence,
// configuration, or credential failure makes zero HTTP requests. No key,
// account identity, raw response body, or auth header is persisted, logged,
// or returned.
package quota

import (
	"net/http"
	"strings"
	"time"
)

const (
	// The Vibe family shares the mistral adapter's endpoints and
	// credential; the constants below are adapter-owned identity only.
	mistralVibeProviderName = "mistral-vibe"

	// MistralVibeSpendingLimitsContract is the second mandatory evidence
	// contract under the mistral-vibe provider key. The budget contract is
	// the adapter's registry default (empty contract id).
	MistralVibeSpendingLimitsContract = "spending_limits"

	// Adapter-fixed window names for the Vibe family.
	mistralVibeBudgetWindowName = "vibe-budget"
	mistralVibeLimitWindowName  = "vibe-spending-limit"
)

// mistralVibeEvidenceRecordedAt is the release-owned date the Vibe family
// contracts were last reviewed. The endpoints are Preview/Beta with
// documented internal inconsistencies, so the review cadence is quarterly.
// The dates do not renew on construction.
func mistralVibeEvidenceRecordedAt() time.Time {
	return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
}

// MistralVibeBudgetEvidence returns the mandatory Vibe budget contract
// evidence.
func MistralVibeBudgetEvidence(_ time.Time) Evidence {
	return Evidence{
		Provider:   mistralVibeProviderName,
		Endpoint:   mistralBudgetEndpoint,
		Method:     http.MethodGet,
		AuthType:   "bearer-api-key",
		SchemaNote: "vibe_budget with initial_budget, usage_percentage 0-100, and required reset_at; when windows are present the shared budget semantics apply (first month window authoritative, top-level summary a cross-checked duplicate at 0.05 tolerance, reported percentage drives usage/remaining/exhaustion), and the observed shape carries no windows so the top-level summary is the observation; the vibe budget month is assumed to start one calendar month before reset_at (operator decision) giving the window a real Period; api_budget is ignored; Beta endpoint reviewed quarterly",
		FixturePath: "contract/testdata/quota/mistral-vibe/budget.json",
		RecordedAt:  mistralVibeEvidenceRecordedAt(),
		ReviewBy:    mistralVibeEvidenceRecordedAt().AddDate(0, 3, 0), // quarterly Beta review
	}
}

// MistralVibeSpendingLimitsEvidence returns the mandatory spending-limits
// contract evidence for the Vibe family.
func MistralVibeSpendingLimitsEvidence(_ time.Time) Evidence {
	return Evidence{
		Provider:    mistralVibeProviderName,
		ContractID:  MistralVibeSpendingLimitsContract,
		Endpoint:    mistralSpendingLimitsEndpoint,
		Method:      http.MethodGet,
		AuthType:    "bearer-api-key",
		SchemaNote:  "user.limits and api_keys[].limits filtered to Vibe-applicable products (product all, or any product with the vibe prefix — observed vibe, vibe_code, vibe_work — in product or products); nullable blocked.vibe object; api-only limits and blocked.api are ignored; per-limit amount/used/period/period_count/product(s)/reached/resets_at; reason/message/id fields are never persisted; Beta endpoint reviewed quarterly",
		FixturePath: "contract/testdata/quota/mistral-vibe/spending_limits.json",
		RecordedAt:  mistralVibeEvidenceRecordedAt(),
		ReviewBy:    mistralVibeEvidenceRecordedAt().AddDate(0, 3, 0), // quarterly Beta review
	}
}

// mistralVibeBillingSpec is the Vibe family: the same wire contract as the
// API family, decoded from the vibe_budget envelope and vibe-side limit and
// block fields.
var mistralVibeBillingSpec = mistralBillingSpec{
	providerName:     mistralVibeProviderName,
	errorPrefix:      "mistral-vibe",
	budgetKey:        "vibe_budget",
	blockedKey:       "vibe",
	budgetWindowName: mistralVibeBudgetWindowName,
	limitWindowName:  mistralVibeLimitWindowName,
	limitApplies:     mistralVibeLimitApplies,
}

// mistralVibeLimitApplies reports whether a limit counts Vibe usage: the
// universal product, or any product in the vibe family. The observed family
// shares the "vibe" prefix (vibe, vibe_code, vibe_work), so prefix membership
// tracks the family without enumerating it; API-only products are excluded.
func mistralVibeLimitApplies(l mistralLimitWire) bool {
	applies := func(p string) bool {
		return p == "all" || strings.HasPrefix(p, "vibe")
	}
	if l.Product != nil && applies(*l.Product) {
		return true
	}
	for _, p := range l.Products {
		if applies(p) {
			return true
		}
	}
	return false
}

// NewMistralVibeSource constructs a Mistral billing source observing the
// Vibe family: the same type and fetch path as the mistral adapter, pointed
// at vibe_budget, blocked.vibe, and Vibe-applicable limits. Construction
// never registers or refreshes evidence.
func NewMistralVibeSource(mappingID string, client *BoundedClient, creds CredentialResolver, reg *EvidenceRegistry, now time.Time) *MistralSource {
	src := NewMistralSource(mappingID, client, creds, reg, now)
	src.spec = mistralVibeBillingSpec
	return src
}
