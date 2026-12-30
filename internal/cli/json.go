package cli

// JSON contract DTOs (AC.9): normative top-level JSON shapes for every command.
//
// Every --json invocation writes exactly one JSON object to stdout, including
// exit 1 and exit 2 outcomes. Timestamps are RFC3339 strings in UTC. Optional
// unavailable scalars/objects are omitted (not null/zero). Required arrays are
// present as []. JSON is ANSI-free.

import (
	"encoding/json"
	"io"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/doctor"
	"github.com/geofffranks/polytoken-quota/internal/reload"
	sanitizepkg "github.com/geofffranks/polytoken-quota/internal/sanitize"
	"github.com/geofffranks/polytoken-quota/internal/selection"
	"github.com/geofffranks/polytoken-quota/internal/service"
	"github.com/geofffranks/polytoken-quota/internal/validate"
)

// diagErrorJSON is one safe diagnostic error projection.
type diagErrorJSON struct {
	Scope      string `json:"scope"`
	MappingID  string `json:"mapping_id,omitempty"`
	TargetID   string `json:"target_id,omitempty"`
	SourcePath string `json:"source_path,omitempty"`
	Summary    string `json:"summary"`
}

// --- status JSON ---

// statusWindowJSON is one raw quota window in the status JSON envelope.
type statusWindowJSON struct {
	Name         string   `json:"name"`
	Used         *float64 `json:"used,omitempty"`
	Limit        *float64 `json:"limit,omitempty"`
	UsagePercent *float64 `json:"usage_percent,omitempty"`
	ResetAt      string   `json:"reset_at,omitempty"`
}

type statusAttemptJSON struct {
	Status    string `json:"status"`
	CheckedAt string `json:"checked_at,omitempty"`
	Error     string `json:"error,omitempty"`
}

type pendingDetailJSON struct {
	TargetID      string `json:"target_id"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
}

// statusProviderJSON is one provider row in the status JSON envelope.
type statusProviderJSON struct {
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Rank     int    `json:"rank"`
	OffPeak  bool   `json:"off_peak"`
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason"`
	// Freshness explicitly classifies the saved snapshot's age at as_of
	// against the mapping's freshness TTL: fresh, stale, or missing (never
	// observed).
	Freshness string `json:"freshness"`
	// Signal is the provider's current use-it-or-lose-it pace recomputed from
	// the saved snapshot at as_of (routing.ComputeSignal, the ranking's own
	// formula). Diagnostic-only — present whether or not any gate engages,
	// omitted when not computable, and a real zero stays present.
	Signal          *float64                       `json:"signal,omitempty"`
	Windows         []statusWindowJSON             `json:"windows"`
	DailyFreeEnergy *service.DailyFreeEnergyReport `json:"daily_free_energy,omitempty"`
	NextResetAt     string                         `json:"next_reset_at,omitempty"`
	// Condition names the adapter's sanitized out-of-quota condition behind a
	// fail-closed snapshot, windowless or not; empty otherwise.
	Condition string `json:"condition,omitempty"`
	// CheckedAt is the last observation time (snapshot, else latest attempt).
	CheckedAt     string             `json:"checked_at,omitempty"`
	LatestAttempt *statusAttemptJSON `json:"latest_attempt,omitempty"`
	ObservationAt string             `json:"observation_at,omitempty"`
	PollingStatus string             `json:"polling_status,omitempty"`
	// Availability is the stored snapshot's own availability
	// (available/unavailable/unknown); omitted when never observed.
	Availability string                     `json:"availability,omitempty"`
	Adapter      string                     `json:"adapter,omitempty"`
	ResetCredits *service.ResetCreditReport `json:"reset_credits,omitempty"`
}

// statusSkippedJSON is one desired model absent from the effective chain.
type statusSkippedJSON struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// statusRouteJSON is one route with desired/effective chains and skip reasons.
type statusRouteJSON struct {
	Name            string              `json:"name"`
	TargetID        string              `json:"target_id,omitempty"`
	SourcePath      string              `json:"source_path,omitempty"`
	Desired         []string            `json:"desired"`
	Effective       []string            `json:"effective"`
	Skipped         []statusSkippedJSON `json:"skipped,omitempty"`
	ProjectionError bool                `json:"projection_error,omitempty"`
}

