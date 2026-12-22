// mistral.go implements the Mistral provider-only quota adapter.
//
// Mistral exposes two read-only Beta Billing endpoints for the standard
// Studio/API key family: GET /v1/billing/budget (the included API budget and
// its month window) and GET /v1/billing/spending-limits/me (the caller-scoped
// spending limits plus the shared-limit block state). Both endpoints are
// attempted independently on every fetch — a failure of one never suppresses
// the other's attempt — and the snapshot combines whatever usable signal each
// section produced: one usable section is SourcePartial, two is SourceFresh,
// and no usable signal from either is SourceFailed.
//
// Only the API key family is observed. Vibe budgets (vibe_budget and its
// windows) and Vibe-product spending limits are ignored, and payg_enabled is
// deliberately not parsed: under the unchanged gate math it cannot change any
// observable output. Budget exhaustion therefore always disables the provider
// — the documented PAYG blind spot (prepaid balance and the monthly overage
// cap are not exposed by these endpoints) is accepted plan scope, not an
// oversight.
//
// Availability is adapter-derived, not the codex window-only helper:
//
//  1. blocked.api non-null        → unavailable, "key blocked"
//  2. any API-applicable limit that is reached (including fixed
//     non-resetting limits, and used > amount arithmetic)
//     → unavailable, "in overage"
//  3. included budget ≥ 100% used → unavailable, "in overage", with the
//     exhausted budget window published (remaining 0) — regardless of
//     PAYG state
//  4. otherwise                   → available with usable windows
//
// The observed budget payload duplicates the month as a top-level summary and
// as windows[0]. The parser's authoritative selection is the first window
// named "month" (falling back to the top-level summary when no month window
// exists); a month window whose usage_percentage conflicts with the top-level
// summary beyond provider rounding tolerance is malformed and fails the
// budget section closed. The reported usage_percentage drives the published
// window: the month window's percentage wins, the top-level summary
// percentage is the fallback when the month window reports none, and the
// used/amount arithmetic is the last resort. When a percentage is reported,
// the raw amounts are validated but Used stays unset, so Remaining()
// consumes UsagePercent and the reported percentage drives the remaining
// quota and budget exhaustion.
//
// Provider-supplied strings are never copied into snapshots: window names are
// adapter-fixed, and blocked reasons/messages, limit and key IDs, and
// user-group IDs are never decoded into observable fields. Resets are
// published only when present and parseable. The budget window's calendar
// month length is not reported by the endpoint; per operator decision it is
// assumed to start one calendar month before resets_at, giving the budget
// window a real Period that drives the pace signal and can anchor the quota
// cycle. Spending-limit windows publish periods only for well-defined
// minute/hour/day/week × period_count definitions; calendar month/year limit
// windows still carry no Period.
//
// Credentials are transient: MISTRAL_API_KEY is resolved once per fetch,
// attached as a Bearer header to both requests, and discarded. Evidence,
// configuration, or credential failure makes zero HTTP requests. No key,
// account identity, raw response body, or auth header is persisted, logged,
// or returned.
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

const (
	mistralBudgetEndpoint         = "https://api.mistral.ai/v1/billing/budget"
	mistralSpendingLimitsEndpoint = "https://api.mistral.ai/v1/billing/spending-limits/me"
	mistralProviderName           = "mistral"
	mistralAPIKeyEnv              = "MISTRAL_API_KEY"

	// MistralSpendingLimitsContract is the second mandatory evidence
	// contract under the mistral provider key. The budget contract is the
	// adapter's registry default (empty contract id).
	MistralSpendingLimitsContract = "spending_limits"

	// Adapter-fixed window names. Provider-supplied window names ("5h",
	// "month", reasons, messages) are never copied into snapshots.
	mistralBudgetWindowName = "budget-month"
	mistralLimitWindowName  = "spending-limit"
)

// mistralEvidenceRecordedAt is the release-owned date the Mistral Beta
// Billing contracts were last reviewed. The endpoints are Preview/Beta with
// documented internal inconsistencies, so the review cadence is quarterly.
// The dates do not renew on construction.
func mistralEvidenceRecordedAt() time.Time {
	return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
}

