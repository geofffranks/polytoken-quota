// neuralwatt.go implements the Neuralwatt Cloud quota/balance adapter.
//
// Neuralwatt exposes a read-only GET /v1/quota endpoint intended for provider
// routers. The response may describe a key allowance, a subscription allowance,
// or a prepaid/PAYG USD balance. The adapter selects the first present boundary
// in that order; a present but unusable boundary fails closed rather than falling
// back to a weaker signal.
//
// Credentials are transient: NEURALWATT_API_KEY is resolved for the immediate
// request, attached as a Bearer header, and discarded. No key, account identity,
// raw response, or provider-controlled message is persisted or returned.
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
	"unicode"
)

const (
	neuralwattQuotaEndpoint = "https://api.neuralwatt.com/v1/quota"
	neuralwattProviderName  = "neuralwatt"
	neuralwattAPIKeyEnv     = "NEURALWATT_API_KEY"
)

// NeuralwattSource polls Neuralwatt's quota endpoint behind the evidence gate.
type NeuralwattSource struct {
	mappingID   string
	Client      *BoundedClient
	Credentials CredentialResolver
	Evidence    *EvidenceRegistry
	Now         func() time.Time
}

// NeuralwattEvidence returns the reviewed, sanitized Neuralwatt contract record.
// The dates are release-owned and do not renew on construction.
func NeuralwattEvidence(_ time.Time) Evidence {
	return Evidence{
		Provider:    neuralwattProviderName,
		Endpoint:    neuralwattQuotaEndpoint,
		Method:      http.MethodGet,
		AuthType:    "bearer-api-key",
		SchemaNote:  "balance credits, optional key.allowance, optional subscription allowance (kwh_*; current_period_start/end are the annual billing term; quota renews on rolling 30-day cycles from current_period_start — dashboard-verified 2026-09: signup Aug 13 → resets Sep 12/Oct 12; kwh_reset_date observed in operator-supplied output when present is preferred as the exact next reset, and valid overage details are retained unavailable), usage/limits metadata may be null; blocked/overage states fail closed",
		FixturePath: "contract/testdata/quota/neuralwatt/quota.json",
		RecordedAt:  evidenceRecordedAt(),
		ReviewBy:    evidenceRecordedAt().AddDate(0, 3, 0), // quarterly review per evidence policy
	}
}

// NewNeuralwattSource constructs a source using the supplied evidence registry.
// Construction never registers or refreshes evidence.
func NewNeuralwattSource(mappingID string, client *BoundedClient, creds CredentialResolver, reg *EvidenceRegistry, now time.Time) *NeuralwattSource {
	if reg == nil {
		reg = NewEvidenceRegistry()
	}
	return &NeuralwattSource{
		mappingID:   mappingID,
		Client:      client,
		Credentials: creds,
		Evidence:    reg,
		Now:         func() time.Time { return now },
	}
}

func (n *NeuralwattSource) MappingID() string { return n.mappingID }

func cleanNeuralwattKey(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		first, last := v[0], v[len(v)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			v = strings.TrimSpace(v[1 : len(v)-1])
		}
	}
	return v
}

func (n *NeuralwattSource) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *NeuralwattSource) Status() SupportStatus {
	return SupportFromEvidence(n.evidenceStatus())
}

func (n *NeuralwattSource) evidenceStatus() EvidenceStatus {
	if n.Evidence == nil {
		return EvidenceStatus{
			State:  EvidenceAbsent,
			Reason: "provider " + neuralwattProviderName + " has no recorded contract evidence; record evidence before enabling",
		}
	}
	return n.Evidence.Status(neuralwattProviderName, n.now())
}