// statusJSON is the normative top-level merged status shape:
//
//	{"as_of":"...Z","routing_enabled":true,"last_checked":"...Z","providers":[],
//	 "routes":[],"pending_targets":[],"problem":false,"errors":[],"error":"optional"}
type statusJSON struct {
	RoutingEnabled bool `json:"routing_enabled"`
	// ProviderOnly marks the opt-in provider-only policy mode: routes are
	// empty by design, never because data was silently dropped.
	ProviderOnly bool `json:"provider_only"`
	// AsOf identifies the evaluation instant every time-sensitive projection
	// in the envelope was computed at (freshness, signal, next reset); omitted
	// only when no diagnostic evaluation produced a clock sample.
	AsOf           string               `json:"as_of,omitempty"`
	LastChecked    string               `json:"last_checked,omitempty"`
	Providers      []statusProviderJSON `json:"providers"`
	Routes         []statusRouteJSON    `json:"routes"`
	PendingTargets []string             `json:"pending_targets"`
	PendingDetails []pendingDetailJSON  `json:"pending_details,omitempty"`
	Problem        bool                 `json:"problem"`
	Errors         []diagErrorJSON      `json:"errors"`
	Error          string               `json:"error,omitempty"`
}

func statusEnvelope(r service.MergedStatusReport) statusJSON {
	out := statusJSON{
		RoutingEnabled: r.RoutingEnabled, ProviderOnly: r.ProviderOnly, Problem: r.Problem,
		PendingTargets: append([]string{}, r.PendingTargets...), Error: r.Error,
	}
	if !r.AsOf.IsZero() {
		out.AsOf = r.AsOf.UTC().Format(time.RFC3339)
	}
	if !r.LastChecked.IsZero() {
		out.LastChecked = r.LastChecked.UTC().Format(time.RFC3339)
	}
	for _, p := range r.Providers {
		pj := statusProviderJSON{
			Provider: p.Provider, Status: p.Status, Rank: p.Rank,
			OffPeak: p.OffPeak, Eligible: p.Eligible, Reason: p.Reason,
			Condition: p.Condition, Freshness: string(p.Freshness), Signal: p.Signal,
			Adapter: p.Adapter, ResetCredits: p.ResetCredits, DailyFreeEnergy: p.DailyFreeEnergy,
		}
		if !p.CheckedAt.IsZero() {
			pj.CheckedAt = p.CheckedAt.UTC().Format(time.RFC3339)
		}
		if p.LatestAttempt != nil {
			aj := &statusAttemptJSON{Status: string(p.LatestAttempt.Status), Error: validate.DefaultSanitize([]byte(p.LatestAttempt.Error))}
			if !p.LatestAttempt.CheckedAt.IsZero() {
				aj.CheckedAt = p.LatestAttempt.CheckedAt.UTC().Format(time.RFC3339)
			}
			pj.LatestAttempt = aj
		}
		if !p.ObservationAt.IsZero() {
			pj.ObservationAt = p.ObservationAt.UTC().Format(time.RFC3339)
		}
		pj.PollingStatus = p.PollingStatus
		if p.Availability != "" {
			pj.Availability = string(p.Availability)
		}
		for _, win := range p.Windows {
			wj := statusWindowJSON{Name: win.Name, Used: win.Used, Limit: win.Limit, UsagePercent: win.UsagePercent}
			if win.ResetAt != nil {
				wj.ResetAt = win.ResetAt.UTC().Format(time.RFC3339)
			}
			pj.Windows = append(pj.Windows, wj)
		}
		if pj.Windows == nil {
			pj.Windows = []statusWindowJSON{}
		}
		if p.NextResetAt != nil {
			pj.NextResetAt = p.NextResetAt.UTC().Format(time.RFC3339Nano)
		}
		out.Providers = append(out.Providers, pj)
	}
	if out.Providers == nil {
		out.Providers = []statusProviderJSON{}
	}
	for _, route := range r.Routes {
		rj := statusRouteJSON{
			Name: route.Name, TargetID: route.TargetID, SourcePath: route.SourcePath,
			ProjectionError: route.ProjectionError,
			Desired:         append([]string{}, route.Desired...), Effective: append([]string{}, route.Effective...),
		}
		for _, s := range route.Skipped {
			rj.Skipped = append(rj.Skipped, statusSkippedJSON{Model: s.Model, Reason: s.Reason})
		}
		out.Routes = append(out.Routes, rj)
	}
	if out.Routes == nil {
		out.Routes = []statusRouteJSON{}
	}
	if out.PendingTargets == nil {
		out.PendingTargets = []string{}
	}
	for _, detail := range r.PendingDetails {
		pj := pendingDetailJSON{TargetID: sanitizepkg.Identifier(detail.TargetID)}
		if !detail.LastAttemptAt.IsZero() {
			pj.LastAttemptAt = detail.LastAttemptAt.UTC().Format(time.RFC3339)
		}
		out.PendingDetails = append(out.PendingDetails, pj)
	}
	for _, e := range r.Errors {
		out.Errors = append(out.Errors, diagErrorJSON{Scope: string(e.Scope), MappingID: e.MappingID, TargetID: e.TargetID, SourcePath: e.SourcePath, Summary: e.Summary})
	}
	if out.Errors == nil {
		out.Errors = []diagErrorJSON{}
	}
	return out
}

