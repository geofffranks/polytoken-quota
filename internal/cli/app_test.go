package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/doctor"
	"github.com/geofffranks/polytoken-quota/internal/reload"
	"github.com/geofffranks/polytoken-quota/internal/service"
	"github.com/geofffranks/polytoken-quota/internal/state"
	"github.com/geofffranks/polytoken-quota/internal/validate"
)

// Compile-time proof that the production Coordinator implements Mutator.
var _ Mutator = (*service.Coordinator)(nil)

// depsSpy is a test double that records Mutator/Diagnoser/SnapshotBuilder
// invocations. It satisfies all three interfaces.
type depsSpy struct {
	Mutations                int
	InitForce                bool
	InitCalled               bool
	ReconcileDryRun          bool
	ReconcileKeepStag        bool
	ReconcileCalled          bool
	DisableProvider          string
	EnableProvider           string
	ResetCalled              bool
	QuotaCheckProvider       string
	QuotaCheckReconcile      bool
	QuotaCheckReloadSessions bool
	QuotaCheckOutcome        service.Outcome
	QuotaCheckSet            bool
	StatusReportValue        service.MergedStatusReport
	DoctorReportValue        doctor.Report
	SnapshotValue            service.DiagnosticSnapshot
}

func newDepsSpy() *depsSpy { return &depsSpy{} }

func (s *depsSpy) Dependencies() Dependencies {
	return Dependencies{
		Mutator:         s,
		Diagnoser:       s,
		SnapshotBuilder: s,
	}
}

func (s *depsSpy) InitWithOptions(_ context.Context, opts service.InitOptions) service.Outcome {
	s.Mutations++
	s.InitCalled = true
	s.InitForce = opts.Force
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) Reconcile(_ context.Context, dryRun, keepStaging, _ bool) service.Outcome {

	s.Mutations++
	s.ReconcileCalled = true
	s.ReconcileDryRun = dryRun
	s.ReconcileKeepStag = keepStaging
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) Disable(_ context.Context, provider string) service.Outcome {
	s.Mutations++
	s.DisableProvider = provider
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) Enable(_ context.Context, provider string) service.Outcome {
	s.Mutations++
	s.EnableProvider = provider
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) Reset(context.Context) service.Outcome {
	s.Mutations++
	s.ResetCalled = true
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) QuotaCheck(_ context.Context, provider string, reconcile, reloadSessions bool) service.Outcome {
	s.Mutations++
	s.QuotaCheckProvider = provider
	s.QuotaCheckReconcile = reconcile
	s.QuotaCheckReloadSessions = reloadSessions
	if s.QuotaCheckSet {
		return s.QuotaCheckOutcome
	}
	return service.Outcome{Accepted: true}
}

func (s *depsSpy) Status(context.Context, bool) service.MergedStatusReport {
	return s.StatusReportValue
}

func (s *depsSpy) Doctor(context.Context, bool) doctor.Report { return s.DoctorReportValue }

func (s *depsSpy) BuildDiagnosticSnapshot(context.Context) service.DiagnosticSnapshot {
	s.Mutations++
	return s.SnapshotValue
}

// Compile-time proof that the spy satisfies all injected surfaces.
var (
	_ service.Diagnoser       = (*depsSpy)(nil)
	_ service.SnapshotBuilder = (*depsSpy)(nil)
)

func floatPtr(v float64) *float64 { return &v }

// --- outcomeSpy: returns a preset Outcome for mutator calls ---

type outcomeSpy struct {
	outcome       service.Outcome
	statusReport  service.MergedStatusReport
	doctorReport  doctor.Report
	snapshotValue service.DiagnosticSnapshot
}

func (s *outcomeSpy) InitWithOptions(_ context.Context, _ service.InitOptions) service.Outcome {
	return s.outcome
}
func (s *outcomeSpy) Reconcile(context.Context, bool, bool, bool) service.Outcome {
	return s.outcome
}
func (s *outcomeSpy) Disable(context.Context, string) service.Outcome { return s.outcome }
func (s *outcomeSpy) Enable(context.Context, string) service.Outcome  { return s.outcome }
func (s *outcomeSpy) Reset(context.Context) service.Outcome           { return s.outcome }
func (s *outcomeSpy) QuotaCheck(context.Context, string, bool, bool) service.Outcome {
	return s.outcome
}
func (s *outcomeSpy) Status(context.Context, bool) service.MergedStatusReport { return s.statusReport }
func (s *outcomeSpy) Doctor(context.Context, bool) doctor.Report              { return s.doctorReport }
func (s *outcomeSpy) BuildDiagnosticSnapshot(context.Context) service.DiagnosticSnapshot {
	return s.snapshotValue
}

func (s *outcomeSpy) Dependencies() Dependencies {
	return Dependencies{
		Mutator:         s,
		Diagnoser:       s,
		SnapshotBuilder: s,
	}
}

// =====================================================================
// TDD RED tests for Task 8 — these capture the new command tree and
// contracts. They were written first (RED), then the implementation was
// written to make them pass (GREEN).
// =====================================================================

