// Package quota holds the normalized quota observation types that provider
// adapters populate and the routing policy consumes. These types never carry
// credentials, account names, auth headers, or raw provider response bodies —
// only sanitized observations.
//
// The package is a leaf dependency: it imports only the standard library and
// must never import the state package (the dependency is one-directional,
// state -> quota).
package quota

import (
	"regexp"
	"time"
)

// QuotaAvailability is the provider's observed availability.
type QuotaAvailability string

const (
	QuotaAvailable   QuotaAvailability = "available"
	QuotaUnavailable QuotaAvailability = "unavailable"
	QuotaUnknown     QuotaAvailability = "unknown"
)

// SourceStatus describes how trustworthy a snapshot's source is.
type SourceStatus string

const (
	SourceFresh   SourceStatus = "fresh"
	SourcePartial SourceStatus = "partial"
	SourceFailed  SourceStatus = "failed"
)

// Quota conditions are the sanitized, adapter-chosen labels for a successful
// snapshot's out-of-quota condition: the provider reported an out-of-quota
// state the adapter refuses to treat as healthy (fail-closed). A condition is
// windowless when the adapter declined to publish numbers for the state, but a
// snapshot that retains usable numbers while unavailable (e.g. subscription
// overage) also names its condition. Fixed literals only — never
// provider-supplied text — so they can render verbatim. State persistence
// normalizes unknown values to the empty condition.
const (
	ConditionKeyBlocked     = "key blocked"
	ConditionInOverage      = "in overage"
	ConditionBalanceDrained = "balance drained"
)

// ValidQuotaCondition reports whether s is a representable condition value.
func ValidQuotaCondition(s string) bool {
	switch s {
	case ConditionKeyBlocked, ConditionInOverage, ConditionBalanceDrained:
		return true
	}
	return false
}

// NormalizeQuotaCondition maps any value outside the condition set to the
// empty condition, mirroring the ownership-axis normalization precedent: a
// hand-edited state file or a foreign future value can never carry free text
// into a rendered surface.
func NormalizeQuotaCondition(s string) string {
	if ValidQuotaCondition(s) {
		return s
	}
	return ""
}

// QuotaWindow is a single usage window within a snapshot. Pointer fields are
// nil when the provider did not report that value; reset times are never
// invented.
type QuotaWindow struct {
	Name         string
	Used         *float64
	Limit        *float64
	UsagePercent *float64
	ResetAt      *time.Time
	Period       *time.Duration
}

// QuotaSnapshot is the aggregate observation for one provider mapping. It
// carries only sanitized observations and a sanitized error summary (never raw
// HTTP bodies, URLs with credentials, auth headers, or account IDs).
type QuotaSnapshot struct {
	MappingID    string
	CheckedAt    time.Time
	Windows      []QuotaWindow
	Availability QuotaAvailability
	Status       SourceStatus
	Error        string

	// Condition names the sanitized, adapter-chosen out-of-quota condition
	// behind a successful fail-closed snapshot (blocked/overage/drained),
	// windowless or not: a snapshot can retain usable numbers while
	// unavailable and still name its condition. Empty when no condition is
	// named. It is an observation label only: it never changes Status,
	// Availability, or policy math.
	Condition string

	// DailyFreeEnergy is an informational Neuralwatt allowance. It is kept
	// separate from Windows because the promotional pool does not define the
	// provider's ordinary quota or routing signal.
	DailyFreeEnergy *DailyFreeEnergy

	// Codex-only additive observations. Optional reset-credit enrichment never
	// changes Status or Availability, which remain ordinary-usage signals.
	UsageSummary *CodexUsageSummary
	ResetCredits *ResetCreditAttempt
}

// DailyFreeEnergy records Neuralwatt's separate daily promotional allowance.
// ModelLabels are provider display labels, never model identifiers.
type DailyFreeEnergy struct {
	Included    float64
	Used        float64
	Remaining   float64
	ResetAt     time.Time
	ModelLabels []string
}

// UsageCredits is the ordinary /wham/usage credits object. Balance retains the
// provider's original decimal string, including exponent notation.
type UsageCredits struct {
	HasCredits *bool
	Unlimited  *bool
	Balance    *string
}

// SpendControl is the monthly individual-limit observation, distinct from
// ordinary credits and reset-credit inventory.
type SpendControl struct {
	Limit     *float64
	Used      *float64
	Remaining *float64
	ResetAt   *time.Time
}

// CodexUsageSummary records when ordinary credits/spend-control were observed.
type CodexUsageSummary struct {
	ObservedAt   time.Time
	Credits      *UsageCredits
	SpendControl *SpendControl
}

// CreditAttemptStatus classifies the optional reset-credit enrichment attempt.
type CreditAttemptStatus string