// MistralBudgetEvidence returns the mandatory budget contract evidence.
func MistralBudgetEvidence(_ time.Time) Evidence {
	return Evidence{
		Provider:    mistralProviderName,
		Endpoint:    mistralBudgetEndpoint,
		Method:      http.MethodGet,
		AuthType:    "bearer-api-key",
		SchemaNote:  "api_budget with initial_budget, usage_percentage 0-100, required reset_at, and windows; the first month window (amount/used/usage_percentage/resets_at) is authoritative, its reported usage_percentage drives usage/remaining/exhaustion with the top-level summary percentage as fallback and used/amount arithmetic last, and the top-level month summary is a cross-checked duplicate; the budget month is assumed to start one calendar month before resets_at (operator decision) giving the window a real Period; vibe_budget is ignored; Beta endpoint reviewed quarterly",
		FixturePath: "contract/testdata/quota/mistral/budget.json",
		RecordedAt:  mistralEvidenceRecordedAt(),
		ReviewBy:    mistralEvidenceRecordedAt().AddDate(0, 3, 0), // quarterly Beta review
	}
}

// MistralSpendingLimitsEvidence returns the mandatory spending-limits
// contract evidence.
func MistralSpendingLimitsEvidence(_ time.Time) Evidence {
	return Evidence{
		Provider:    mistralProviderName,
		ContractID:  MistralSpendingLimitsContract,
		Endpoint:    mistralSpendingLimitsEndpoint,
		Method:      http.MethodGet,
		AuthType:    "bearer-api-key",
		SchemaNote:  "user.limits and api_keys[].limits (owner and current key only) filtered to API-applicable products (product all/api or products containing api); nullable blocked.api object; per-limit amount/used/period/period_count/product(s)/reached/resets_at; reason/message/id fields are never persisted; Beta endpoint reviewed quarterly",
		FixturePath: "contract/testdata/quota/mistral/spending_limits.json",
		RecordedAt:  mistralEvidenceRecordedAt(),
		ReviewBy:    mistralEvidenceRecordedAt().AddDate(0, 3, 0), // quarterly Beta review
	}
}

// MistralSource polls Mistral's Beta Billing endpoints behind the evidence
// gate. It satisfies the QuotaSource interface; the HTTP transport is
// injectable for tests and credentials are resolved transiently, never
// retained.
type MistralSource struct {
	mappingID   string
	Client      *BoundedClient
	Credentials CredentialResolver
	Evidence    *EvidenceRegistry
	Now         func() time.Time

	// spec selects the billing family this source observes: the API family
	// (mistral adapter) or the Vibe family (mistral-vibe adapter). Nil/zero
	// defaults to the API family for hand-constructed sources.
	spec mistralBillingSpec
}

// NewMistralSource constructs a source consulting the supplied release-owned
// evidence registry. Construction never registers or refreshes evidence.
func NewMistralSource(mappingID string, client *BoundedClient, creds CredentialResolver, reg *EvidenceRegistry, now time.Time) *MistralSource {
	if reg == nil {
		reg = NewEvidenceRegistry()
	}
	return &MistralSource{
		mappingID:   mappingID,
		Client:      client,
		Credentials: creds,
		Evidence:    reg,
		Now:         func() time.Time { return now },
		spec:        mistralAPISpec,
	}
}

func (m *MistralSource) MappingID() string { return m.mappingID }

func (m *MistralSource) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// billingSpec returns the source's billing family spec, defaulting to the
// API family when the source was built without one.
func (m *MistralSource) billingSpec() mistralBillingSpec {
	if m.spec.providerName == "" {
		return mistralAPISpec
	}
	return m.spec
}

// cleanMistralKey trims whitespace and strips one layer of matching
// surrounding quotes (the same leniency cleanNeuralwattKey applies) without
// ever persisting or logging the value.
func cleanMistralKey(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		first, last := v[0], v[len(v)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			v = strings.TrimSpace(v[1 : len(v)-1])
		}
	}
	return v
}

// Status reports whether this source is supported: both mandatory contracts
// must have fresh evidence, per the adapter's contract metadata. Absent or
// incomplete evidence fails closed with the registry's sanitized diagnostic.
func (m *MistralSource) Status() SupportStatus {
	name := m.billingSpec().providerName
	def, ok := AdapterDefinitionFor(name)
	if !ok {
		return SupportStatus{
			Supported: false,
			Reason:    "provider " + name + " has no recorded contract evidence; record evidence before enabling",
		}
	}
	return SupportFromAdapter(def, m.Evidence, m.now())
}

