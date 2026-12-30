package service

// Post-commit session reload trigger tests (LAP-414). The trigger fires iff a
// committed pass proves a real providers.<id>.enabled change and the
// operation kind/opt-in gate passes: check --reconcile --reload-sessions and
// provider-only manual toggles. Legacy chain edits, refusals, save failures,
// and no-change passes never reload. The end-to-end suites run the real
// coordinator path over the gate fixture with a spied reloader.

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/publish"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/reload"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

// reloadSpy records reload invocations and returns a canned summary.
type reloadSpy struct {
	calls   int
	summary reload.ReloadSummary
	// onCall, when set, runs at invocation time before the summary returns.
	onCall func()
}

func (s *reloadSpy) ReloadAfterEnabledChange(context.Context) reload.ReloadSummary {
	s.calls++
	if s.onCall != nil {
		s.onCall()
	}
	return s.summary
}

func failingSummary() reload.ReloadSummary {
	return reload.ReloadSummary{
		FlexPrep:  reload.FlexRan,
		Discovery: reload.DiscoveryOK,
		Sessions: []reload.SessionResult{{
			SessionID: "sess",
			Status:    reload.SessionFailed,
			Reason:    reload.ReasonHTTP401,
		}},
	}
}

func enabledEdit(id string) reconcile.FieldEdit {
	on := false
	return reconcile.FieldEdit{File: "config.yaml", Path: []string{"providers", id, "enabled"}, Enabled: &on}
}

func modelEdit(base string) reconcile.FieldEdit {
	on := false
	return reconcile.FieldEdit{File: "config.yaml", Path: []string{"models", base, "enabled"}, Enabled: &on}
}

func outcomesWithEdits(edits ...reconcile.FieldEdit) []TargetOutcome {
	return []TargetOutcome{{TargetID: "global", Prepare: &PrepareResult{ChangedEdits: edits}}}
}

