package service

// The post-commit session reload trigger (LAP-414). After a transaction that
// opts in commits a real providers.<id>.enabled change, transact runs the
// best-effort reload outside the mutation lock and folds the summary into the
// returned Outcome. The trigger is the proven enabled-field change itself:
// legacy chain edits (models.<base>.enabled) never match, so legacy
// chain-manage paths never reload.

import (
	"context"

	"github.com/geofffranks/polytoken-quota/internal/reconcile"
)

// maybeReloadSessions runs the best-effort session reload after a committed
// transaction when all trigger conditions hold: the reloader is wired, the
// transaction was accepted, the pass proves a real providers.<id>.enabled
// change, and the operation kind/opt-in gate passes (QuotaCheck only with
// --reconcile --reload-sessions; provider-only manual toggles always). It
// runs after the mutation lock is released. The summary is folded into the
// outcome: failures set Problem (exit 2) while Error and Accepted are never
// changed — the committed quota edit is never failed or rolled back.
func (c *Coordinator) maybeReloadSessions(ctx context.Context, kind transactionKind, in transactionInput, out Outcome) Outcome {
	if c.Reloader == nil || !out.Accepted || !hasProvenEnabledChange(out.Targets) {
		return out
	}
	switch kind {
	case txQuotaCheck:
		if !in.Reconcile || !in.ReloadSessions {
			return out
		}
	case txDisable, txEnable:
		// Manual provider toggles reload without an opt-in flag.
	default:
		return out
	}
	summary := c.Reloader.ReloadAfterEnabledChange(ctx)
	out.Reload = &summary
	if summary.HasFailures() {
		out.Problem = true
	}
	return out
}

// hasProvenEnabledChange reports whether a committed pass changed any
// providers.<id>.enabled field. It is the slimmed form of the former notice
// extraction: the field identity is all that matters — no notice attribution.
// A removed key counts as an edit (it commits the default-enabled baseline),
// mirroring the committed effect.
func hasProvenEnabledChange(outcomes []TargetOutcome) bool {
	for _, outcome := range outcomes {
		if outcome.Prepare == nil {
			continue
		}
		for _, edit := range outcome.Prepare.ChangedEdits {
			if isProviderEnabledEdit(edit) {
				return true
			}
		}
	}
	return false
}

// isProviderEnabledEdit reports whether one prepared edit is a
// providers.<id>.enabled change on the global configuration.
func isProviderEnabledEdit(edit reconcile.FieldEdit) bool {
	return edit.File == "config.yaml" && len(edit.Path) == 3 &&
		edit.Path[0] == "providers" && edit.Path[2] == "enabled"
}