// Fetch retrieves the current Mistral quota snapshot. It fails closed with
// zero HTTP when evidence, configuration, or the credential is unavailable;
// otherwise it attempts both billing GETs independently and assembles the
// sanitized snapshot from whichever sections produced a usable signal.
func (m *MistralSource) Fetch(ctx context.Context) (QuotaSnapshot, error) {
	st := m.Status()
	if !st.Supported {
		return m.fail(st.Reason), errors.New(st.Reason)
	}
	if m.Client == nil || m.Credentials == nil {
		msg := m.billingSpec().errorPrefix + ": adapter is not configured"
		return m.fail(msg), errors.New(msg)
	}
	key, err := m.Credentials.Resolve(CredentialRef{Kind: CredentialEnv, Locator: mistralAPIKeyEnv})
	key = cleanMistralKey(key)
	if err != nil || key == "" {
		msg := m.billingSpec().errorPrefix + ": could not resolve MISTRAL_API_KEY"
		return m.fail(msg), errors.New(msg)
	}
	checkedAt := m.now()

	// Both endpoints are always attempted independently (two attempts when
	// prerequisites pass): a failure of one never suppresses the other's
	// attempt.
	budget, budgetErr := m.fetchBudget(ctx, key)
	limits, limitsErr := m.fetchSpendingLimits(ctx, key)
	return m.assemble(checkedAt, budget, budgetErr, limits, limitsErr)
}

func (m *MistralSource) fail(reason string) QuotaSnapshot {
	return QuotaSnapshot{MappingID: m.mappingID, Availability: QuotaUnknown, Status: SourceFailed, Error: reason}
}

// fetchBudget performs the bounded budget GET and decodes the api_budget
// section. A transport, HTTP-status, empty-body, or parse failure fails the
// section closed with a sanitized, adapter-owned message.
func (m *MistralSource) fetchBudget(ctx context.Context, key string) (mistralBudget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mistralBudgetEndpoint, nil)
	if err != nil {
		return mistralBudget{}, errors.New(SanitizeError(err))
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "polytoken-quota")
	resp, err := m.Client.Do(req)
	if err != nil {
		return mistralBudget{}, errors.New(SanitizeError(err))
	}
	spec := m.billingSpec()
	if msg := mistralHTTPError(resp.StatusCode, spec.errorPrefix); msg != "" {
		return mistralBudget{}, errors.New(msg)
	}
	if len(resp.Body) == 0 {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": budget response is empty")
	}
	return parseBudgetSection(resp.Body, spec)
}

// fetchSpendingLimits performs the bounded spending-limits GET and decodes
// the caller-scoped limits and block state.
func (m *MistralSource) fetchSpendingLimits(ctx context.Context, key string) (mistralLimits, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mistralSpendingLimitsEndpoint, nil)
	if err != nil {
		return mistralLimits{}, errors.New(SanitizeError(err))
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "polytoken-quota")
	resp, err := m.Client.Do(req)
	if err != nil {
		return mistralLimits{}, errors.New(SanitizeError(err))
	}
	spec := m.billingSpec()
	if msg := mistralHTTPError(resp.StatusCode, spec.errorPrefix); msg != "" {
		return mistralLimits{}, errors.New(msg)
	}
	if len(resp.Body) == 0 {
		return mistralLimits{}, errors.New(spec.errorPrefix + ": spending limits response is empty")
	}
	return parseSpendingLimitsSection(resp.Body, spec)
}

// mistralHTTPError maps non-2xx statuses to sanitized, adapter-owned
// messages carrying the observing adapter's prefix. Status codes only —
// never raw bodies or headers.
func mistralHTTPError(statusCode int, errorPrefix string) string {
	if statusCode >= 200 && statusCode < 300 {
		return ""
	}
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errorPrefix + ": authentication failed; check MISTRAL_API_KEY"
	case http.StatusTooManyRequests:
		return errorPrefix + ": billing endpoint rate limited (HTTP 429); retry on the next scheduled check"
	}
	return fmt.Sprintf("%s: billing endpoint error (HTTP %d)", errorPrefix, statusCode)
}