// TestCommandTreeDiagnosticsRedesign verifies the final public command tree:
// init, status, check, reconcile, routing (bare/explain/enable/disable/reset),
// doctor all dispatch correctly. Removed commands are rejected.
func TestCommandTreeDiagnosticsRedesign(t *testing.T) {
	t.Run("init dispatches and exits 0", func(t *testing.T) {
		spy := newDepsSpy()
		var out bytes.Buffer
		code := Run(context.Background(), []string{"init"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want=%d", code, ExitOK)
		}
		if !spy.InitCalled {
			t.Fatal("init not called")
		}
		if spy.InitForce {
			t.Fatal("plain init should not set force")
		}
	})

	t.Run("init --force sets force", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"init", "--force"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if !spy.InitForce {
			t.Fatal("force not set")
		}
	})

	t.Run("status dispatches and exits 0", func(t *testing.T) {
		spy := newDepsSpy()
		var out bytes.Buffer
		code := Run(context.Background(), []string{"status"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
	})

	t.Run("quota problems do not fail status but write errors do", func(t *testing.T) {
		spy := newDepsSpy()
		spy.StatusReportValue.Problem = true
		for _, args := range [][]string{{"status"}, {"status", "--json"}} {
			if code := Run(context.Background(), args, nil, io.Discard, io.Discard, spy.Dependencies()); code != ExitOK {
				t.Fatalf("%v: exit=%d", args, code)
			}
			r, w := io.Pipe()
			r.Close()
			code := Run(context.Background(), args, nil, w, io.Discard, spy.Dependencies())
			w.Close()
			if code != ExitRejected {
				t.Fatalf("%v with closed output: exit=%d", args, code)
			}
		}
	})

	t.Run("check dispatches as top-level", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"check"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if spy.Mutations != 1 {
			t.Fatalf("mutations=%d want 1", spy.Mutations)
		}
	})

	t.Run("reconcile dispatches", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"reconcile", "--dry-run"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if !spy.ReconcileDryRun {
			t.Fatal("dry-run not set")
		}
	})

	t.Run("routing bare and explain are removed", func(t *testing.T) {
		for _, args := range [][]string{{"routing"}, {"routing", "explain"}} {
			spy := newDepsSpy()
			code := Run(context.Background(), args, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
			if code != ExitRejected {
				t.Fatalf("args=%v exit=%d want 1", args, code)
			}
			if spy.Mutations != 0 {
				t.Fatalf("args=%v invoked a dependency", args)
			}
		}
	})

	t.Run("routing enable dispatches with provider", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"routing", "enable", "codex"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if spy.EnableProvider != "codex" {
			t.Fatalf("enable provider=%q want codex", spy.EnableProvider)
		}
	})

	t.Run("routing disable dispatches with provider", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"routing", "disable", "zai"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if spy.DisableProvider != "zai" {
			t.Fatalf("disable provider=%q want zai", spy.DisableProvider)
		}
	})

	t.Run("routing reset dispatches", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"routing", "reset"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if !spy.ResetCalled {
			t.Fatal("reset not called")
		}
	})

	t.Run("doctor dispatches", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"doctor"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
	})
}

// TestRemovedCommandsRejectWithoutMutation verifies all removed command forms
// exit 1 without any mutation.
func TestRemovedCommandsRejectWithoutMutation(t *testing.T) {
	removed := [][]string{
		{"hook"},
		{"hook", "anything"},
		{"sync"},
		{"sync", "--from-polytoken"},
		{"quota"},
		{"quota", "status"},
		{"quota", "check"},
		{"state"},
		{"state", "set"},
		{"state", "clear"},
		{"notice-hook"},
		{"notice-hook", "--notice", "/tmp/pq-notice.json"},
		{"install-hook"},
		{"install-hook", "--dry-run"},
		{"enable"},
		{"disable"},
		{"reset"},
		{"routing", "enable"},  // no-argument
		{"routing", "disable"}, // no-argument
		{"routing", "show"},    // does not exist
		{"routing"},            // display surface removed
		{"routing", "explain"}, // display surface removed
	}
	for _, args := range removed {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			spy := newDepsSpy()
			code := Run(context.Background(), args, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
			if code != ExitRejected {
				t.Fatalf("args=%v exit=%d want=%d", args, code, ExitRejected)
			}
			if spy.Mutations != 0 {
				t.Fatalf("args=%v mutated %d times", args, spy.Mutations)
			}
		})
	}
}

// TestColorPolicyPrecedence verifies the normative color precedence:
// --json disables ANSI, NO_COLOR disables ANSI, otherwise terminal-gated.
// CLICOLOR_FORCE must NOT be supported.
func TestColorPolicyPrecedence(t *testing.T) {
	// Save and restore the seams.
	origTerminal := isTerminal
	origNoColor := noColorEnv
	t.Cleanup(func() {
		isTerminal = origTerminal
		noColorEnv = origNoColor
	})

	t.Run("json disables ansi", func(t *testing.T) {
		isTerminal = func(io.Writer) bool { return true }
		noColorEnv = func() string { return "" }
		if colorEnabled(io.Discard, true) {
			t.Fatal("json should disable ansi")
		}
	})

	t.Run("no_color disables ansi even on terminal", func(t *testing.T) {
		isTerminal = func(io.Writer) bool { return true }
		noColorEnv = func() string { return "1" }
		if colorEnabled(io.Discard, false) {
			t.Fatal("NO_COLOR should disable ansi")
		}
	})

	t.Run("terminal enables ansi when no json and no NO_COLOR", func(t *testing.T) {
		isTerminal = func(io.Writer) bool { return true }
		noColorEnv = func() string { return "" }
		if !colorEnabled(io.Discard, false) {
			t.Fatal("terminal should enable ansi")
		}
	})

	t.Run("non-terminal disables ansi", func(t *testing.T) {
		isTerminal = func(io.Writer) bool { return false }
		noColorEnv = func() string { return "" }
		if colorEnabled(io.Discard, false) {
			t.Fatal("non-terminal should disable ansi")
		}
	})

	t.Run("empty NO_COLOR does not disable ansi", func(t *testing.T) {
		isTerminal = func(io.Writer) bool { return true }
		noColorEnv = func() string { return "" }
		if !colorEnabled(io.Discard, false) {
			t.Fatal("empty NO_COLOR should not disable ansi on terminal")
		}
	})

	t.Run("CLICOLOR_FORCE is not supported", func(t *testing.T) {
		t.Setenv("CLICOLOR_FORCE", "1")
		isTerminal = func(io.Writer) bool { return false }
		noColorEnv = func() string { return "" }
		if colorEnabled(io.Discard, false) {
			t.Fatal("CLICOLOR_FORCE must not override terminal check")
		}
	})
}