const (
	CreditAttemptSuccess CreditAttemptStatus = "success"
	CreditAttemptPartial CreditAttemptStatus = "partial"
	CreditAttemptFailed  CreditAttemptStatus = "failed"
	CreditAttemptSkipped CreditAttemptStatus = "skipped"
)

// ResetCreditInventory is the privacy-filtered successful sub-observation. The
// expiry slice has one entry per available item; nil means expiry was absent.
type ResetCreditInventory struct {
	ServerAvailableCount int
	UsableCount          int
	AvailableExpiries    []*time.Time
	DiscrepancyCount     int
	SkippedCount         int
	ObservedAt           time.Time
}

// ResetCreditAttempt is the latest optional endpoint attempt. Inventory is set
// only when a valid (possibly partial) inventory was decoded.
type ResetCreditAttempt struct {
	Status    CreditAttemptStatus
	At        time.Time
	Inventory *ResetCreditInventory
	Error     string
}

// ResetCreditState keeps reset-credit success/attempt provenance independent
// from the ordinary usage summary.
type ResetCreditState struct {
	LastSuccess   *ResetCreditInventory
	LatestAttempt *ResetCreditAttempt
	UsageSummary  *CodexUsageSummary
}

// MergeResetCreditObservation applies the durable sub-observation matrix.
func MergeResetCreditObservation(prior ResetCreditState, attempt ResetCreditAttempt) ResetCreditState {
	attempt.Error = SanitizeText(attempt.Error)
	prior.LatestAttempt = &attempt
	if (attempt.Status == CreditAttemptSuccess || attempt.Status == CreditAttemptPartial) && attempt.Inventory != nil {
		prior.LastSuccess = attempt.Inventory
	}
	return prior
}

// MergeCodexUsageSummary updates only ordinary usage provenance.
func MergeCodexUsageSummary(prior ResetCreditState, summary *CodexUsageSummary) ResetCreditState {
	prior.UsageSummary = summary
	return prior
}

// UsableCountAt filters recorded available-item expiries at report time without
// mutating durable history. Nil expiry remains usable because it is unknown.
func (s ResetCreditState) UsableCountAt(asOf time.Time) *int {
	if s.LastSuccess == nil {
		return nil
	}
	count := 0
	for _, expiry := range s.LastSuccess.AvailableExpiries {
		if expiry == nil || expiry.After(asOf) {
			count++
		}
	}
	return &count
}

// QuotaClass is the derived quota bucket the routing policy consumes. Unknown
// never drives a demotion on its own.
type QuotaClass string

const (
	ClassNormal    QuotaClass = "normal"
	ClassLow       QuotaClass = "low"
	ClassExhausted QuotaClass = "exhausted"
	ClassUnknown   QuotaClass = "unknown"
)

// lowRemainingThreshold is the remaining fraction at or above which a window is
// still "normal"; below it the window is "low". Exactly 1/3 per the spec.
const lowRemainingThreshold = 1.0 / 3.0

// Remaining returns the clamped remaining fraction (0.0–1.0) for this window,
// preferring a trustworthy used/limit fraction and falling back to
// usage_percent. It returns nil when the window reports neither. This is the
// single source of truth for the per-window remaining fraction; both the
// routing policy and the status display derive from it so they cannot diverge.
func (w QuotaWindow) Remaining() *float64 {
	if w.Used != nil && w.Limit != nil && *w.Limit > 0 {
		return clamp01((*w.Limit - *w.Used) / *w.Limit)
	}
	if w.UsagePercent != nil {
		return clamp01((100 - *w.UsagePercent) / 100)
	}
	return nil
}

// clamp01 bounds v to the [0, 1] range and returns a pointer to the result.
func clamp01(v float64) *float64 {
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	return &v
}

// EffectiveRemaining returns the minimum remaining fraction (0.0–1.0) among
// usable windows — those that report a trustworthy used/limit fraction or a
// usage_percent. It returns nil when no window is usable.
func (s QuotaSnapshot) EffectiveRemaining() *float64 {
	var min *float64
	for _, w := range s.Windows {
		rem := w.Remaining()
		if rem == nil {
			continue
		}
		if min == nil || *rem < *min {
			r := *rem
			min = &r
		}
	}
	return min
}

// NextResetAt returns the quota-cycle reset: the ResetAt of the longest window
// whose Period is at least MinQuotaCyclePeriod and whose ResetAt is future
// relative to CheckedAt, falling back to the earliest future ResetAt among all
// windows when no quota-cycle window qualifies (providers that only report
// short rate-limit windows). A zero CheckedAt disables the future filter. It
// returns nil when no window reports a usable reset time.
func (s QuotaSnapshot) NextResetAt() *time.Time {
	return NextQuotaResetAt(s.Windows, s.CheckedAt)
}