func (n *NeuralwattSource) Fetch(ctx context.Context) (QuotaSnapshot, error) {
	st := n.Status()
	if !st.Supported {
		return n.fail(st.Reason), errors.New(st.Reason)
	}
	if n.Client == nil || n.Credentials == nil {
		msg := "neuralwatt: adapter is not configured"
		return n.fail(msg), errors.New(msg)
	}
	key, err := n.Credentials.Resolve(CredentialRef{Kind: CredentialEnv, Locator: neuralwattAPIKeyEnv})
	key = cleanNeuralwattKey(key)
	if err != nil || key == "" {
		msg := "neuralwatt: could not resolve NEURALWATT_API_KEY"
		return n.fail(msg), errors.New(msg)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, neuralwattQuotaEndpoint, nil)
	if err != nil {
		msg := SanitizeError(err)
		return n.fail(msg), errors.New(msg)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "polytoken-quota")
	resp, err := n.Client.Do(req)
	if err != nil {
		msg := SanitizeError(err)
		return n.fail(msg), errors.New(msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("neuralwatt: server error (HTTP %d)", resp.StatusCode)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			msg = "neuralwatt: authentication failed; check NEURALWATT_API_KEY"
		case http.StatusTooManyRequests:
			msg = "neuralwatt: quota endpoint rate limited (HTTP 429); retry on the next scheduled check"
		}
		return n.fail(msg), errors.New(msg)
	}
	if len(resp.Body) == 0 {
		msg := "neuralwatt: empty response body"
		return n.fail(msg), errors.New(msg)
	}
	checkedAt := n.now()
	observedAt, windows, unavailable, partial, condition, err := parseNeuralwattQuota(resp.Body, checkedAt)
	if err != nil {
		msg := SanitizeError(err)
		return n.fail(msg), errors.New(msg)
	}
	status := SourceFresh
	if partial {
		status = SourcePartial
	}
	availability := determineAvailability(windows)
	if unavailable {
		availability = QuotaUnavailable
	}
	dailyEnergy, dailyErr := parseNeuralwattDailyFreeEnergy(resp.Body, checkedAt)
	if dailyErr != nil {
		// The daily promo is optional enrichment. Discard only that section;
		// ordinary quota status and signal remain derived from the main fields.
		dailyEnergy = nil
	}
	return QuotaSnapshot{
		MappingID:       n.mappingID,
		CheckedAt:       observedAt,
		Windows:         windows,
		Availability:    availability,
		Status:          status,
		Condition:       condition,
		DailyFreeEnergy: dailyEnergy,
	}, nil
}

func (n *NeuralwattSource) fail(reason string) QuotaSnapshot {
	return QuotaSnapshot{MappingID: n.mappingID, Availability: QuotaUnknown, Status: SourceFailed, Error: reason}
}

type neuralwattQuotaResponse struct {
	SnapshotAt      string             `json:"snapshot_at"`
	Balance         *neuralwattBalance `json:"balance"`
	Subscription    json.RawMessage    `json:"subscription"`
	DailyFreeEnergy json.RawMessage    `json:"daily_free_energy"`
	Key             *neuralwattKey     `json:"key"`
}

type neuralwattDailyFreeEnergy struct {
	Included    *float64 `json:"kwh_included"`
	Used        *float64 `json:"kwh_used"`
	Remaining   *float64 `json:"kwh_remaining"`
	ResetAt     *string  `json:"reset_at"`
	ModelLabels []string `json:"model_labels"`
}

type neuralwattBalance struct {
	Remaining *float64 `json:"credits_remaining_usd"`
	Total     *float64 `json:"total_credits_usd"`
	Used      *float64 `json:"credits_used_usd"`
}

type neuralwattKey struct {
	Allowance *neuralwattAllowance `json:"allowance"`
}

type neuralwattAllowance struct {
	Limit     *float64 `json:"limit_usd"`
	SpentUSD  *float64 `json:"spent_usd"`
	Spent     *float64 `json:"spent"`
	Remaining *float64 `json:"remaining_usd"`
	Blocked   *bool    `json:"blocked"`
}

type neuralwattSubscription struct {
	KWHIncluded     *float64
	KWHUsed         *float64
	KWHRemaining    *float64
	KWHResetDate    *string
	KWHResetPresent bool
	KWHResetValid   bool
	PeriodStart     string
	PeriodEnd       string
	InOverage       *bool
	InvalidNumeric  bool
}

