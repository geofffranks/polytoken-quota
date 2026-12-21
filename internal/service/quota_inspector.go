package service

// Quota probe construction for the doctor. buildDoctorQuotaProbes builds
// sanitized doctor.QuotaProbe values from the preloaded observed state, the
// desired policy (for freshness TTL and adapter name), and the evidence gate
// (for adapter support), then delegates to the pure doctor.QuotaFindings.
// It also checks the write-ahead journal to detect an interrupted quota-check
// reconcile. It is read-only: it never mutates state, policy, or files, and it
// never loads state or policy.

import (
	"os"
	"sort"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/doctor"
	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

// doctorQuotaInputs carries the preloaded inputs needed to build quota probes
// for the doctor. It is pure data: the caller (Coordinator.Doctor) assembles it
// from the shared DiagnosticSnapshot so no duplicate loads occur.
type doctorQuotaInputs struct {
	observed    state.State
	desired     policy.Desired
	now         time.Time
	evidence    *quota.EvidenceRegistry
	journalPath string
}

// buildDoctorQuotaProbes builds probes from the preloaded observed state +
// desired policy + evidence gate. It mirrors the prior quotaDoctorInspector
// aggregation logic (mapping IDs, freshness TTL, adapter support) without
// re-loading state or policy.
func buildDoctorQuotaProbes(in doctorQuotaInputs) ([]doctor.QuotaProbe, bool) {
	// Build freshness TTL, adapter, and quota-gate lookups from policy, keyed
	// by mapping ID. QuotaPoller observations are keyed by mapping ID.
	type qcfg struct {
		ttl           time.Duration
		adapter       string
		gateSuspended bool
	}
	configs := map[string]qcfg{}
	configured := make(map[string][]string, len(in.desired.Providers))
	for mappingID, m := range in.desired.Providers {
		id := string(mappingID)
		configured[id] = []string{id}
		if m.Quota != nil {
			configs[id] = qcfg{ttl: m.Quota.FreshnessTTL, adapter: m.Quota.Adapter, gateSuspended: reconcile.QuotaGateExempt(m)}
		}
	}
	sorted := aggregateProviderNames(configured, in.observed.Providers)
	sort.Strings(sorted)

	probes := make([]doctor.QuotaProbe, 0, len(sorted))
	for _, name := range sorted {
		ps := in.observed.Providers[name]
		cfg, configuredMapping := configs[name]
		// Doctor needs the provider's explicit unavailable observation, not
		// the unknown availability used to keep routing disabled.
		if configuredMapping && (ps.QuotaSnapshot == nil || ps.QuotaSnapshot.Availability != quota.QuotaUnavailable) {
			ps = aggregateMappingState(name, in.observed.Providers)
		}
		if ps.Availability == state.Unavailable && ps.QuotaSnapshot == nil {
			ps.QuotaSnapshot = &quota.QuotaSnapshot{MappingID: name, Availability: quota.QuotaUnknown, Status: quota.SourcePartial}
		}
		support := adapterSupport(cfg.adapter, in.now, in.evidence)
		probes = append(probes, doctor.QuotaProbe{
			Provider:           name,
			HasQuotaConfig:     configuredMapping,
			FreshnessTTL:       cfg.ttl,
			Snapshot:           ps.QuotaSnapshot,
			Attempt:            ps.QuotaAttempt,
			Supported:          support.Supported,
			SupportReason:      support.Reason,
			QuotaGateSuspended: configuredMapping && cfg.gateSuspended,
		})
	}

	reconcilePending := false
	if in.journalPath != "" {
		if _, err := os.Stat(in.journalPath); err == nil {
			reconcilePending = true
		}
	}
	return probes, reconcilePending
}

// adapterSupport checks the evidence gate for a named adapter using the same
// registry owned by the production poller. Required contracts come from the
// adapter's own metadata, so an adapter with multiple mandatory contracts
// (mistral: budget + spending limits) is unsupported unless every one of them
// is fresh, while codex polling support stays usage-only. A nil registry is
// empty and therefore fail-closed; this function never registers or refreshes
// evidence.
func adapterSupport(adapter string, now time.Time, reg *quota.EvidenceRegistry) quota.SupportStatus {
	if adapter == "" {
		return quota.SupportStatus{}
	}
	if reg == nil {
		reg = quota.NewEvidenceRegistry()
	}
	def, ok := quota.AdapterDefinitionFor(adapter)
	if !ok {
		return quota.SupportStatus{
			Supported: false,
			Reason:    "unknown quota adapter " + adapter + "; record evidence before enabling",
		}
	}
	return quota.SupportFromAdapter(def, reg, now)
}