// mistralBudget is the decoded budget section. exhausted reports an included
// budget at or beyond 100% used; partial records a decoded-but-degraded
// window (clamped out-of-range percent, dropped unparseable reset).
type mistralBudget struct {
	window    *QuotaWindow
	exhausted bool
	partial   bool
}

// mistralLimits is the decoded spending-limits section. An empty limits
// envelope with null blocks is a valid, successful decode; partial records a
// decoded-but-degraded section (dropped unparseable resets).
type mistralLimits struct {
	windows []QuotaWindow
	blocked bool
	reached bool
	partial bool
}

// assemble combines the two section outcomes into the final snapshot using
// the adapter-derived availability precedence. Usable windows are always
// published (sanitized); section failures downgrade Status rather than
// suppressing the other section's signal, and only a snapshot with no usable
// signal from either endpoint is SourceFailed.
func (m *MistralSource) assemble(checkedAt time.Time, budget mistralBudget, budgetErr error, limits mistralLimits, limitsErr error) (QuotaSnapshot, error) {
	if budgetErr != nil && limitsErr != nil {
		// No usable signal from either endpoint: SourceFailed. Both sanitized
		// section diagnostics are joined so durable attempt records show
		// every failed endpoint, not just the first.
		msg := budgetErr.Error() + "; " + limitsErr.Error()
		return m.fail(msg), errors.New(msg)
	}

	var windows []QuotaWindow
	if budgetErr == nil && budget.window != nil {
		windows = append(windows, *budget.window)
	}
	if limitsErr == nil {
		windows = append(windows, limits.windows...)
	}

	status := SourceFresh
	var sectionErr string
	switch {
	case budgetErr != nil:
		// The limits section still succeeded; its signal drives the snapshot.
		// The sanitized budget diagnostic is retained on the snapshot so
		// attempt diagnostics keep the cause.
		status = SourcePartial
		sectionErr = budgetErr.Error()
	case limitsErr != nil:
		status = SourcePartial
		sectionErr = limitsErr.Error()
	}
	if budget.partial || limits.partial {
		status = SourcePartial
	}

	availability := QuotaAvailable
	condition := ""
	switch {
	case limitsErr == nil && limits.blocked:
		availability = QuotaUnavailable
		condition = ConditionKeyBlocked
	case limitsErr == nil && limits.reached:
		availability = QuotaUnavailable
		condition = ConditionInOverage
	case budgetErr == nil && budget.exhausted:
		// Regardless of PAYG state (documented blind spot): routing stops
		// conservatively at the budget cliff until the reset.
		availability = QuotaUnavailable
		condition = ConditionInOverage
	}
	// A section-free snapshot with no numeric windows still gates closed:
	// the generic provider gate disables whenever no usable remaining value
	// exists, so "available" with no windows never enables a provider.

	return QuotaSnapshot{
		MappingID:    m.mappingID,
		CheckedAt:    checkedAt,
		Windows:      windows,
		Availability: availability,
		Status:       status,
		Condition:    condition,
		Error:        sectionErr,
	}, nil
}

// mistralBudgetWindowWire mirrors one window object of api_budget.windows.
// Pointers distinguish "field absent" from "field present but null"; name is
// read only to find the authoritative month window and is never copied.
type mistralBudgetWindowWire struct {
	Name         string   `json:"name"`
	Amount       *float64 `json:"amount"`
	Used         *float64 `json:"used"`
	UsagePercent *float64 `json:"usage_percentage"`
	ResetsAt     *string  `json:"resets_at"`
}

// mistralBudgetPercentTolerance is the cross-check tolerance between the
// month window's usage_percentage and the duplicated top-level summary:
// provider rounding at one decimal place can differ by up to 0.05 without
// being a conflict.
const mistralBudgetPercentTolerance = 0.05

// mistralBillingSpec parameterizes the shared Beta Billing parsing between the
// mistral adapter (API family) and the mistral-vibe adapter (Vibe family):
// which budget envelope and blocked field to decode, the adapter-fixed window
// names, which spending limits apply, and the sanitized error prefix.
type mistralBillingSpec struct {
	// providerName is the adapter's registered provider name; it keys the
	// evidence registry and the adapter definition lookup.
	providerName string
	// errorPrefix is the sanitized diagnostic prefix, without the colon.
	errorPrefix string
	// budgetKey selects the budget envelope field ("api_budget" or
	// "vibe_budget"); the other family's envelope is ignored entirely.
	budgetKey string
	// blockedKey selects the blocked object field ("api" or "vibe"); the
	// other family's block state is ignored entirely.
	blockedKey string
	// budgetWindowName and limitWindowName are the adapter-fixed snapshot
	// window names; provider-supplied names are never copied.
	budgetWindowName string
	limitWindowName  string
	// limitApplies reports whether a spending limit constrains this family.
	limitApplies func(mistralLimitWire) bool
}