func TestHasProvenEnabledChange(t *testing.T) {
	remove := reconcile.FieldEdit{File: "config.yaml", Path: []string{"providers", "gp", "enabled"}, Remove: true}
	cases := []struct {
		name     string
		outcomes []TargetOutcome
		want     bool
	}{
		{"no outcomes", nil, false},
		{"outcome without prepare", []TargetOutcome{{TargetID: "global"}}, false},
		{"provider enabled set", outcomesWithEdits(enabledEdit("gp")), true},
		{"provider enabled removed", outcomesWithEdits(remove), true},
		{"legacy model edit only", outcomesWithEdits(modelEdit("codex/gpt")), false},
		{"mixed edits", outcomesWithEdits(modelEdit("codex/gpt"), enabledEdit("gp")), true},
		{"non-global file", []TargetOutcome{{Prepare: &PrepareResult{ChangedEdits: []reconcile.FieldEdit{{File: "project.yaml", Path: []string{"providers", "gp", "enabled"}, Remove: true}}}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasProvenEnabledChange(tc.outcomes); got != tc.want {
				t.Fatalf("hasProvenEnabledChange = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMaybeReloadSessionsGating(t *testing.T) {
	proven := outcomesWithEdits(enabledEdit("gp"))
	legacy := outcomesWithEdits(modelEdit("codex/gpt"))
	cases := []struct {
		name string
		spy  *reloadSpy
		kind transactionKind
		in   transactionInput
		out  Outcome
		want int
	}{
		{"no reloader wired", nil, txQuotaCheck, transactionInput{Reconcile: true, ReloadSessions: true}, Outcome{Accepted: true, Targets: proven}, 0},
		{"rejected outcome", &reloadSpy{}, txQuotaCheck, transactionInput{Reconcile: true, ReloadSessions: true}, Outcome{Accepted: false, Targets: proven}, 0},
		{"no proven edit", &reloadSpy{}, txQuotaCheck, transactionInput{Reconcile: true, ReloadSessions: true}, Outcome{Accepted: true, Targets: legacy}, 0},
		{"check without opt-in", &reloadSpy{}, txQuotaCheck, transactionInput{Reconcile: true}, Outcome{Accepted: true, Targets: proven}, 0},
		{"check without reconcile", &reloadSpy{}, txQuotaCheck, transactionInput{ReloadSessions: true}, Outcome{Accepted: true, Targets: proven}, 0},
		{"check with opt-in", &reloadSpy{}, txQuotaCheck, transactionInput{Reconcile: true, ReloadSessions: true}, Outcome{Accepted: true, Targets: proven}, 1},
		{"manual disable", &reloadSpy{}, txDisable, transactionInput{}, Outcome{Accepted: true, Targets: proven}, 1},
		{"manual enable", &reloadSpy{}, txEnable, transactionInput{}, Outcome{Accepted: true, Targets: proven}, 1},
		{"legacy reconcile", &reloadSpy{}, txReconcile, transactionInput{}, Outcome{Accepted: true, Targets: proven}, 0},
		{"legacy init", &reloadSpy{}, txInit, transactionInput{}, Outcome{Accepted: true, Targets: proven}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Coordinator{Reloader: tc.spy}
			if tc.spy == nil {
				c = &Coordinator{}
			}
			out := c.maybeReloadSessions(context.Background(), tc.kind, tc.in, tc.out)
			if tc.spy != nil && tc.spy.calls != tc.want {
				t.Fatalf("reload calls = %d, want %d", tc.spy.calls, tc.want)
			}
			if tc.want == 0 && out.Reload != nil {
				t.Fatalf("reload summary folded without a trigger: %+v", out.Reload)
			}
		})
	}
}

func TestMaybeReloadSessionsFoldsSummaryAndSetsProblem(t *testing.T) {
	spy := &reloadSpy{summary: failingSummary()}
	c := &Coordinator{Reloader: spy}
	out := c.maybeReloadSessions(context.Background(), txQuotaCheck,
		transactionInput{Reconcile: true, ReloadSessions: true},
		Outcome{Accepted: true, Targets: outcomesWithEdits(enabledEdit("gp"))})
	if !out.Accepted || out.Error != nil {
		t.Fatalf("reload must never change Accepted or Error: %+v", out)
	}
	if out.Reload == nil || !reflect.DeepEqual(*out.Reload, spy.summary) {
		t.Fatalf("reload summary not folded: %+v", out.Reload)
	}
	if !out.Problem {
		t.Fatal("reload failure must set Problem")
	}
}

// gateReloadCoordinator wires the gate fixture coordinator with a reload spy
// and a lock wrapper that records whether the mutation lock is held.
type lockProbe struct {
	inner  publish.Locker
	held   atomic.Int32
	errMsg *string
}

func (l *lockProbe) Lock(ctx context.Context) (func() error, error) {
	unlock, err := l.inner.Lock(ctx)
	if err != nil {
		return nil, err
	}
	l.held.Store(1)
	return func() error {
		l.held.Store(0)
		return unlock()
	}, nil
}

func (f *gateFixture) reloadCoordinator(spy *reloadSpy) *Coordinator {
	coord := f.coordinator()
	coord.Reloader = spy
	return coord
}

func TestCheckReconcileReloadSessionsEndToEnd(t *testing.T) {
	t.Run("gate-committed disable triggers exactly one reload", func(t *testing.T) {
		f := newGateFixture(t, []string{"gp", "pp"}, nil)
		for _, id := range []string{"gp", "pp"} {
			f.desired.Providers[policy.MappingID(id)] = policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "codex", FreshnessTTL: 30 * time.Minute, BalanceGroup: "default", Weight: 1}}
		}
		f.seedState(2, map[string]state.ProviderState{
			"gp": {Quota: state.QuotaLow, Availability: state.Available},
			"pp": {Quota: state.QuotaLow, Availability: state.Available},
		}, nil)

		spy := &reloadSpy{}
		coord := f.reloadCoordinator(spy)
		coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
			"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
			"pp": {MappingID: "pp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		}}
		// Two providers change in one pass: exactly one reload round.
		out := coord.QuotaCheck(context.Background(), "", true, true)
		if !out.Accepted || out.PendingCount() != 0 {
			t.Fatalf("out=%+v err=%v", out, out.Error)
		}
		if spy.calls != 1 {
			t.Fatalf("reload calls = %d, want 1 (one round for multiple changed providers)", spy.calls)
		}
		if out.Reload == nil || !reflect.DeepEqual(*out.Reload, spy.summary) {
			t.Fatal("reload summary not folded into the outcome")
		}
		if !strings.Contains(f.readGlobalConfig(), "enabled: false") {
			t.Fatal("gate did not commit the disable")
		}
	})

	t.Run("no opt-in means no action", func(t *testing.T) {
		f := newGateFixture(t, []string{"gp"}, nil)
		f.desired.Providers[policy.MappingID("gp")] = policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "codex", FreshnessTTL: 30 * time.Minute, BalanceGroup: "default", Weight: 1}}
		f.seedState(2, map[string]state.ProviderState{"gp": {Quota: state.QuotaLow, Availability: state.Available}}, nil)
		spy := &reloadSpy{}
		coord := f.reloadCoordinator(spy)
		coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
			"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		}}
		out := coord.QuotaCheck(context.Background(), "", true, false)
		if !out.Accepted {
			t.Fatalf("out=%+v", out)
		}
		if spy.calls != 0 {
			t.Fatalf("reload calls = %d without --reload-sessions, want 0", spy.calls)
		}
		if out.Reload != nil {
			t.Fatal("reload summary folded without the opt-in")
		}
	})

	t.Run("no change means no action", func(t *testing.T) {
		f := newGateFixture(t, []string{"gp"}, nil)
		f.desired.Providers[policy.MappingID("gp")] = policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "codex", FreshnessTTL: 30 * time.Minute, BalanceGroup: "default", Weight: 1}}
		f.seedState(2, map[string]state.ProviderState{"gp": {Quota: state.QuotaNormal, Availability: state.Available}}, nil)
		spy := &reloadSpy{}
		coord := f.reloadCoordinator(spy)
		coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
			"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		}}
		out := coord.QuotaCheck(context.Background(), "", true, true)
		if !out.Accepted {
			t.Fatalf("out=%+v", out)
		}
		if spy.calls != 0 {
			t.Fatalf("reload calls = %d without a proven enabled change, want 0", spy.calls)
		}
	})

	t.Run("reload runs after the mutation lock is released", func(t *testing.T) {
		f := newGateFixture(t, []string{"gp"}, nil)
		f.desired.Providers[policy.MappingID("gp")] = policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "codex", FreshnessTTL: 30 * time.Minute, BalanceGroup: "default", Weight: 1}}
		f.seedState(2, map[string]state.ProviderState{"gp": {Quota: state.QuotaLow, Availability: state.Available}}, nil)
		probe := &lockProbe{inner: publish.NewFileLock(f.lockPath)}
		var lockHeldAtReload atomic.Int32
		spy := &reloadSpy{onCall: func() { lockHeldAtReload.Store(probe.held.Load()) }}
		coord := f.reloadCoordinator(spy)
		coord.Lock = probe
		coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
			"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		}}
		out := coord.QuotaCheck(context.Background(), "", true, true)
		if !out.Accepted || spy.calls != 1 {
			t.Fatalf("out=%+v calls=%d", out, spy.calls)
		}
		if lockHeldAtReload.Load() != 0 {
			t.Fatal("reload ran while the mutation lock was held")
		}
	})
}