// --- doctor JSON ---

// findingJSON is one doctor finding in the doctor JSON envelope.
type findingJSON struct {
	Code        string          `json:"code"`
	Message     string          `json:"message"`
	TargetID    string          `json:"target_id,omitempty"`
	File        string          `json:"file,omitempty"`
	Chain       string          `json:"chain,omitempty"`
	Remediation string          `json:"remediation,omitempty"`
	Severity    doctor.Severity `json:"severity"`
}

// doctorJSON is the normative top-level doctor shape:
//
//	{"as_of":"...Z","actionable":false,"findings":[],"recovered":[],"error":"optional"}
type doctorJSON struct {
	AsOf       time.Time       `json:"as_of"`
	Actionable bool            `json:"actionable"`
	Findings   []findingJSON   `json:"findings"`
	Recovered  []recoveredJSON `json:"recovered"`
	Error      string          `json:"error,omitempty"`
}

type recoveredJSON struct {
	TargetID string `json:"target_id"`
	Stage    string `json:"stage"`
	Summary  string `json:"summary"`
}

func doctorEnvelope(r doctor.Report) doctorJSON {
	out := doctorJSON{AsOf: r.AsOf, Actionable: r.Actionable()}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, findingJSON{
			Code: f.Code, Message: f.Message, TargetID: f.TargetID,
			File: f.File, Chain: f.Chain, Remediation: f.Remediation, Severity: f.Severity,
		})
	}
	if out.Findings == nil {
		out.Findings = []findingJSON{}
	}
	for _, rec := range r.Recovered {
		out.Recovered = append(out.Recovered, recoveredJSON{
			TargetID: rec.TargetID, Stage: rec.Stage,
			Summary: validate.DefaultSanitize([]byte(rec.Summary)),
		})
	}
	if out.Recovered == nil {
		out.Recovered = []recoveredJSON{}
	}
	return out
}

// --- check/reconcile/mutation JSON ---

