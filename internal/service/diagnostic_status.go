package service

// Merged status view: the single read surface behind `polytoken-quota status`.
// It consolidates the shared DiagnosticSnapshot's provider, route, and
// pending-target data into one DTO with the simplified presentation contract
// (consolidated provider STATUS, raw quota window numbers, one global
// last-checked timestamp). It is presentation-only: it never changes the
// snapshot's fail-closed aggregation semantics for other consumers.

import (
	"math"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

// Consolidated provider status values for the merged status view.
const (
	StatusDisabled    = "disabled"
	StatusGated       = "gated"
	StatusEnabled     = "enabled"
	StatusUnavailable = "unavailable"
	StatusAvailable   = "available"
)

// disabledRankExplanation is the ranking's generic mode-disabled explanation —
// routing.Rank's "ineligible: " prefix on CheckEligibility's "disabled"
// reason — into which every disabled cause collapses.
const disabledRankExplanation = "ineligible: disabled"

// dailyFreeEnergyAvailableReason names the availability reading when a usable
// Neuralwatt daily free energy allowance lifts the row's quota-derived cause:
// the same bypass the provider gate applies before quota-derived gating.
const dailyFreeEnergyAvailableReason = "available via daily free energy"

// MergedStatusProvider is one provider row: consolidated status, ranking
// metadata, raw quota window numbers, the earliest upcoming reset, and the
// gate attribution when quota holds the provider's enabled field off.
type MergedStatusProvider struct {
	Provider        string                 `json:"provider"`
	Adapter         string                 `json:"adapter,omitempty"`
	ResetCredits    *ResetCreditReport     `json:"reset_credits,omitempty"`
	Status          string                 `json:"status"`
	Rank            int                    `json:"rank"`
	OffPeak         bool                   `json:"off_peak"`
	Eligible        bool                   `json:"eligible"`
	Reason          string                 `json:"reason"`
	Windows         []QuotaWindowReport    `json:"windows,omitempty"`
	DailyFreeEnergy *DailyFreeEnergyReport `json:"daily_free_energy,omitempty"`
	NextResetAt     *time.Time             `json:"next_reset_at,omitempty"`
	// Condition names the adapter's sanitized out-of-quota condition behind a
	// fail-closed snapshot, windowless or not; empty otherwise.
	Condition string `json:"condition,omitempty"`
	// CheckedAt is the last observation time: the snapshot's when present,
	// otherwise the latest attempt's — so an observed-but-failed row stays
	// distinguishable from a never-observed one even when both read `gated`.
	CheckedAt time.Time `json:"checked_at,omitempty"`
	// LatestAttempt preserves attempt provenance independently from the snapshot.
	LatestAttempt *QuotaAttemptReport `json:"latest_attempt,omitempty"`
	// ObservationAt is the timestamp of the last quota snapshot only; unlike
	// CheckedAt, it never falls back to an attempt time.
	ObservationAt time.Time `json:"observation_at,omitempty"`
	// PollingStatus reports whether quota polling is configured and supported.
	// Empty means no quota polling configuration is present.
	PollingStatus string `json:"polling_status,omitempty"`
	// Availability is the stored quota snapshot's own availability
	// (available/unavailable/unknown), read from the raw pre-aggregation
	// snapshot; empty when never observed. Distinct from the consolidated
	// Status: the fail-closed row axis collapses windowless snapshots to
	// unavailable, losing the unknown distinction the QUOTA fallback needs.
	Availability quota.QuotaAvailability `json:"availability,omitempty"`
	// Freshness classifies the saved quota snapshot's age against the
	// mapping's freshness TTL at the report's AsOf: fresh, stale, or missing
	// (never observed). Always one of the three — never empty in a projected
	// report.
	Freshness Freshness `json:"freshness"`
	// Signal is the provider's current use-it-or-lose-it pace recomputed from
	// the saved quota snapshot at AsOf (routing.ComputeSignal — the ranking's
	// own formula). Diagnostic-only: computed whether or not any gate engages
	// the provider, and nil (omitted in JSON) when no snapshot exists or no
	// window qualifies, never fabricated as zero. Distinct from Gate.Signal,
	// which records the gate claim's observation.
	Signal *float64 `json:"signal,omitempty"`
	// Gate carries the provider-only gate attribution (axis, observed pace,
	// threshold, engaged revision); nil when quota holds no attributed claim.
	Gate *GateReport `json:"gate,omitempty"`
}

// MergedStatusRoute is one route with target/source provenance and its
// complete desired/effective chains. ProjectionError marks a route whose
// projection failed (Skipped is not synthesized for such routes).
type MergedStatusRoute struct {
	Name            string         `json:"name"`
	TargetID        string         `json:"target_id,omitempty"`
	SourcePath      string         `json:"source_path,omitempty"`
	Desired         []string       `json:"desired,omitempty"`
	Effective       []string       `json:"effective,omitempty"`
	Skipped         []SkippedModel `json:"skipped,omitempty"`
	ProjectionError bool           `json:"projection_error,omitempty"`
}

// SkippedModel is one desired model absent from the effective chain with the
// provider mapping's drop condition (manual disable / unavailable / quota
// exhausted, or the generic "disabled" fallback).
type SkippedModel struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// PendingTargetDetail carries only bounded pending-target identity and its last
// attempted time; a first-pending duration is intentionally not inferred.
type PendingTargetDetail struct {
	TargetID      string    `json:"target_id"`
	LastAttemptAt time.Time `json:"last_attempt_at,omitempty"`
}

// MergedStatusReport is the result of the merged status command. LastChecked
// is the max snapshot CheckedAt across providers (zero when never observed).
// AsOf is the single clock sample every time-sensitive projection in the
// report was evaluated at (freshness, signal, next reset).
type MergedStatusReport struct {
	RoutingEnabled bool `json:"routing_enabled"`
	// ProviderOnly is true when the loaded policy is the opt-in provider-only
	// mode: chain/route projections are not applicable and the routes section
	// is empty by design, never because data was silently dropped.
	ProviderOnly   bool                   `json:"provider_only"`
	AsOf           time.Time              `json:"as_of,omitempty"`
	LastChecked    time.Time              `json:"last_checked,omitempty"`
	Providers      []MergedStatusProvider `json:"providers,omitempty"`
	Routes         []MergedStatusRoute    `json:"routes,omitempty"`
	PendingTargets []string               `json:"pending_targets,omitempty"`
	PendingDetails []PendingTargetDetail  `json:"pending_details,omitempty"`
	Problem        bool                   `json:"problem"`
	Errors         []DiagnosticError      `json:"errors,omitempty"`
	Error          string                 `json:"error,omitempty"`
}

// MergedStatusView consolidates the snapshot into the merged status report.
// Like the other selectors it is read-only and returns copies of slice data.
// A fatal error yields a report carrying only the sanitized error string.
func (s DiagnosticSnapshot) MergedStatusView() MergedStatusReport {
	report := MergedStatusReport{AsOf: s.asOf, Error: s.fatalError}
	if s.fatalError != "" {
		return report
	}
	report.RoutingEnabled = s.routingEnabled
	report.ProviderOnly = s.providerOnly
	report.Problem = s.problem
	report.PendingTargets = append([]string(nil), s.pendingTargets...)
	report.PendingDetails = append([]PendingTargetDetail(nil), s.pendingDetails...)
	report.Errors = cloneDiagnosticErrors(s.providerErrors)
	report.Errors = append(report.Errors, cloneDiagnosticErrors(s.routeErrors)...)

	ranks := make(map[string]RankEntryReport, len(s.ranks))
	for _, rank := range s.ranks {
		ranks[rank.MappingID] = rank
	}
	for _, provider := range s.providers {
		rank := ranks[provider.MappingID]
		reason := rank.Explanation
		// The daily free energy bypass mirrors the provider gate: when the
		// Neuralwatt daily allowance currently covers labelled models,
		// reconcile exempts the provider from quota-derived gating, so this
		// row must not read as held off by quota either.
		dailyBypass := s.dailyFreeEnergyUsable(provider.MappingID)
		// The ranking's mode explanation collapses every disabled cause into
		// "ineligible: disabled". When the row's own aggregated axes name a
		// quota cause — an exhausted quota axis, or an availability axis held
		// off by out-of-quota evidence — and a real snapshot backs the row,
		// say so. Manual disables, corrupted axis values, and rows without a
		// snapshot (never observed, or observed-but-failed) keep the generic
		// ranking text.
		if rank.Explanation == disabledRankExplanation && !provider.ManualDisabled &&
			provider.Freshness != FreshnessMissing &&
			(provider.Quota == state.QuotaExhausted || provider.Availability == state.Unavailable) {
			if dailyBypass {
				reason = dailyFreeEnergyAvailableReason
			} else {
				reason = "ineligible: out of quota"
			}
		}
		// A signal-held gate names itself ahead of the ranking explanation: the
		// reason a provider is OFF must lead the row, and the ranking
		// explanation (why it ranks where it does) follows. A suspended quota
		// gate rides at the end as a policy fact: the raw out-of-quota
		// observation stands, and this names why no gate acts on it.
		if gate := provider.Gate; gate != nil && gate.Axis == state.OwnershipAxisSignal {
			reason = signalGateReason(gate) + "; " + reason
		}
		if provider.QuotaGateSuspended {
			reason += "; quota gating suspended"
		}
		status := mergedProviderStatus(provider)
		if dailyBypass && status == StatusUnavailable {
			// The bypass implies a fresh snapshot with usable daily energy, so
			// the only way this row read unavailable is the overage-driven
			// availability axis: present it as available, like the gate does.
			status = StatusAvailable
		}
		row := MergedStatusProvider{
			Provider:        provider.MappingID,
			Adapter:         provider.Adapter,
			ResetCredits:    cloneResetCredits(provider.ResetCredits),
			Status:          status,
			Rank:            rank.Rank,
			OffPeak:         rank.OffPeak,
			Eligible:        rank.Eligible,
			Reason:          reason,
			Gate:            cloneGateReport(provider.Gate),
			DailyFreeEnergy: cloneDailyFreeEnergy(provider.DailyFreeEnergy),
			Condition:       provider.Condition,
			Availability:    provider.SnapshotAvailability,
			Freshness:       provider.Freshness,
			Signal:          cloneFloat(provider.Signal),
		}
		// Observed-ness rides checked_at: fall back to the latest attempt's
		// time when no snapshot exists, so observed-but-failed rows stay
		// distinguishable from never-observed ones.
		row.CheckedAt = provider.CheckedAt
		if provider.LatestAttempt != nil {
			attempt := *provider.LatestAttempt
			row.LatestAttempt = &attempt
		}
		row.ObservationAt = provider.CheckedAt
		row.PollingStatus = providerPollingStatus(provider, s.asOf, s.evidence, s.pollerEnabled)
		if row.CheckedAt.IsZero() && provider.LatestAttempt != nil {
			row.CheckedAt = provider.LatestAttempt.CheckedAt
		}
		if provider.CheckedAt.After(report.LastChecked) {
			report.LastChecked = provider.CheckedAt
		}
		if len(provider.Windows) > 0 {
			row.Windows = cloneWindows(provider.Windows)
			// Mistral-family adapters mirror the Mistral Studio console's
			// one-decimal usage display; the underlying state keeps full precision.
			if provider.Adapter == "mistral" || provider.Adapter == "mistral-vibe" {
				for i, w := range row.Windows {
					if w.UsagePercent != nil {
						pct := math.Round(*w.UsagePercent*10) / 10
						row.Windows[i].UsagePercent = &pct
					}
				}
			}
		}
		row.NextResetAt = cloneTime(provider.NextResetAt)
		report.Providers = append(report.Providers, row)
	}

	report.Routes = make([]MergedStatusRoute, 0, len(s.routes))
	routeFailed := failedRouteKeys(s.routeErrors)
	for _, route := range s.routes {
		row := MergedStatusRoute{
			Name: route.Name, TargetID: route.TargetID, SourcePath: route.SourcePath,
			Desired:   append([]string(nil), route.Desired...),
			Effective: append([]string(nil), route.Effective...),
		}
		row.ProjectionError = routeFailed[route.TargetID+"\x00"+route.SourcePath]
		if !row.ProjectionError {
			row.Skipped = skippedModels(s.desired, s.observed, route)
		}
		report.Routes = append(report.Routes, row)
	}
	return report
}

// dailyFreeEnergyUsable reports whether the mapping's current daily free
// energy allowance passes the same eligibility check the provider gate applies
// before quota-derived gating (dailyFreeEnergyEligible). Mappings without a
// desired policy entry stay false.
func (s DiagnosticSnapshot) dailyFreeEnergyUsable(mappingID string) bool {
	mapping, ok := s.desired.Providers[policy.MappingID(mappingID)]
	if !ok {
		return false
	}
	return dailyFreeEnergyEligible(mappingID, mapping, s.observed.Providers[mappingID], s.asOf)
}

func providerPollingStatus(provider ProviderProjection, asOf time.Time, evidence *quota.EvidenceRegistry, pollerEnabled bool) string {
	if provider.Adapter == "" {
		return "unknown"
	}
	if !pollerEnabled {
		return "disabled"
	}
	if adapterSupport(provider.Adapter, asOf, evidence).Supported {
		return "enabled"
	}
	return "unsupported"
}

// failedRouteKeys indexes the route-scope projection errors by target and
// source path so a route projection failure suppresses skip synthesis.
func failedRouteKeys(errors []DiagnosticError) map[string]bool {
	failed := make(map[string]bool, len(errors))
	for _, e := range errors {
		if e.Scope == ErrorScopeRoute {
			failed[e.TargetID+"\x00"+e.SourcePath] = true
		}
	}
	return failed
}

// skippedModels diffs a route's desired chain against its effective chain and
// maps each skipped model to its provider mapping's drop condition. Entries
// are dropped only when their mapping's effective mode is disabled, so the
// condition mirrors EffectiveMode's three disabled-mode causes.
func skippedModels(desired policy.Desired, observed state.State, route RouteProjection) []SkippedModel {
	if len(route.Desired) == 0 {
		return nil
	}
	effective := make(map[string]bool, len(route.Effective))
	for _, entry := range route.Effective {
		effective[entry] = true
	}
	var skipped []SkippedModel
	for _, entry := range route.Desired {
		if effective[entry] {
			continue
		}
		reason := StatusDisabled
		if ref, err := reconcile.ParseModelRef(entry); err == nil {
			if mid, err := desired.ResolveModel(ref.Base); err == nil {
				if _, ok := observed.Providers[string(mid)]; ok {
					reason = dropCondition(aggregateMappingState(string(mid), observed.Providers))
				}
			}
		}
		skipped = append(skipped, SkippedModel{Model: entry, Reason: reason})
	}
	return skipped
}

// dropCondition names why a mode-disabled provider's models were dropped,
// mirroring state.EffectiveMode's disabled-mode causes. The generic
// "disabled" fallback covers corrupted axis values.
func dropCondition(ps state.ProviderState) string {
	switch {
	case ps.ManualDisabled:
		return "manual disable"
	case ps.Availability == state.Unavailable:
		return "unavailable"
	case ps.Quota == state.QuotaExhausted:
		return "quota exhausted"
	default:
		return StatusDisabled
	}
}

// mergedProviderStatus applies the consolidated status precedence:
//
//  1. disabled — manual disable wins over everything.
//  2. gated — an owned, non-conflicted ownership claim from an axis that
//     holds a healthy provider off (signal or reserve). A conflicted claim
//     means the live field is operator-controlled, so red `gated` there
//     would be the reverse lie; disabled-axis claims mean quota-unhealthy
//     and keep the availability status below.
//  3. enabled — never observed: no quota snapshot and no attempt. This
//     deliberately overrides the fail-closed Unavailable/Exhausted
//     aggregation result for never-observed quota-mapped providers,
//     for presentation in this view only.
//  4. unavailable — the availability axis says unreachable, or the provider
//     has been observed (attempt recorded) but never produced a snapshot.
//  5. available — reachable with a quota observation.
func mergedProviderStatus(provider ProviderProjection) string {
	if provider.ManualDisabled {
		return StatusDisabled
	}
	if g := provider.Gate; g != nil && !g.Conflict &&
		(g.Axis == state.OwnershipAxisSignal || g.Axis == state.OwnershipAxisReserve) {
		return StatusGated
	}
	if provider.Freshness == FreshnessMissing && provider.LatestAttempt == nil {
		return StatusEnabled
	}
	if provider.Availability == state.Unavailable {
		return StatusUnavailable
	}
	if !provider.CheckedAt.IsZero() {
		return StatusAvailable
	}
	return StatusUnavailable
}