// decodeNeuralwattSubscription decodes overage state independently from its
// optional detail fields. Bad numeric fields are recorded rather than returned
// as envelope errors; an overage subscription can then remain known-unavailable
// and windowless, while the healthy path rejects invalid numeric details. A
// present reset of any invalid JSON type is represented as present but invalid
// so it cannot trigger the absent/null fallback estimate.
func decodeNeuralwattSubscription(raw json.RawMessage) (*neuralwattSubscription, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.New("neuralwatt: invalid subscription object")
	}
	s := &neuralwattSubscription{KWHResetValid: true}
	decodeNumber := func(name string, dst **float64) {
		value, present := fields[name]
		if !present || string(value) == "null" {
			return
		}
		var n float64
		if err := json.Unmarshal(value, &n); err != nil {
			s.InvalidNumeric = true
			return
		}
		*dst = &n
	}
	decodeNumber("kwh_included", &s.KWHIncluded)
	decodeNumber("kwh_used", &s.KWHUsed)
	decodeNumber("kwh_remaining", &s.KWHRemaining)
	if value, present := fields["kwh_reset_date"]; present && string(value) != "null" {
		s.KWHResetPresent = true
		var reset string
		if err := json.Unmarshal(value, &reset); err != nil {
			s.KWHResetValid = false
		} else {
			s.KWHResetDate = &reset
		}
	}
	if value, present := fields["current_period_start"]; present && string(value) != "null" {
		if err := json.Unmarshal(value, &s.PeriodStart); err != nil {
			s.PeriodStart = "!invalid!"
		}
	}
	if value, present := fields["current_period_end"]; present && string(value) != "null" {
		if err := json.Unmarshal(value, &s.PeriodEnd); err != nil {
			s.PeriodEnd = "!invalid!"
		}
	}
	if value, present := fields["in_overage"]; present && string(value) != "null" {
		var overage bool
		if err := json.Unmarshal(value, &overage); err == nil {
			s.InOverage = &overage
		}
	}
	return s, nil
}

