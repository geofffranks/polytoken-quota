// Package service holds the reconciler's service-level types. Outcome is the
// shared result every Mutator operation returns and that the CLI maps to a
// process exit code.
package service

import (
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/reload"
	"github.com/geofffranks/polytoken-quota/internal/state"
	"github.com/geofffranks/polytoken-quota/internal/validate"
)

// TargetOutcome describes the result of attempting to reconcile a single target
// (the global target or a registered project target).
type TargetOutcome struct {
	TargetID          string
	AttemptedRevision uint64
	AppliedRevision   uint64
	// Pending is non-nil when the target could not be fully reconciled.
	Pending *state.ApplyFailure
	// StagingRoot is populated only when an explicitly requested dry-run retains
	// a failed staging candidate for diagnosis.
	StagingRoot string
	// Trace carries the verbose decision data (provider modes, ranking, chain
	// survivors, edits). It is populated only when the caller requests --verbose.
	Trace *ReconcileTrace
	// Diagnostic carries the ephemeral full sanitized diagnostics for verbose
	// reconcile rendering: the external validation output, or the sanitized
	// error chain of a polytoken-quota-own failure. Like Trace it is never
	// persisted; unlike Trace it is populated regardless of --verbose, and
	// rendering is decided by the CLI.
	Diagnostic *validate.CommandDiagnostic
	// Prepare carries the hash-based preparation result when staging succeeded.
	// It is the change-qualification data used by history recording. It is nil
	// when staging was not reached or the candidate was cleaned up.
	Prepare *PrepareResult
	// Skipped carries sanitized diagnostics for managed tier-default fields the
	// plan deliberately left operator-owned (the composed config surface uses
	// modelgroups). It is populated whenever a plan rendered; rendering is
	// decided by the CLI.
	Skipped []reconcile.SkippedEdit
	// ProviderGates carries the sanitized per-provider gate summary of a
	// provider-only pass (signal verdicts, pool skips, axis attribution). It
	// is populated whenever a gate plan rendered, including dry runs (which
	// report the same rows without publishing); rendering is decided by the
	// CLI.
	ProviderGates []ProviderGateSummary
}

// Outcome is the result of a mutation operation. Accepted is false when the
// operation was rejected (e.g. init refused to overwrite desired.yaml).
type Outcome struct {
	Accepted bool
	// HandledWithoutRevision is true when a valid command was durably processed
	// without target mutation. Ignored stale hooks and idempotent manual no-ops
	// also leave the revision unchanged; an equal-timestamp no-change event may
	// advance arrival/revision metadata while still skipping target processing.
	HandledWithoutRevision bool
	// DurabilityFailure distinguishes a save failure from an ordinary rejection;
	// both are non-success at the CLI boundary, but the flag prevents callers from
	// claiming that an event was durable.
	DurabilityFailure bool
	Revision          uint64
	Targets           []TargetOutcome
	Error             error
	// Problem is true when an accepted observation transition left a pending
	// provider problem (a failed poll attempt) even when no target is pending,
	// or a post-commit session reload surfaced failures. The CLI maps it to
	// exit code 2 alongside PendingCount. It is set only by QuotaCheck and by
	// the post-commit reload trigger (which manual provider toggles also run);
	// no other mutator sets it, so their exit codes are unchanged.
	Problem bool
	// Reload carries the best-effort session reload summary when a committing
	// transaction ran the post-commit reload (check --reconcile
	// --reload-sessions, or a provider-only manual toggle after a real enabled
	// change). Nil means no reload ran. Reload failures fold into Problem;
	// Error and Accepted are never changed by a reload.
	Reload *reload.ReloadSummary
	// ProviderAttempts carries sanitized quota polling diagnostics for CLI reports.
	ProviderAttempts []QuotaAttemptDiagnostic
	// Migration is the provider-only migration preview, set by a provider-only
	// init that replaced an existing policy. It documents the legacy
	// quota-authored edits that persist as operator-owned plus backup/journal
	// references and rollback guidance. Nil for every other transaction.
	Migration *MigrationPreview
}

// PendingCount returns the number of targets that remain pending (not fully
// reconciled).
func (o Outcome) PendingCount() int {
	n := 0
	for _, t := range o.Targets {
		if t.Pending != nil {
			n++
		}
	}
	return n
}