// MinQuotaCyclePeriod is the minimum window period eligible to be treated as a
// quota cycle rather than a short rate limit. It matches the routing policy's
// signal floor (computeSignal) so the routing signal and the status display
// agree on which windows are "the quota": windows shorter than one day (e.g.
// codex's 5h session window) are rate limits, not quota cycles, and never drive
// next-reset or the signal.
const MinQuotaCyclePeriod = 24 * time.Hour

// NextQuotaResetAt returns the reset time of the quota-cycle anchor: the window
// with the longest Period of at least MinQuotaCyclePeriod that reports a ResetAt
// in the future relative to asOf (a zero asOf disables the future filter). Ties
// on period keep the first such window in slice order, so a provider's primary
// quota windows (decoded before additional product limits — e.g. codex "weekly"
// before "spark-weekly") win over equally long additional limits. Windows
// without a Period (e.g. codex spend-control) are never anchors. When no window
// qualifies as a quota cycle, it falls back to the earliest future ResetAt
// among all windows. It returns nil when no window reports a future reset.
func NextQuotaResetAt(windows []QuotaWindow, asOf time.Time) *time.Time {
	var anchorReset, fallback *time.Time
	var anchorPeriod time.Duration
	for i := range windows {
		w := &windows[i]
		if w.ResetAt == nil {
			continue
		}
		rt := *w.ResetAt
		if !asOf.IsZero() && !rt.After(asOf) {
			continue // not future relative to the reference time
		}
		if w.Period != nil && *w.Period >= MinQuotaCyclePeriod {
			if anchorReset == nil || *w.Period > anchorPeriod {
				t := rt
				anchorReset = &t
				anchorPeriod = *w.Period
			}
		} else if fallback == nil || rt.Before(*fallback) {
			t := rt
			fallback = &t
		}
	}
	if anchorReset != nil {
		return anchorReset
	}
	return fallback
}

// Class derives the quota bucket from the snapshot's usable windows: exhausted
// at zero remaining, low below ~33% (exactly 1/3), normal otherwise. It returns
// ClassUnknown when no usable limit is reported — in that case the class never
// drives a demotion.
func (s QuotaSnapshot) Class() QuotaClass {
	rem := s.EffectiveRemaining()
	if rem == nil {
		return ClassUnknown
	}
	switch {
	case *rem <= 0:
		return ClassExhausted
	case *rem < lowRemainingThreshold:
		return ClassLow
	default:
		return ClassNormal
	}
}

// maxErrorSummary bounds the length of a sanitized error summary.
const maxErrorSummary = 512

// secretPatterns strips known secret-bearing substrings from an error string.
// Order matters: URLs with embedded credentials are reduced to their scheme
// first, then bearer tokens and key/value secrets are redacted.
var (
	reURLCreds = regexp.MustCompile(`(?i)(https?://)[^/\s:@]+:[^/\s@]+@`)
	reBearer   = regexp.MustCompile(`(?i)\b(bearer)\s+[^\s]+`)
	reSecretKV = regexp.MustCompile(`(?i)(api[_-]?key|apikey|token|secret|password|passwd|account|acct)(\s*[=:]\s*)?[^\s]+`)
	reHomePath = regexp.MustCompile(`/home/[^\s]+|/Users/[^\s]+`)
	reTempPath = regexp.MustCompile(`/tmp/[^\s]+|/var/folders/[^\s]+`)
)

// sanitize strips known secret patterns from s and bounds its length. It never
// preserves credentials, bearer tokens, account-like substrings, or
// user-identifying home/temp paths.
func sanitize(s string) string {
	s = reURLCreds.ReplaceAllString(s, "$1")
	s = reBearer.ReplaceAllString(s, "[redacted]")
	s = reSecretKV.ReplaceAllString(s, "[redacted]")
	s = reHomePath.ReplaceAllString(s, "[home]")
	s = reTempPath.ReplaceAllString(s, "[tmp]")
	if len(s) > maxErrorSummary {
		// Keep the UTF-8 output within the byte bound while reserving space for
		// the three-byte ellipsis. Walk runes so truncation never splits UTF-8.
		limit := maxErrorSummary - len("…")
		end := 0
		for _, r := range s {
			n := len(string(r))
			if end+n > limit {
				break
			}
			end += n
		}
		s = s[:end] + "…"
	}
	return s
}

// SanitizeError returns a bounded, generic summary of err with known secret
// patterns (URLs with embedded credentials, bearer tokens, account-like and
// key=value secrets) stripped. A nil error returns the empty string.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return sanitize(err.Error())
}

// SanitizeText returns s with known secret patterns stripped and its length
// bounded. It is the string equivalent of SanitizeError for pre-extracted
// strings (e.g. persisted snapshot errors read from state.json) that must be
// sanitized a second time for defense in depth.
func SanitizeText(s string) string {
	return sanitize(s)
}