// mistralAPISpec is the mistral adapter's API-key family: the historical
// behavior of this file, with byte-identical assembled messages.
var mistralAPISpec = mistralBillingSpec{
	providerName:     "mistral",
	errorPrefix:      "mistral",
	budgetKey:        "api_budget",
	blockedKey:       "api",
	budgetWindowName: mistralBudgetWindowName,
	limitWindowName:  mistralLimitWindowName,
	limitApplies:     mistralLimitApplies,
}

// parseMistralBudget decodes the API family's budget section.
func parseMistralBudget(body []byte) (mistralBudget, error) {
	return parseBudgetSection(body, mistralAPISpec)
}

// parseBudgetSection decodes one family's budget envelope. The first window
// named "month" is the authoritative budget observation; the top-level
// summary is a cross-checked duplicate (conflicting duplicates are malformed
// and fail the section closed). When no month window exists the top-level
// summary is the budget observation. The other family's budget envelope is
// ignored entirely.
func parseBudgetSection(body []byte, spec mistralBillingSpec) (mistralBudget, error) {
	var envelope struct {
		APIBudget  json.RawMessage `json:"api_budget"`
		VibeBudget json.RawMessage `json:"vibe_budget"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": budget response is invalid (could not decode JSON)")
	}
	raw := envelope.APIBudget
	if spec.budgetKey == "vibe_budget" {
		raw = envelope.VibeBudget
	}
	if len(raw) == 0 || string(raw) == "null" {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": budget response has no "+spec.budgetKey)
	}
	var detail struct {
		InitialBudget *float64                  `json:"initial_budget"`
		UsagePercent  *float64                  `json:"usage_percentage"`
		ResetAt       *string                   `json:"reset_at"`
		Windows       []mistralBudgetWindowWire `json:"windows"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " is invalid")
	}

	// Authoritative selection: first window named "month", else the
	// top-level summary.
	var win *mistralBudgetWindowWire
	for i := range detail.Windows {
		if detail.Windows[i].Name == "month" {
			win = &detail.Windows[i]
			break
		}
	}
	if win == nil {
		win = &mistralBudgetWindowWire{
			Amount:   detail.InitialBudget,
			ResetsAt: detail.ResetAt,
		}
	} else if win.UsagePercent != nil && detail.UsagePercent != nil &&
		finite(*win.UsagePercent) && finite(*detail.UsagePercent) &&
		math.Abs(*win.UsagePercent-*detail.UsagePercent) > mistralBudgetPercentTolerance {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": conflicting duplicate budget usage")
	}
	// The top-level summary percentage is the fallback when the month window
	// reports none (or when no month window exists). A non-finite summary
	// percentage fails the section closed whenever it would be consulted.
	summaryPercent := detail.UsagePercent
	summaryConsulted := win.UsagePercent == nil
	if summaryConsulted && summaryPercent != nil && !finite(*summaryPercent) {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " has an invalid usage percentage")
	}

	out := mistralBudget{}
	partial := false

	// Percent handling. The reported usage_percentage wins: the month
	// window's percentage, else the top-level summary percentage. The
	// used/amount arithmetic is only the fallback when neither reports a
	// percentage.
	percentOf := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		if !finite(*v) {
			return nil
		}
		p := clampRange(*v, 0, 100)
		if *v < 0 || *v > 100 {
			partial = true // out-of-range percent is clamped, treated as partial
		}
		return &p
	}
	percent := percentOf(win.UsagePercent)
	if percent == nil && summaryConsulted {
		percent = percentOf(summaryPercent)
	}
	if win.UsagePercent != nil && !finite(*win.UsagePercent) {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " has an invalid usage percentage")
	}

	w := QuotaWindow{Name: spec.budgetWindowName}
	if win.Amount != nil {
		// A present amount must be finite and non-negative, mirroring the
		// spending-limits parsing; anything else fails the section closed
		// instead of silently falling back to the percent signal.
		if !finiteNonNegative(*win.Amount) {
			return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " has an invalid amount")
		}
	}
	if win.Amount != nil && *win.Amount > 0 && win.Used != nil {
		// Raw amounts are validated as before even when a percentage is
		// reported; they just never replace it.
		if !finiteNonNegative(*win.Used) {
			return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " has an invalid used value")
		}
		if *win.Used > *win.Amount {
			return mistralBudget{}, errors.New(spec.errorPrefix + ": budget used exceeds its amount")
		}
	}
	if percent != nil {
		// The reported percentage drives usage, remaining quota, and
		// exhaustion. Used stays unset so Remaining() consumes UsagePercent,
		// and no separate exhaustion calculation is needed.
		if win.Amount != nil && *win.Amount > 0 {
			w.Limit = win.Amount
		}
		w.UsagePercent = percent
	} else if win.Amount != nil && *win.Amount > 0 && win.Used != nil {
		// Arithmetic fallback: no reported percentage anywhere.
		w.Limit = win.Amount
		w.Used = win.Used
		p := clampRange(*win.Used / *win.Amount * 100, 0, 100)
		w.UsagePercent = &p
	} else {
		return mistralBudget{}, errors.New(spec.errorPrefix + ": " + spec.budgetKey + " has no usable budget signal")
	}

	// Reset: the window's resets_at, else the top-level reset_at. Published
	// only when present and parseable; a present-but-unparseable reset marks
	// the section partial.
	//
	// The budget is a calendar month, but the endpoint never reports when
	// that month started — only resets_at. Per operator decision, the month
	// is assumed to start one calendar month before resets_at, so the
	// window publishes a real Period (resets_at minus one month) and can
	// drive the use-it-or-lose-it pace signal and anchor the quota cycle.
	// Without a parseable reset, no period is invented and the window stays
	// signal-inert.
	resetRaw := win.ResetsAt
	if resetRaw == nil {
		resetRaw = detail.ResetAt
	}
	if resetRaw != nil {
		reset, err := time.Parse(time.RFC3339, *resetRaw)
		if err != nil {
			partial = true
		} else {
			w.ResetAt = &reset
			assumedStart := reset.AddDate(0, -1, 0)
			period := reset.Sub(assumedStart)
			w.Period = &period
		}
	}

	rem := w.Remaining()
	out.exhausted = rem != nil && *rem <= 0
	out.partial = partial
	out.window = &w
	return out, nil
}