// attemptJSON is one sanitized quota attempt diagnostic.
type attemptJSON struct {
	MappingID string `json:"mapping_id"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
}

// targetJSON is one mutation target diagnostic.
type targetJSON struct {
	TargetID string `json:"target_id"`
	Pending  bool   `json:"pending"`
	Stage    string `json:"stage,omitempty"`
	// ProviderGates carries the provider-only gate summary when the pass ran
	// the provider gate; omitted otherwise (legacy targets never set it).
	ProviderGates []service.ProviderGateSummary `json:"provider_gates,omitempty"`
}

// mutationJSON is the normative top-level check/mutation shape:
//
//	{"accepted":true,"revision":2,"problem":false,"attempts":[],"targets":[],"reload":{...},"error":"optional"}
type mutationJSON struct {
	Accepted bool          `json:"accepted"`
	Revision uint64        `json:"revision"`
	Problem  bool          `json:"problem"`
	Attempts []attemptJSON `json:"attempts"`
	Targets  []targetJSON  `json:"targets"`
	// Reload is the optional post-commit session reload summary; omitted
	// when no reload ran.
	Reload *reloadJSON `json:"reload,omitempty"`
	Error  string      `json:"error,omitempty"`
}

// reloadSessionJSON is one session result in the mutation reload section.
type reloadSessionJSON struct {
	SessionID string `json:"session_id,omitempty"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

// reloadJSON is the post-commit session reload summary in the mutation
// envelope: flex-prep status, discovery status, and one entry per session.
type reloadJSON struct {
	FlexPrep        string              `json:"flex_prep"`
	FlexReason      string              `json:"flex_reason,omitempty"`
	Discovery       string              `json:"discovery"`
	DiscoveryReason string              `json:"discovery_reason,omitempty"`
	Discovered      int                 `json:"discovered"`
	Sessions        []reloadSessionJSON `json:"sessions"`
}

func mutationEnvelope(o service.Outcome) mutationJSON {
	out := mutationJSON{Accepted: o.Accepted, Revision: o.Revision, Problem: o.Problem}
	if o.Error != nil {
		out.Error = validate.DefaultSanitize([]byte(o.Error.Error()))
	}
	for _, a := range o.ProviderAttempts {
		out.Attempts = append(out.Attempts, attemptJSON{MappingID: a.MappingID, Status: a.Status, Error: a.Error})
	}
	if out.Attempts == nil {
		out.Attempts = []attemptJSON{}
	}
	for _, t := range o.Targets {
		tj := targetJSON{TargetID: t.TargetID, Pending: t.Pending != nil, ProviderGates: t.ProviderGates}
		if t.Pending != nil {
			tj.Stage = t.Pending.Stage
		}
		out.Targets = append(out.Targets, tj)
	}
	if out.Targets == nil {
		out.Targets = []targetJSON{}
	}
	if o.Reload != nil {
		out.Reload = reloadDTO(*o.Reload)
	}
	return out
}

// reloadDTO maps the reload summary into the envelope shape. Every reason is
// already a fixed code; the sessions array is always present, never null.
func reloadDTO(summary reload.ReloadSummary) *reloadJSON {
	out := &reloadJSON{
		FlexPrep:        string(summary.FlexPrep),
		FlexReason:      summary.FlexReason,
		Discovery:       string(summary.Discovery),
		DiscoveryReason: summary.DiscoveryReason,
		Discovered:      summary.Discovered,
		Sessions:        []reloadSessionJSON{},
	}
	for _, s := range summary.Sessions {
		out.Sessions = append(out.Sessions, reloadSessionJSON{
			SessionID: s.SessionID,
			Status:    string(s.Status),
			Reason:    s.Reason,
		})
	}
	return out
}

// --- select / select-eval JSON ---

// selectJSONVersion is the schema version of the select and select-eval JSON
// envelopes.
const selectJSONVersion = 1

// selectStatusError is the select envelope status for a fatal failure
// (exit 1). Safe statuses — confirmed, uncertain, no_selection,
// assessment_unavailable — are the runner's SelectStatus values.
const selectStatusError = "error"

// selectOutcomeJSON is the normative top-level select shape. Model and every
// contextual field are nullable: a selection always names a status, and only
// a selection names a model. The one exception is probabilities, which the
// envelope always renders as an object — {} when empty, never null.
//
//	{"version":1,"status":"confirmed","reason":"fresh_quota_evidence",
//	 "phase":"execute","tier":"normal","model":"codex/example(high)",
//	 "mapping":"codex","headroom":0.9,"evidence":null,
//	 "assessed_tier":null,"assessed_model":null,"confidence":0,"probabilities":{},
//	 "abstained":false,"explicit_tier":true,"refreshed":false,
//	 "as_of":"...Z","evidence_checked_at":null,"error":"optional"}
type selectOutcomeJSON struct {
	Version           int                `json:"version"`
	Status            string             `json:"status"`
	Reason            string             `json:"reason"`
	Phase             string             `json:"phase"`
	Tier              *string            `json:"tier"`
	Model             *string            `json:"model"`
	Mapping           *string            `json:"mapping"`
	Headroom          *float64           `json:"headroom"`
	Evidence          *string            `json:"evidence"`
	AssessedTier      *string            `json:"assessed_tier"`
	AssessedModel     *string            `json:"assessed_model"`
	Confidence        float64            `json:"confidence"`
	Probabilities     map[string]float64 `json:"probabilities"`
	Abstained         bool               `json:"abstained"`
	ExplicitTier      bool               `json:"explicit_tier"`
	Refreshed         bool               `json:"refreshed"`
	AsOf              *string            `json:"as_of"`
	EvidenceCheckedAt *string            `json:"evidence_checked_at"`
	Error             string             `json:"error,omitempty"`
}

// selectEnvelope renders one select outcome as the version-1 envelope. Every
// free string is sanitized — policy phase names included, exactly as the text
// path sanitizes them: the envelope can carry operator-authored identifiers
// but never task text, credentials, or raw remote response content. Fatal
// failures render through selectErrorEnvelope instead: by the time an outcome
// exists the invocation is known-safe.
func selectEnvelope(o selection.SelectOutcome) selectOutcomeJSON {
	out := selectOutcomeJSON{
		Version:   selectJSONVersion,
		Status:    string(o.Status),
		Reason:    o.Reason,
		Phase:     validate.DefaultSanitize([]byte(o.Phase)),
		Abstained: o.Abstained,
		// Tier is populated only for an operator-supplied explicit tier or
		// a successful assessment; AssessedTier marks the assessment-derived
		// tiers and Abstained marks abstention, so what remains here is
		// exactly the explicit local tier — including a no_selection run,
		// whose Result is zero and must not gate the flag.
		ExplicitTier:  o.AssessedTier == "" && !o.Abstained && o.Tier != "",
		Refreshed:     o.Refreshed,
		Confidence:    o.Confidence,
		Probabilities: o.Probabilities,
	}
	if out.Probabilities == nil {
		out.Probabilities = map[string]float64{}
	}
	if o.Tier != "" {
		tier := string(o.Tier)
		out.Tier = &tier
	}
	if o.AssessedTier != "" {
		tier := string(o.AssessedTier)
		out.AssessedTier = &tier
	}
	if o.AssessedModel != "" {
		model := validate.DefaultSanitize([]byte(o.AssessedModel))
		out.AssessedModel = &model
	}
	if o.Result.Reference != "" {
		model := validate.DefaultSanitize([]byte(o.Result.Reference))
		out.Model = &model
	}
	if o.Result.Mapping != "" {
		mapping := validate.DefaultSanitize([]byte(o.Result.Mapping))
		out.Mapping = &mapping
	}
	out.Headroom = o.Result.Headroom
	if o.Result.Evidence != "" {
		evidence := validate.DefaultSanitize([]byte(o.Result.Evidence))
		out.Evidence = &evidence
	}
	if !o.AsOf.IsZero() {
		asOf := o.AsOf.UTC().Format(time.RFC3339)
		out.AsOf = &asOf
	}
	if o.EvidenceCheckedAt != nil {
		checkedAt := o.EvidenceCheckedAt.UTC().Format(time.RFC3339)
		out.EvidenceCheckedAt = &checkedAt
	}
	return out
}

// selectErrorEnvelope renders one fatal select failure as the version-1
// envelope: the error status, the sanitized message, and the same field
// shape as every other envelope — including the empty probabilities object,
// which is never null even for a fatal failure.
func selectErrorEnvelope(msg string) selectOutcomeJSON {
	return selectOutcomeJSON{
		Version:       selectJSONVersion,
		Status:        selectStatusError,
		Probabilities: map[string]float64{},
		Error:         msg,
	}
}

// evalReportJSON is the normative top-level select-eval shape: the schema
// version, an optional fatal error, and the safe evaluation report.
//
//	{"version":1,"error":"optional","report":{...selection.Report...}}
type evalReportJSON struct {
	Version int               `json:"version"`
	Error   string            `json:"error,omitempty"`
	Report  *selection.Report `json:"report,omitempty"`
}

// evalEnvelope renders one evaluation report as the version-1 envelope.
func evalEnvelope(r selection.Report) evalReportJSON {
	return evalReportJSON{Version: selectJSONVersion, Report: &r}
}

// encodeJSON writes exactly one JSON object to w. stderr stays empty except on
// encoder failure.
func encodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