func parseNeuralwattDailyFreeEnergy(body []byte, checkedAt time.Time) (*DailyFreeEnergy, error) {
	var envelope struct {
		Daily json.RawMessage `json:"daily_free_energy"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("neuralwatt: invalid daily free energy")
	}
	if len(envelope.Daily) == 0 || string(envelope.Daily) == "null" {
		return nil, nil
	}
	var daily neuralwattDailyFreeEnergy
	if err := json.Unmarshal(envelope.Daily, &daily); err != nil || daily.Included == nil || daily.Used == nil || daily.Remaining == nil || daily.ResetAt == nil {
		return nil, errors.New("neuralwatt: invalid daily free energy")
	}
	expectedRemaining := math.Max(0, *daily.Included-*daily.Used)
	if !finiteNonNegative(*daily.Included) || !finiteNonNegative(*daily.Used) || !finiteNonNegative(*daily.Remaining) ||
		*daily.Included <= 0 || *daily.Remaining > *daily.Included ||
		!neuralwattValuesAgree(*daily.Remaining, expectedRemaining, *daily.Included) {
		return nil, errors.New("neuralwatt: invalid daily free energy values")
	}
	reset, err := time.Parse(time.RFC3339, *daily.ResetAt)
	if err != nil || !reset.After(checkedAt) {
		return nil, errors.New("neuralwatt: invalid daily free energy reset")
	}
	labels := make([]string, 0, len(daily.ModelLabels))
	for _, label := range daily.ModelLabels {
		label = strings.TrimSpace(label)
		if label == "" || len(label) > 128 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
			return nil, errors.New("neuralwatt: invalid daily free energy model label")
		}
		labels = append(labels, label)
	}
	return &DailyFreeEnergy{Included: *daily.Included, Used: *daily.Used, Remaining: *daily.Remaining, ResetAt: reset, ModelLabels: labels}, nil
}

func parseNeuralwattQuota(body []byte, checkedAt time.Time) (time.Time, []QuotaWindow, bool, bool, string, error) {
	var response neuralwattQuotaResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return time.Time{}, nil, false, false, "", errors.New("neuralwatt: invalid response body (could not decode JSON)")
	}
	if response.SnapshotAt == "" {
		return time.Time{}, nil, false, false, "", errors.New("neuralwatt: response is missing snapshot_at")
	}
	observedAt, err := time.Parse(time.RFC3339, response.SnapshotAt)
	if err != nil || observedAt.After(checkedAt.Add(5*time.Minute)) {
		return time.Time{}, nil, false, false, "", errors.New("neuralwatt: response has an invalid snapshot_at")
	}
	if response.Key != nil && response.Key.Allowance != nil {
		windows, unavailable, partial, condition, err := neuralwattAllowanceWindow(*response.Key.Allowance)
		return observedAt, windows, unavailable, partial, condition, err
	}
	if len(response.Subscription) > 0 && string(response.Subscription) != "null" {
		subscription, decodeErr := decodeNeuralwattSubscription(response.Subscription)
		if decodeErr != nil {
			return time.Time{}, nil, false, false, "", decodeErr
		}
		windows, unavailable, partial, condition, err := neuralwattSubscriptionWindow(*subscription, checkedAt)
		if err != nil {
			return time.Time{}, nil, false, false, "", err
		}
		return observedAt, windows, unavailable, partial, condition, nil
	}
	if response.Balance == nil {
		return time.Time{}, nil, false, false, "", errors.New("neuralwatt: response has no usable allowance or balance")
	}
	window, unavailable, partial, condition, err := neuralwattBalanceWindow(*response.Balance)
	if err != nil {
		return time.Time{}, nil, false, false, "", err
	}
	if window == nil && !unavailable {
		return time.Time{}, nil, false, false, "", errors.New("neuralwatt: response has no usable balance limit")
	}
	if window == nil {
		return observedAt, nil, unavailable, partial, condition, nil
	}
	return observedAt, []QuotaWindow{*window}, unavailable, partial, condition, nil
}

func neuralwattAllowanceWindow(a neuralwattAllowance) ([]QuotaWindow, bool, bool, string, error) {
	if a.Blocked == nil {
		return nil, false, false, "", errors.New("neuralwatt: key allowance is missing blocked state")
	}
	if *a.Blocked {
		return nil, true, false, ConditionKeyBlocked, nil
	}
	if a.Limit == nil || a.Remaining == nil || !finiteNonNegative(*a.Limit) || !finiteNonNegative(*a.Remaining) || *a.Limit <= 0 {
		return nil, false, false, "", errors.New("neuralwatt: key allowance is missing a valid limit or remaining value")
	}
	if *a.Remaining > *a.Limit {
		return nil, false, false, "", errors.New("neuralwatt: key allowance remaining exceeds limit")
	}
	used := *a.Limit - *a.Remaining
	derivedUsed := used
	if a.SpentUSD != nil {
		used = *a.SpentUSD
	} else if a.Spent != nil {
		used = *a.Spent
	}
	if !finiteNonNegative(used) || used > *a.Limit || !neuralwattValuesAgree(used, derivedUsed, *a.Limit) {
		return nil, false, false, "", errors.New("neuralwatt: key allowance spent value is inconsistent with its limit and remaining value")
	}
	return []QuotaWindow{neuralwattWindow("key_allowance", used, *a.Limit)}, *a.Remaining <= 0, false, "", nil
}

// neuralwattSubscriptionWindow decodes the subscription boundary. A present
// but invalid overage flag fails closed only as far as the subscription goes:
// an in-overage subscription whose numeric details are unusable still yields a
// successful, windowless, unavailable snapshot naming the condition (never a
// SourceFailed snapshot, which would retain a prior healthy observation), and
// it never falls through to the weaker balance boundary.
func neuralwattSubscriptionWindow(s neuralwattSubscription, now time.Time) ([]QuotaWindow, bool, bool, string, error) {
	if s.InOverage == nil {
		return nil, false, false, "", errors.New("neuralwatt: subscription is missing overage state")
	}
	if *s.InOverage {
		window, ok := neuralwattOverageWindow(s)
		if !ok {
			// Known unavailability with unretained details: stay windowless,
			// fresh, and unavailable with the condition named. Numbers that
			// cannot be trusted must never convert overage into an available
			// result or a balance fallback.
			return nil, true, false, ConditionInOverage, nil
		}
		partial := false
		applyNeuralwattReset(window, s, now, &partial)
		return []QuotaWindow{*window}, true, partial, ConditionInOverage, nil
	}
	if s.InvalidNumeric || s.KWHIncluded == nil || s.KWHRemaining == nil || !finiteNonNegative(*s.KWHIncluded) || !finiteNonNegative(*s.KWHRemaining) || *s.KWHIncluded <= 0 {
		return nil, false, false, "", errors.New("neuralwatt: subscription is missing a usable allowance")
	}
	if *s.KWHRemaining > *s.KWHIncluded {
		return nil, false, false, "", errors.New("neuralwatt: subscription remaining exceeds included allowance")
	}
	used := *s.KWHIncluded - *s.KWHRemaining
	derivedUsed := used
	if s.KWHUsed != nil {
		used = *s.KWHUsed
	}
	if !finiteNonNegative(used) || used > *s.KWHIncluded || !neuralwattValuesAgree(used, derivedUsed, *s.KWHIncluded) {
		return nil, false, false, "", errors.New("neuralwatt: subscription used value is inconsistent with its allowance")
	}
	window := neuralwattWindow("subscription_kwh", used, *s.KWHIncluded)
	partial := false
	applyNeuralwattReset(&window, s, now, &partial)
	return []QuotaWindow{window}, *s.KWHRemaining <= 0, partial, "", nil
}

// neuralwattOverageWindow retains the overage subscription's usable numbers in
// a window: finite included > 0, remaining present and zero, and used finite
// and >= included (used omitted derives exhausted usage). Reported used energy
// may legitimately exceed included during overage; remaining is floored at
// zero, so the healthy path's included-minus-remaining cross-check does not
// apply here. It returns false when the reported details are missing or
// inconsistent with an exhausted allowance.
func neuralwattOverageWindow(s neuralwattSubscription) (*QuotaWindow, bool) {
	if s.InvalidNumeric || s.KWHIncluded == nil || s.KWHRemaining == nil || !finiteNonNegative(*s.KWHIncluded) || *s.KWHIncluded <= 0 || *s.KWHRemaining != 0 {
		return nil, false
	}
	included := *s.KWHIncluded
	used := included
	if s.KWHUsed != nil {
		used = *s.KWHUsed
		if !finiteNonNegative(used) || used < included {
			return nil, false
		}
	}
	w := neuralwattWindow("subscription_kwh", used, included)
	return &w, true
}

// applyNeuralwattReset sets the window's reset metadata. A present
// subscription.kwh_reset_date wins: a valid strictly-future RFC3339 instant is
// used exactly as reported (sub-second precision included), independent of
// current_period_start, which may be absent or malformed without making the
// otherwise valid quota partial. A reset that is malformed, or not strictly
// after the check time, is simply omitted — no estimate is substituted and
// eligibility is unchanged; the missing reset shows as no next-reset value. On
// the absent/null fallback path the reset is estimated from
// current_period_start on the observed 30-day cycle, and a missing or
// malformed period start marks the snapshot partial (existing behavior). The
// reported reset instant is never used to infer a cycle duration: the Period
// stays the existing observed 30-day cadence on either path.
func applyNeuralwattReset(window *QuotaWindow, s neuralwattSubscription, now time.Time, partial *bool) {
	if s.KWHResetPresent {
		if !s.KWHResetValid || s.KWHResetDate == nil {
			return // malformed field type: present-invalid never uses fallback
		}
		reset, err := time.Parse(time.RFC3339, *s.KWHResetDate)
		if err != nil || !reset.After(now) {
			return // omit, never estimate
		}
		window.ResetAt = &reset
		period := neuralwattQuotaCycle
		window.Period = &period // established cadence, not inferred from this reset
		return
	}
	if s.PeriodStart == "" {
		*partial = true
		return
	}
	start, err := time.Parse(time.RFC3339, s.PeriodStart)
	if err != nil {
		*partial = true
		return
	}
	reset := nextCycleBoundary(now, start, neuralwattQuotaCycle)
	period := neuralwattQuotaCycle
	window.ResetAt = &reset
	window.Period = &period
}

func neuralwattBalanceWindow(b neuralwattBalance) (*QuotaWindow, bool, bool, string, error) {
	if b.Remaining == nil || !finiteNonNegative(*b.Remaining) {
		return nil, false, false, "", errors.New("neuralwatt: balance is missing a valid credits_remaining_usd value")
	}
	if *b.Remaining == 0 && (b.Total == nil || *b.Total <= 0) {
		return nil, true, false, ConditionBalanceDrained, nil
	}
	if b.Total == nil || !finiteNonNegative(*b.Total) || *b.Total <= 0 || *b.Remaining > *b.Total {
		return nil, false, false, "", errors.New("neuralwatt: balance is missing a valid total credits limit")
	}
	used := *b.Total - *b.Remaining
	derivedUsed := used
	if b.Used != nil {
		used = *b.Used
	}
	if !finiteNonNegative(used) || used > *b.Total || !neuralwattValuesAgree(used, derivedUsed, *b.Total) {
		return nil, false, false, "", errors.New("neuralwatt: balance used value is inconsistent with its limit and remaining value")
	}
	returnWindow := neuralwattWindow("balance_usd", used, *b.Total)
	return &returnWindow, *b.Remaining <= 0, false, "", nil
}

func neuralwattWindow(name string, used, limit float64) QuotaWindow {
	percent := clampRange(used/limit*100, 0, 100)
	return QuotaWindow{Name: name, Used: &used, Limit: &limit, UsagePercent: &percent}
}

// neuralwattQuotaCycle is the observed Neuralwatt subscription quota cadence:
// the allowance renews on rolling 30-day cycles anchored at the
// subscription's current_period_start — not on calendar-month anniversaries
// (which drift one day further every cycle) and not at the billing-term end.
// Verified against the provider dashboard (2026-09): signup 2026-08-13
// 21:48:47Z → allowance reset 2026-09-12, next reset advertised as
// 2026-10-12. Re-verify on the evidence policy's quarterly review.
const neuralwattQuotaCycle = 30 * 24 * time.Hour

// nextCycleBoundary returns the first boundary of the form anchor+k·cycle
// (k ≥ 1) strictly after now. Pure instant arithmetic, so the anchor's UTC
// offset is preserved exactly; there is no wall-clock re-anchoring. A now at
// or before the anchor yields anchor+cycle, and a now exactly on a boundary
// yields the following boundary (strictly-future semantics). cycle must be
// positive; the caller owns the constant.
func nextCycleBoundary(now, anchor time.Time, cycle time.Duration) time.Time {
	k := int64(now.Sub(anchor) / cycle)
	if k < 0 {
		k = 0
	}
	return anchor.Add(time.Duration(k+1) * cycle)
}

func neuralwattValuesAgree(a, b, limit float64) bool {
	if a == b {
		return true
	}
	tolerance := math.Max(0.01, math.Abs(limit)*1e-6)
	return math.Abs(a-b) <= tolerance
}

func finite(v float64) bool            { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func finiteNonNegative(v float64) bool { return finite(v) && v >= 0 }

var _ QuotaSource = (*NeuralwattSource)(nil)