// mistralLimitWire mirrors one spending-limit object. Identifier and
// free-text fields (id, user_group_id, source, anchor, currency, locked) are
// deliberately not modeled: nothing from them can reach a snapshot.
type mistralLimitWire struct {
	Amount      *float64 `json:"amount"`
	Period      *string  `json:"period"`
	PeriodCount *float64 `json:"period_count"`
	Product     *string  `json:"product"`
	Products    []string `json:"products"`
	Reached     *bool    `json:"reached"`
	ResetsAt    *string  `json:"resets_at"`
	Used        *float64 `json:"used"`
}

// mistralLimitApplies reports whether a limit counts API usage: product all
// or api, or a products list containing api. Vibe-only products are excluded.
func mistralLimitApplies(l mistralLimitWire) bool {
	if l.Product != nil && (*l.Product == "all" || *l.Product == "api") {
		return true
	}
	for _, p := range l.Products {
		if p == "api" {
			return true
		}
	}
	return false
}

// mistralLimitPeriod converts a limit's window definition to an effective
// duration. Only well-defined durations publish a Period (minute/hour/day/
// week scaled by period_count); month/year/none, absent periods, and unknown
// values carry nil — calendar lengths are never invented, and such windows
// can never anchor the quota cycle or drive a pace signal.
func mistralLimitPeriod(l mistralLimitWire, errorPrefix string) (*time.Duration, error) {
	if l.Period == nil {
		return nil, nil
	}
	var unit time.Duration
	switch *l.Period {
	case "minute":
		unit = time.Minute
	case "hour":
		unit = time.Hour
	case "day":
		unit = 24 * time.Hour
	case "week":
		unit = 7 * 24 * time.Hour
	default:
		// month/year/none/first-use/unknown: no invented duration.
		return nil, nil
	}
	count := 1.0
	if l.PeriodCount != nil {
		if !finite(*l.PeriodCount) || *l.PeriodCount < 1 {
			return nil, errors.New(errorPrefix + ": spending limit has an invalid period_count")
		}
		count = *l.PeriodCount
	}
	if count*float64(unit) > float64(mistralMaxLimitPeriod) {
		// A converted duration beyond any sane bound is provider nonsense;
		// converting it would overflow time.Duration, so fail the section
		// closed like any other malformed window definition.
		return nil, errors.New(errorPrefix + ": spending limit has an invalid period_count")
	}
	d := time.Duration(count * float64(unit))
	return &d, nil
}