// TestJSONContractsNoANSI verifies every --json invocation produces valid JSON
// with no ANSI escapes and exactly one object on stdout.
func TestJSONContractsNoANSI(t *testing.T) {
	// Force terminal detection so ANSI *would* be emitted if the policy
	// were wrong — --json must still be ANSI-free.
	origTerminal := isTerminal
	isTerminal = func(io.Writer) bool { return true }
	t.Cleanup(func() { isTerminal = origTerminal })

	spy := newDepsSpy()
	now := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	spy.StatusReportValue = service.MergedStatusReport{
		RoutingEnabled: true, LastChecked: now,
		Providers: []service.MergedStatusProvider{{Provider: "codex", Status: "available"}},
	}
	spy.SnapshotValue = service.DiagnosticSnapshot{} // zero snapshot: clean empty views

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"status", []string{"status", "--json"}},
		{"doctor", []string{"doctor", "--json"}},
		{"check", []string{"check", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			code := Run(context.Background(), tc.args, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
			if code != ExitOK {
				t.Fatalf("exit=%d", code)
			}
			raw := strings.TrimSpace(out.String())
			if raw == "" {
				t.Fatal("empty output")
			}
			// Exactly one JSON object.
			lines := strings.Split(raw, "\n")
			if len(lines) != 1 {
				t.Fatalf("expected 1 line, got %d: %q", len(lines), raw)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, raw)
			}
			// No ANSI escape sequences.
			if strings.Contains(raw, "\x1b") {
				t.Fatalf("JSON contains ANSI escape: %q", raw)
			}
		})
	}
}

// TestJSONErrorAndPendingEnvelopes verifies exit 1 and exit 2 outcomes still
// emit exactly one JSON envelope on stdout (never empty stdout).
func TestJSONErrorAndPendingEnvelopes(t *testing.T) {
	t.Run("check rejected emits json envelope exit 1", func(t *testing.T) {
		var out bytes.Buffer
		// invalid args on a json command should emit an envelope and exit 1
		code := Run(context.Background(), []string{"check", "--json", "--bogus"}, strings.NewReader(""), &out, io.Discard, newDepsSpy().Dependencies())
		if code != ExitRejected {
			t.Fatalf("exit=%d want 1", code)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid JSON envelope: %v\n%s", err, out.String())
		}
		if parsed["accepted"] != false {
			t.Fatalf("expected accepted=false: %v", parsed["accepted"])
		}
		if parsed["error"] == nil || parsed["error"] == "" {
			t.Fatal("expected non-empty error")
		}
	})

	t.Run("check pending emits json envelope exit 2", func(t *testing.T) {
		spy := newDepsSpy()
		spy.QuotaCheckSet = true
		spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 3, Problem: true}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"check", "--json"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitPending {
			t.Fatalf("exit=%d want 2", code)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out.String())
		}
		if parsed["accepted"] != true || parsed["problem"] != true {
			t.Fatalf("unexpected envelope: %v", parsed)
		}
	})

	t.Run("status error emits json envelope exit 1", func(t *testing.T) {
		spy := newDepsSpy()
		spy.StatusReportValue = service.MergedStatusReport{Error: "state unreadable"}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"status", "--json"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitRejected {
			t.Fatalf("exit=%d want 1", code)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out.String())
		}
		if parsed["error"] == nil || parsed["error"] == "" {
			t.Fatal("expected error field")
		}
	})
}