func TestManualToggleReloadEndToEnd(t *testing.T) {
	f := newGateFixture(t, []string{"gp"}, nil)
	spy := &reloadSpy{}
	coord := f.reloadCoordinator(spy)

	dis := coord.Disable(context.Background(), "gp")
	if !dis.Accepted {
		t.Fatalf("disable out=%+v err=%v", dis, dis.Error)
	}
	if spy.calls != 1 {
		t.Fatalf("reload calls after disable = %d, want 1", spy.calls)
	}
	if dis.Reload == nil || !reflect.DeepEqual(*dis.Reload, spy.summary) {
		t.Fatal("disable reload summary not folded")
	}

	ena := coord.Enable(context.Background(), "gp")
	if !ena.Accepted {
		t.Fatalf("enable out=%+v err=%v", ena, ena.Error)
	}
	if spy.calls != 2 {
		t.Fatalf("reload calls after enable = %d, want 2", spy.calls)
	}
}

func TestManualToggleNoOpDoesNotReload(t *testing.T) {
	f := newGateFixture(t, []string{"gp"}, nil)
	spy := &reloadSpy{}
	coord := f.reloadCoordinator(spy)
	// Disable then re-disable: the repeat is a durable no-op with no edit.
	if out := coord.Disable(context.Background(), "gp"); !out.Accepted {
		t.Fatalf("first disable out=%+v", out)
	}
	if spy.calls != 1 {
		t.Fatalf("first disable reload calls = %d, want 1", spy.calls)
	}
	out := coord.Disable(context.Background(), "gp")
	if !out.Accepted || !out.HandledWithoutRevision {
		t.Fatalf("repeat disable out=%+v", out)
	}
	if spy.calls != 1 {
		t.Fatalf("repeat disable reload calls = %d, want 1 (no second trigger)", spy.calls)
	}
}

func TestLegacyChainEditsNeverReload(t *testing.T) {
	// The legacy spy path commits model-shaped edits at best; the predicate
	// discrimination is pinned by TestHasProvenEnabledChange and the kind
	// gate here: a legacy check --reconcile --reload-sessions never triggers.
	spy := newQuotaCheckSpy()
	spy.Coordinator.Policy = quotaCheckPolicyLoader{}
	spy.Coordinator.Reloader = &reloadSpy{}
	p := pollerOf(spy)
	p.results["codex"] = freshSnap("codex", 20)
	out := spy.Coordinator.QuotaCheck(context.Background(), "", true, true)
	if !out.Accepted {
		t.Fatalf("out=%+v", out)
	}
	if rs := spy.Coordinator.Reloader.(*reloadSpy); rs.calls != 0 {
		t.Fatalf("legacy reload calls = %d, want 0", rs.calls)
	}
	if out.Reload != nil {
		t.Fatal("legacy reload summary folded")
	}
}

func TestSaveFailureWithTargetsDoesNotReload(t *testing.T) {
	// A save failure returns Accepted=false with Targets; the trigger must
	// not fire even though the outcomes carry proven enabled edits.
	spy := &reloadSpy{}
	c := &Coordinator{Reloader: spy}
	out := c.maybeReloadSessions(context.Background(), txQuotaCheck,
		transactionInput{Reconcile: true, ReloadSessions: true},
		Outcome{Accepted: false, DurabilityFailure: true, Targets: outcomesWithEdits(enabledEdit("gp"))})
	if spy.calls != 0 || out.Reload != nil {
		t.Fatalf("calls=%d reload=%+v, want no trigger on save failure", spy.calls, out.Reload)
	}
}