// mistralMaxLimitPeriod bounds well-defined limit windows at one year of
// converted duration; real API-applicable windows (hours, days, weeks) sit
// far below this.
const mistralMaxLimitPeriod = 365 * 24 * time.Hour

// parseMistralSpendingLimits decodes the API family's spending-limits section.
func parseMistralSpendingLimits(body []byte) (mistralLimits, error) {
	return parseSpendingLimitsSection(body, mistralAPISpec)
}

// parseSpendingLimitsSection decodes one family's spending-limits section:
// the owner's user.limits (when present) and the current key's
// api_keys[].limits, filtered to the family's applicable products. Empty
// arrays with null blocks decode successfully. A non-null blocked object on
// the family's field means those requests are refused now; its
// reason/message/limit payload is never decoded further.
func parseSpendingLimitsSection(body []byte, spec mistralBillingSpec) (mistralLimits, error) {
	var payload struct {
		User *struct {
			Limits []mistralLimitWire `json:"limits"`
		} `json:"user"`
		APIKeys []struct {
			Limits []mistralLimitWire `json:"limits"`
		} `json:"api_keys"`
		Blocked *struct {
			API  json.RawMessage `json:"api"`
			Vibe json.RawMessage `json:"vibe"`
		} `json:"blocked"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return mistralLimits{}, errors.New(spec.errorPrefix + ": spending limits response is invalid (could not decode JSON)")
	}

	out := mistralLimits{}
	if payload.Blocked != nil {
		blockedRaw := payload.Blocked.API
		if spec.blockedKey == "vibe" {
			blockedRaw = payload.Blocked.Vibe
		}
		if len(blockedRaw) > 0 && string(blockedRaw) != "null" {
			out.blocked = true
		}
	}

	partial := false
	appendLimits := func(limits []mistralLimitWire) error {
		for _, l := range limits {
			if !spec.limitApplies(l) {
				continue
			}
			if (l.Used != nil && !finiteNonNegative(*l.Used)) || (l.Amount != nil && !finiteNonNegative(*l.Amount)) {
				return errors.New(spec.errorPrefix + ": spending limit values are invalid")
			}
			// reached is authoritative when present; used > amount is
			// treated as reached (fixed/non-resetting limits included).
			reached := false
			if l.Reached != nil {
				reached = *l.Reached
			} else if l.Used != nil && l.Amount != nil {
				reached = *l.Used > *l.Amount
			}
			out.reached = out.reached || reached

			period, err := mistralLimitPeriod(l, spec.errorPrefix)
			if err != nil {
				return err
			}
			if l.Amount == nil || *l.Amount <= 0 {
				continue // nothing numeric to publish for this limit
			}
			w := QuotaWindow{Name: spec.limitWindowName, Limit: l.Amount, Period: period}
			if l.Used != nil {
				w.Used = l.Used
				p := clampRange(*l.Used / *l.Amount * 100, 0, 100)
				w.UsagePercent = &p
			}
			if l.ResetsAt != nil {
				reset, err := time.Parse(time.RFC3339, *l.ResetsAt)
				if err != nil {
					partial = true // unparseable reset still decodes the window
				} else {
					w.ResetAt = &reset
				}
			}
			out.windows = append(out.windows, w)
		}
		return nil
	}

	if payload.User != nil {
		if err := appendLimits(payload.User.Limits); err != nil {
			return mistralLimits{}, err
		}
	}
	for _, key := range payload.APIKeys {
		if err := appendLimits(key.Limits); err != nil {
			return mistralLimits{}, err
		}
	}
	out.partial = partial
	return out, nil
}

var _ QuotaSource = (*MistralSource)(nil)