// TestStatusJSONGatedAndConditionFields pins the extended status --json
// provider surface: the `gated` status value plus the condition, checked_at,
// and availability fields.
func TestStatusJSONGatedAndConditionFields(t *testing.T) {
	checked := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	spy := newDepsSpy()
	spy.StatusReportValue = service.MergedStatusReport{
		RoutingEnabled: true,
		LastChecked:    checked,
		Providers: []service.MergedStatusProvider{{
			Provider: "codex", Status: service.StatusGated,
			Reason:    "signal-gated (-0.90 <= +0.00); peak, signal -0.90",
			Condition: "key blocked", CheckedAt: checked, Availability: "unavailable",
		}},
	}
	var out bytes.Buffer
	code := Run(context.Background(), []string{"status", "--json"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var parsed struct {
		Providers []struct {
			Provider     string `json:"provider"`
			Status       string `json:"status"`
			Condition    string `json:"condition"`
			CheckedAt    string `json:"checked_at"`
			Availability string `json:"availability"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if len(parsed.Providers) != 1 {
		t.Fatalf("providers = %d, want 1", len(parsed.Providers))
	}
	p := parsed.Providers[0]
	if p.Status != "gated" || p.Condition != "key blocked" || p.Availability != "unavailable" || p.CheckedAt == "" {
		t.Fatalf("provider row = %+v", p)
	}
}

// TestCheckPendingDiagnosticsToStderr verifies check on an accepted-but-pending
// outcome (exit 2) prints each pending target's stage/summary/remediation to
// stderr, so the user knows why it is pending.
func TestCheckPendingDiagnosticsToStderr(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{
		Accepted: true,
		Revision: 7,
		Targets: []service.TargetOutcome{{TargetID: "global", Pending: &state.ApplyFailure{
			Stage: "config_validate", Summary: "config validate: invalid model", Remediation: "inspect staged config",
		}}},
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), []string{"check"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
	if code != ExitPending {
		t.Fatalf("exit=%d want %d", code, ExitPending)
	}
	if !strings.Contains(stderr.String(), "target global pending: stage=config_validate") {
		t.Fatalf("stderr missing pending diagnostic: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "config validate: invalid model") {
		t.Fatalf("stderr missing summary: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "inspect staged config") {
		t.Fatalf("stderr missing remediation: %q", stderr.String())
	}
}

// TestCheckRejectedNoErrorToStdout verifies that a rejected non-JSON check
// outcome with an error prints the error to stderr only and never to stdout.
func TestCheckRejectedNoErrorToStdout(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: false, Error: errors.New("quota check: provider codex unreachable")}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), []string{"check"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
	if code != ExitRejected {
		t.Fatalf("exit=%d want %d", code, ExitRejected)
	}
	if !strings.Contains(stderr.String(), "quota check: provider codex unreachable") {
		t.Fatalf("stderr missing error: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout should be empty on rejected check, got: %q", stdout.String())
	}
}

// TestRenderersDoNotMutateReports verifies text/JSON renderers never mutate
// their input reports.
func TestRenderersDoNotMutateReports(t *testing.T) {
	t.Run("status render does not mutate", func(t *testing.T) {
		r := service.MergedStatusReport{
			RoutingEnabled: true,
			Providers:      []service.MergedStatusProvider{{Provider: "codex", Status: "available"}},
			Routes:         []service.MergedStatusRoute{{Name: "full", Desired: []string{"codex/gpt"}, Effective: []string{"codex/gpt"}}},
		}
		before, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal report before rendering: %v", err)
		}
		s := styler{enabled: false}
		var buf bytes.Buffer
		writeMergedStatusText(&buf, r, s)
		_ = statusEnvelope(r)
		after, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal report after rendering: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("render mutated report:\nbefore=%s\nafter=%s", before, after)
		}
	})

}

func TestDoctorJSONUsesReportAsOf(t *testing.T) {
	asOf := time.Date(2026, 9, 4, 5, 6, 7, 890123000, time.UTC)
	spy := newDepsSpy()
	spy.DoctorReportValue = doctor.Report{AsOf: asOf}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
	if code != ExitOK {
		t.Fatalf("exit=%d want 0", code)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr=%q want empty", stderr.String())
	}
	var envelope struct {
		AsOf time.Time `json:"as_of"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout.String())
	}
	if !envelope.AsOf.Equal(asOf) {
		t.Fatalf("as_of=%v want report AsOf=%v", envelope.AsOf, asOf)
	}
}

// TestDoctorSeverityRenderingAndExit verifies doctor renders a healthy summary
// when clean, groups/sorts findings by severity, and exits correctly.
func TestDoctorSeverityRenderingAndExit(t *testing.T) {
	t.Run("healthy summary exit 0", func(t *testing.T) {
		spy := newDepsSpy()
		spy.DoctorReportValue = doctor.Report{}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"doctor"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want 0", code)
		}
		if !strings.Contains(out.String(), "healthy") {
			t.Fatalf("expected healthy summary: %q", out.String())
		}
	})

	t.Run("findings exit 1 and sorted by severity", func(t *testing.T) {
		spy := newDepsSpy()
		spy.DoctorReportValue = doctor.Report{
			Findings: []doctor.Finding{
				{Code: "warn-1", Message: "a warning", Severity: doctor.Warning},
				{Code: "err-1", Message: "an error", Severity: doctor.Error},
			},
		}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"doctor"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitRejected {
			t.Fatalf("exit=%d want 1", code)
		}
		text := out.String()
		// Error should appear before warning (sorted by severity rank).
		errIdx := strings.Index(text, "err-1")
		warnIdx := strings.Index(text, "warn-1")
		if errIdx < 0 || warnIdx < 0 {
			t.Fatalf("missing findings in output:\n%s", text)
		}
		if errIdx > warnIdx {
			t.Fatalf("error should sort before warning:\n%s", text)
		}
	})

	t.Run("severity markers rendered", func(t *testing.T) {
		spy := newDepsSpy()
		spy.DoctorReportValue = doctor.Report{
			Findings: []doctor.Finding{
				{Code: "err-1", Message: "error finding", Severity: doctor.Error},
			},
		}
		var out bytes.Buffer
		Run(context.Background(), []string{"doctor"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if !strings.Contains(out.String(), "[error]") {
			t.Fatalf("missing [error] severity marker:\n%s", out.String())
		}
	})
}

// =====================================================================
// Existing tests adapted for the new command tree
// =====================================================================

func TestExitCodeRouting(t *testing.T) {
	if got := MutationExitCode(service.Outcome{Accepted: true}); got != ExitOK {
		t.Fatalf("accepted mutation=%d want %d", got, ExitOK)
	}
	if got := MutationExitCode(service.Outcome{Accepted: true, HandledWithoutRevision: true}); got != ExitOK {
		t.Fatalf("handled no-revision=%d want %d", got, ExitOK)
	}
	if got := MutationExitCode(service.Outcome{Accepted: false, DurabilityFailure: true}); got != ExitRejected {
		t.Fatalf("durability failure=%d want %d", got, ExitRejected)
	}
	if got := MutationExitCode(service.Outcome{Accepted: false}); got != ExitRejected {
		t.Fatalf("rejected mutation=%d want %d", got, ExitRejected)
	}
	pending := service.Outcome{Accepted: true, Targets: []service.TargetOutcome{{Pending: &state.ApplyFailure{}}}}
	if got := MutationExitCode(pending); got != ExitPending {
		t.Fatalf("pending mutation=%d want %d", got, ExitPending)
	}
	if got := DiagnosticExitCode(StatusCommand, true); got != ExitOK {
		t.Fatalf("actionable status=%d want %d", got, ExitOK)
	}
	if got := DiagnosticExitCode(DoctorCommand, true); got != ExitRejected {
		t.Fatalf("doctor=%d", got)
	}
	if got := DiagnosticExitCode(DoctorCommand, false); got != ExitOK {
		t.Fatalf("healthy doctor=%d", got)
	}
}

// TestInitOutputContract proves successful init prints guidance with no
// sync/hook references.
func TestInitOutputContract(t *testing.T) {
	spy := newDepsSpy()
	var stdout bytes.Buffer
	code := Run(context.Background(), []string{"init"}, strings.NewReader(""), &stdout, io.Discard, spy.Dependencies())
	if code != ExitOK {
		t.Fatalf("exit=%d want %d", code, ExitOK)
	}
	if spy.Mutations != 1 {
		t.Fatalf("init invoked %d times, want 1", spy.Mutations)
	}
	out := stdout.String()
	for _, want := range []string{"desired.yaml created", "init --force"} {
		if !strings.Contains(out, want) {
			t.Errorf("init output missing %q\n--- output ---\n%s", want, out)
		}
	}
	// No sync or hook references.
	for _, banned := range []string{"sync", "hook"} {
		if strings.Contains(strings.ToLower(out), banned) {
			t.Errorf("init output should not reference %q: %s", banned, out)
		}
	}
}

func TestStatusJSONMergedEnvelope(t *testing.T) {
	used, limit := 41.0, 80.0
	reset := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)
	spy := newDepsSpy()
	spy.StatusReportValue = service.MergedStatusReport{
		RoutingEnabled: true,
		LastChecked:    time.Date(2026, 8, 14, 9, 12, 0, 0, time.UTC),
		Providers: []service.MergedStatusProvider{{
			Provider: "zai", Status: "available", Rank: 1, OffPeak: true, Eligible: true,
			Reason:      "off-peak, signal -0.19",
			Windows:     []service.QuotaWindowReport{{Name: "5h", Used: &used, Limit: &limit, ResetAt: &reset}},
			NextResetAt: &reset,
		}},
		Routes: []service.MergedStatusRoute{{
			Name: "global", TargetID: "global", SourcePath: "config.yaml",
			Desired:   []string{"glm-4.6", "gpt-5.2"},
			Effective: []string{"glm-4.6"},
			Skipped:   []service.SkippedModel{{Model: "gpt-5.2", Reason: "quota exhausted"}},
		}},
		PendingTargets: []string{"work"},
	}
	var out bytes.Buffer
	code := Run(context.Background(), []string{"status", "--json"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
	if code != ExitOK {
		t.Fatalf("exit=%d want 0", code)
	}
	var parsed struct {
		RoutingEnabled bool   `json:"routing_enabled"`
		LastChecked    string `json:"last_checked"`
		Providers      []struct {
			Provider string `json:"provider"`
			Status   string `json:"status"`
			Rank     int    `json:"rank"`
			OffPeak  bool   `json:"off_peak"`
			Eligible bool   `json:"eligible"`
			Reason   string `json:"reason"`
			Windows  []struct {
				Name  string   `json:"name"`
				Used  *float64 `json:"used"`
				Limit *float64 `json:"limit"`
			} `json:"windows"`
		} `json:"providers"`
		Routes []struct {
			Name       string   `json:"name"`
			TargetID   string   `json:"target_id"`
			SourcePath string   `json:"source_path"`
			Desired    []string `json:"desired"`
			Effective  []string `json:"effective"`
			Skipped    []struct {
				Model  string `json:"model"`
				Reason string `json:"reason"`
			} `json:"skipped"`
		} `json:"routes"`
		PendingTargets []string `json:"pending_targets"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if !parsed.RoutingEnabled || parsed.LastChecked != "2026-08-14T09:12:00Z" {
		t.Fatalf("header fields wrong: %+v", parsed)
	}
	if len(parsed.Providers) != 1 || parsed.Providers[0].Provider != "zai" || parsed.Providers[0].Status != "available" {
		t.Fatalf("providers wrong: %+v", parsed.Providers)
	}
	if parsed.Providers[0].Rank != 1 || !parsed.Providers[0].OffPeak || !parsed.Providers[0].Eligible || parsed.Providers[0].Reason != "off-peak, signal -0.19" {
		t.Fatalf("provider ranking fields missing: %+v", parsed.Providers[0])
	}
	win := parsed.Providers[0].Windows[0]
	if win.Name != "5h" || win.Used == nil || *win.Used != 41 || win.Limit == nil || *win.Limit != 80 {
		t.Fatalf("raw window numbers missing: %+v", win)
	}
	if len(parsed.Routes) != 1 || parsed.Routes[0].TargetID != "global" || parsed.Routes[0].SourcePath != "config.yaml" || len(parsed.Routes[0].Desired) != 2 || len(parsed.Routes[0].Effective) != 1 {
		t.Fatalf("complete route provenance/chains missing: %+v", parsed.Routes)
	}
	if len(parsed.Routes[0].Skipped) != 1 || parsed.Routes[0].Skipped[0].Reason != "quota exhausted" {
		t.Fatalf("routes/skipped wrong: %+v", parsed.Routes)
	}
	if len(parsed.PendingTargets) != 1 || parsed.PendingTargets[0] != "work" {
		t.Fatalf("pending targets wrong: %+v", parsed.PendingTargets)
	}
	// Legacy fields are gone.
	for _, banned := range []string{`"as_of"`, `"revision"`, `"mode"`, `"manual_disabled"`} {
		if strings.Contains(out.String(), banned) {
			t.Fatalf("merged status JSON contains legacy field %s: %s", banned, out.String())
		}
	}
}

func TestStatusMergedExitCodes(t *testing.T) {
	t.Run("route projection failure exits 1", func(t *testing.T) {
		spy := newDepsSpy()
		spy.StatusReportValue = service.MergedStatusReport{
			Routes: []service.MergedStatusRoute{{Name: "broken", Desired: []string{"a/full"}, ProjectionError: true}},
		}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"status"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
		if code != ExitRejected {
			t.Fatalf("exit=%d want 1", code)
		}
	})

	t.Run("quota problem is still reported in JSON", func(t *testing.T) {
		spy := newDepsSpy()
		spy.StatusReportValue = service.MergedStatusReport{Problem: true}
		var out bytes.Buffer
		code := Run(context.Background(), []string{"status", "--json"}, nil, &out, io.Discard, spy.Dependencies())
		if code != ExitOK || !strings.Contains(out.String(), `"problem":true`) {
			t.Fatalf("exit=%d output=%s", code, &out)
		}
	})
}

func TestStatusStateLoadFailureExitsRejected(t *testing.T) {
	spy := newDepsSpy()
	spy.StatusReportValue = service.MergedStatusReport{Error: "state: parse state.json: unexpected end of JSON input"}
	stderr := &strings.Builder{}
	got := Run(context.Background(), []string{"status"}, strings.NewReader(""), io.Discard, stderr, spy.Dependencies())
	if got != ExitRejected {
		t.Fatalf("exit=%d want=%d", got, ExitRejected)
	}
	if !strings.Contains(stderr.String(), "state.json") {
		t.Fatalf("stderr missing diagnostic: %q", stderr.String())
	}
}

// TestStatusNoRunningSessionAdvisory proves status output no longer includes
// the running-session advisory (AC.11).
func TestStatusNoRunningSessionAdvisory(t *testing.T) {
	spy := newDepsSpy()
	spy.StatusReportValue = service.MergedStatusReport{
		RoutingEnabled: true,
		Providers:      []service.MergedStatusProvider{{Provider: "codex", Status: "available"}},
	}
	var out bytes.Buffer
	Run(context.Background(), []string{"status"}, strings.NewReader(""), &out, io.Discard, spy.Dependencies())
	if strings.Contains(strings.ToLower(out.String()), "running session") || strings.Contains(out.String(), "restarted or reloaded") {
		t.Fatalf("status should not include running-session advisory: %q", out.String())
	}
}

// TestReconcileDryRunReportsPendingAndRetainedStaging covers the dry-run path.
// Under the quiet-silence contract a dry-run without --verbose prints nothing:
// pending detail and retained staging roots render only under --verbose, on
// stdout.
func TestReconcileDryRunReportsPendingAndRetainedStaging(t *testing.T) {
	pendingOutcome := service.Outcome{
		Accepted: true,
		Targets: []service.TargetOutcome{{
			TargetID: "global",
			Pending: &state.ApplyFailure{
				Stage: "config_validate", Summary: "config validate: invalid model", Remediation: "inspect staged config",
			},
		}},
	}

	t.Run("quiet pending dry-run is silent and exits 0", func(t *testing.T) {
		stdout := &strings.Builder{}
		stderr := &strings.Builder{}
		spy := &outcomeSpy{outcome: pendingOutcome}
		code := Run(context.Background(), []string{"reconcile", "--dry-run"}, strings.NewReader(""), stdout, stderr, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want %d", code, ExitOK)
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("quiet dry-run printed output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("verbose dry-run renders pending on stdout", func(t *testing.T) {
		stdout := &strings.Builder{}
		stderr := &strings.Builder{}
		doc := pendingOutcome
		doc.Targets[0].Diagnostic = &validate.CommandDiagnostic{
			Stage:      validate.ConfigValidate,
			FullOutput: "config validate: invalid model",
			ExitCode:   1,
		}
		spy := &outcomeSpy{outcome: doc}
		code := Run(context.Background(), []string{"reconcile", "--dry-run", "--verbose"}, strings.NewReader(""), stdout, stderr, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want %d", code, ExitOK)
		}
		if stderr.Len() != 0 {
			t.Fatalf("verbose dry-run wrote to stderr: %q", stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"=== target global ===",
			"outcome: pending (stage=config_validate)",
			"polytoken-quota validation failed:",
			"config validate: invalid model",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("verbose dry-run document missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "remediation:") || strings.Contains(out, "provider modes:") {
			t.Fatalf("verbose dry-run pending rendered remediation or detail:\n%s", out)
		}
	})

	t.Run("quiet keep-staging dry-run is silent", func(t *testing.T) {
		stdout := &strings.Builder{}
		stderr := &strings.Builder{}
		spy := &outcomeSpy{outcome: service.Outcome{Accepted: true, Targets: []service.TargetOutcome{{TargetID: "global", StagingRoot: "/tmp/staged"}}}}
		code := Run(context.Background(), []string{"reconcile", "--dry-run", "--keep-staging"}, strings.NewReader(""), stdout, stderr, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want %d", code, ExitOK)
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("quiet keep-staging dry-run printed output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("verbose keep-staging dry-run prints retained root on stdout", func(t *testing.T) {
		stdout := &strings.Builder{}
		spy := &outcomeSpy{outcome: service.Outcome{Accepted: true, Targets: []service.TargetOutcome{{TargetID: "global", StagingRoot: "/tmp/staged"}}}}
		code := Run(context.Background(), []string{"reconcile", "--dry-run", "--keep-staging", "--verbose"}, strings.NewReader(""), stdout, io.Discard, spy.Dependencies())
		if code != ExitOK || !strings.Contains(stdout.String(), "retained staging root: /tmp/staged") {
			t.Fatalf("exit=%d stdout=%q", code, stdout.String())
		}
	})

	t.Run("keep-staging without dry-run rejected", func(t *testing.T) {
		stderr := &strings.Builder{}
		code := Run(context.Background(), []string{"reconcile", "--keep-staging"}, strings.NewReader(""), io.Discard, stderr, newDepsSpy().Dependencies())
		if code != ExitRejected || !strings.Contains(stderr.String(), "requires --dry-run") {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
	})
}

func TestMutationErrorsArePrinted(t *testing.T) {
	t.Run("init", func(t *testing.T) {
		spy := &outcomeSpy{outcome: service.Outcome{Error: errors.New("source reader unavailable")}}
		var stderr bytes.Buffer
		if got := Run(context.Background(), []string{"init"}, strings.NewReader(""), io.Discard, &stderr, spy.Dependencies()); got != ExitRejected {
			t.Fatalf("exit=%d want=%d", got, ExitRejected)
		}
		if !strings.Contains(stderr.String(), "source reader unavailable") {
			t.Fatalf("stderr=%q does not contain mutation error", stderr.String())
		}
	})

	// Reconcile is quiet by default: a non-dry-run failure is exit-code only.
	// The sanitized error renders in the stdout document under --verbose.
	t.Run("reconcile quiet is silent with exit code", func(t *testing.T) {
		spy := &outcomeSpy{outcome: service.Outcome{Error: errors.New("source reader unavailable")}}
		stdout := &strings.Builder{}
		stderr := &strings.Builder{}
		if got := Run(context.Background(), []string{"reconcile"}, strings.NewReader(""), stdout, stderr, spy.Dependencies()); got != ExitRejected {
			t.Fatalf("exit=%d want=%d", got, ExitRejected)
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("quiet reconcile printed output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("reconcile verbose renders error on stdout", func(t *testing.T) {
		spy := &outcomeSpy{outcome: service.Outcome{Error: errors.New("source reader unavailable")}}
		stdout := &strings.Builder{}
		if got := Run(context.Background(), []string{"reconcile", "--verbose"}, strings.NewReader(""), stdout, io.Discard, spy.Dependencies()); got != ExitRejected {
			t.Fatalf("exit=%d want=%d", got, ExitRejected)
		}
		out := stdout.String()
		if !strings.Contains(out, "polytoken-quota validation failed:") || !strings.Contains(out, "source reader unavailable") {
			t.Fatalf("verbose reconcile missing error detail:\n%s", out)
		}
	})
}

// --- process-control source guard (retained) ---

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod found above %s", thisFile)
		}
		dir = parent
	}
}

func scanGoSources(t *testing.T, fn func(relPath string, b []byte)) {
	t.Helper()
	root := moduleRoot(t)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		fn(rel, b)
		return nil
	})
	if err != nil {
		t.Fatalf("scanGoSources: %v", err)
	}
}

func TestNoProcessControl(t *testing.T) {
	verbs := "(restart|signal|kill)"
	name := "polytoken"
	pat := "(?i)" + verbs + ".*" + name + "|" + name + ".*" + verbs
	forbidden := regexp.MustCompile(pat)
	scanGoSources(t, func(relPath string, b []byte) {
		if strings.HasPrefix(relPath, "internal/validate/") && !strings.HasSuffix(relPath, "_test.go") {
			return
		}
		if forbidden.Match(b) {
			t.Errorf("forbidden process control in %s", relPath)
		}
	})
}

// --- post-commit session reload surfacing (LAP-414) -------------------------

func reloadSummaryForTest(failing bool) *reload.ReloadSummary {
	summary := reload.ReloadSummary{
		FlexPrep:   reload.FlexRan,
		Discovery:  reload.DiscoveryOK,
		Discovered: 1,
		Sessions: []reload.SessionResult{{
			SessionID: "sess-1",
			Status:    reload.SessionAccepted,
		}},
	}
	if failing {
		summary.Sessions[0] = reload.SessionResult{
			SessionID: "sess-1",
			Status:    reload.SessionFailed,
			Reason:    reload.ReasonHTTP401,
		}
	}
	return &summary
}

func TestCheckReloadSessionsFlagRules(t *testing.T) {
	t.Run("without --reconcile is rejected", func(t *testing.T) {
		spy := newDepsSpy()
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		code := Run(context.Background(), []string{"check", "--reload-sessions"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
		if code != ExitRejected {
			t.Fatalf("exit=%d want %d", code, ExitRejected)
		}
		if spy.Mutations != 0 {
			t.Fatalf("mutator invoked for a rejected flag combination")
		}
		if !strings.Contains(stderr.String(), "--reload-sessions requires --reconcile") {
			t.Fatalf("stderr missing the rule message: %q", stderr.String())
		}
	})

	t.Run("with --reconcile is carried through", func(t *testing.T) {
		spy := newDepsSpy()
		code := Run(context.Background(), []string{"check", "--reconcile", "--reload-sessions"}, strings.NewReader(""), io.Discard, io.Discard, spy.Dependencies())
		if code != ExitOK {
			t.Fatalf("exit=%d want %d", code, ExitOK)
		}
		if !spy.QuotaCheckReconcile || !spy.QuotaCheckReloadSessions {
			t.Fatalf("QuotaCheck received reconcile=%v reloadSessions=%v", spy.QuotaCheckReconcile, spy.QuotaCheckReloadSessions)
		}
	})

	t.Run("quiet rejection prints nothing", func(t *testing.T) {
		spy := newDepsSpy()
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		code := Run(context.Background(), []string{"check", "--quiet", "--reload-sessions"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
		if code != ExitRejected || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})
}

func TestCheckReloadReportText(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 4, Reload: reloadSummaryForTest(false)}
	var stdout bytes.Buffer
	code := Run(context.Background(), []string{"check", "--reconcile", "--reload-sessions"}, strings.NewReader(""), &stdout, io.Discard, spy.Dependencies())
	if code != ExitOK {
		t.Fatalf("exit=%d want %d", code, ExitOK)
	}
	text := stdout.String()
	for _, want := range []string{"session reload: flex-prep=ran, discovery=ok", "session sess-1: accepted"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q: %q", want, text)
		}
	}
}

func TestCheckReloadFailureExitsPending(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 4, Problem: true, Reload: reloadSummaryForTest(true)}
	var stdout bytes.Buffer
	code := Run(context.Background(), []string{"check", "--reconcile", "--reload-sessions"}, strings.NewReader(""), &stdout, io.Discard, spy.Dependencies())
	if code != ExitPending {
		t.Fatalf("exit=%d want %d", code, ExitPending)
	}
	if !strings.Contains(stdout.String(), "session sess-1: failed: http_401") {
		t.Fatalf("output missing the fixed failure reason: %q", stdout.String())
	}
}

func TestCheckReloadQuietSuppressesReport(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 4, Problem: true, Reload: reloadSummaryForTest(true)}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), []string{"check", "--reconcile", "--reload-sessions", "--quiet"}, strings.NewReader(""), &stdout, &stderr, spy.Dependencies())
	if code != ExitPending {
		t.Fatalf("exit=%d want %d", code, ExitPending)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("quiet must suppress output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestCheckReloadJSONEnvelope(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 4, Reload: reloadSummaryForTest(false)}
	var stdout bytes.Buffer
	code := Run(context.Background(), []string{"check", "--reconcile", "--reload-sessions", "--json"}, strings.NewReader(""), &stdout, io.Discard, spy.Dependencies())
	if code != ExitOK {
		t.Fatalf("exit=%d want %d", code, ExitOK)
	}
	// Exactly one JSON object per invocation.
	var envelope map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("envelope is not a single JSON object: %v (%q)", err, stdout.String())
	}
	reloadSection, ok := envelope["reload"].(map[string]any)
	if !ok {
		t.Fatalf("envelope missing reload section: %q", stdout.String())
	}
	if reloadSection["flex_prep"] != "ran" || reloadSection["discovery"] != "ok" {
		t.Fatalf("reload section = %+v", reloadSection)
	}
	sessions, ok := reloadSection["sessions"].([]any)
	if !ok || len(sessions) != 1 {
		t.Fatalf("reload sessions = %+v", reloadSection["sessions"])
	}
}

func TestCheckReloadJSONOmitsAbsentSection(t *testing.T) {
	spy := newDepsSpy()
	spy.QuotaCheckSet = true
	spy.QuotaCheckOutcome = service.Outcome{Accepted: true, Revision: 4}
	var stdout bytes.Buffer
	Run(context.Background(), []string{"check", "--json"}, strings.NewReader(""), &stdout, io.Discard, spy.Dependencies())
	if strings.Contains(stdout.String(), `"reload"`) {
		t.Fatalf("envelope must omit the reload section when no reload ran: %q", stdout.String())
	}
}

func TestRoutingToggleSurfacesReloadReport(t *testing.T) {
	spy := &outcomeSpy{outcome: service.Outcome{
		Accepted: true,
		Revision: 4,
		Problem:  true,
		Reload:   reloadSummaryForTest(true),
	}}
	var stdout bytes.Buffer
	code := Run(context.Background(), []string{"routing", "disable", "gp"}, strings.NewReader(""), &stdout, io.Discard, Dependencies{Mutator: spy})
	if code != ExitPending {
		t.Fatalf("exit=%d want %d", code, ExitPending)
	}
	text := stdout.String()
	if !strings.Contains(text, "routing disabled") {
		t.Fatalf("committed edit must still be reported: %q", text)
	}
	if !strings.Contains(text, "session reload:") || !strings.Contains(text, "failed: http_401") {
		t.Fatalf("output missing the reload report: %q", text)
	}
}
