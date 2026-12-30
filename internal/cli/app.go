// Package cli implements the polytoken-quota diagnostic command tree, the typed
// adapters between CLI flags and the Mutator/Diagnoser/SnapshotBuilder
// interfaces, and the exit-code mapping. It holds no business logic and performs
// no daemon or process control: every command parses its arguments, calls a
// single injected method with typed values, and returns a process exit code.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/geofffranks/polytoken-quota/internal/notice"
	"github.com/geofffranks/polytoken-quota/internal/selection"
	"github.com/geofffranks/polytoken-quota/internal/service"
	"github.com/geofffranks/polytoken-quota/internal/validate"
)

// Process exit codes.
const (
	ExitOK       = 0
	ExitRejected = 1
	ExitPending  = 2
)

// Mutator performs the state-changing operations surfaced by the CLI. The
// production implementation is service.Coordinator.
type Mutator interface {
	InitWithOptions(context.Context, service.InitOptions) service.Outcome
	Reconcile(context.Context, bool, bool, bool) service.Outcome
	Disable(context.Context, string) service.Outcome
	Enable(context.Context, string) service.Outcome
	Reset(context.Context) service.Outcome
	QuotaCheck(context.Context, string, bool, bool) service.Outcome
}

// SelectRunner runs one model-selection invocation. The production
// implementation is selection.SelectRunner.
type SelectRunner interface {
	Run(ctx context.Context, req selection.SelectRequest) (selection.SelectOutcome, error)
}

// SelectEvalRunner runs one select-eval invocation. The production
// implementation is selection.EvaluationRunner.
type SelectEvalRunner interface {
	RunEval(ctx context.Context, req selection.EvalInvocation) (*selection.Report, error)
}

// DiagnosticCommand selects a read-only diagnostic command.
type DiagnosticCommand uint8

// Diagnostic commands.
const (
	StatusCommand DiagnosticCommand = iota
	DoctorCommand
)

// MigrationPreviewer produces the read-only provider-only migration preview.
// The production implementation is *service.Coordinator. Optional dependency:
// init --preview reports its absence instead of failing.
type MigrationPreviewer interface {
	PreviewProviderOnlyMigration(context.Context) (service.MigrationPreview, error)
}

// Dependencies are the injected collaborators Run dispatches to.
type Dependencies struct {
	Mutator         Mutator
	Diagnoser       service.Diagnoser
	SnapshotBuilder service.SnapshotBuilder
	HistoryQuerier  service.HistoryQuerier
	// Policy resolves the desired policy for install-hook's notice-path
	// default. Nil-safe: install-hook falls back to the default location.
	Policy service.PolicyLoader
	// Previewer produces the provider-only migration preview for
	// `init --preview`. Nil-safe: the preview reports its absence.
	Previewer MigrationPreviewer
	// Select runs model-selection invocations (the select command).
	Select SelectRunner
	// SelectEval runs operator evaluation invocations (select-eval).
	SelectEval  SelectEvalRunner
	Environment func() map[string]string
}

// removedCommands are the former top-level commands that are now strictly
// rejected (exit 1, no mutation). They are checked before any dispatch.
var removedCommands = map[string]bool{
	"hook":  true,
	"sync":  true,
	"quota": true,
	"state": true,
}

// removedTopLevelToggles are the former top-level enable/disable/reset commands.
var removedTopLevelToggles = map[string]bool{
	"enable":  true,
	"disable": true,
	"reset":   true,
}

// MutationExitCode maps a mutation Outcome to a process exit code: rejected
// mutations exit 1, accepted mutations with pending targets or a provider
// problem exit 2, fully applied mutations exit 0.
func MutationExitCode(o service.Outcome) int {
	if !o.Accepted {
		return ExitRejected
	}
	if o.PendingCount() > 0 || o.Problem {
		return ExitPending
	}
	return ExitOK
}

// DiagnosticExitCode maps a diagnostic command and its actionable flag to a
// process exit code after a complete report. Only doctor findings affect it.
func DiagnosticExitCode(command DiagnosticCommand, actionable bool) int {
	if command == StatusCommand {
		return ExitOK
	}
	if actionable {
		return ExitRejected
	}
	return ExitOK
}

// Run parses args, dispatches to the injected collaborators, and returns the
// process exit code. Unknown or removed commands exit 1 and never invoke the
// mutator: all parsing and validation completes before any mutating call.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) == 0 {
		usage(stderr)
		return ExitRejected
	}
	if removedCommands[args[0]] || removedTopLevelToggles[args[0]] {
		fmt.Fprintf(stderr, "unknown command: %s\n", args[0])
		usage(stderr)
		return ExitRejected
	}
	switch args[0] {
	case "help", "--help", "-h":
		return runHelp(stdout, stderr, args[1:])
	case "init":
		return runInit(ctx, args[1:], deps, stdout, stderr)
	case "status":
		return runStatus(ctx, args[1:], deps, stdout, stderr)
	case "check":
		return runCheck(ctx, args[1:], deps, stdout, stderr)
	case "reconcile":
		return runReconcile(ctx, args[1:], deps, stdout, stderr)
	case "routing":
		return runRouting(ctx, args[1:], deps, stdout, stderr)
	case "doctor":
		return runDoctor(ctx, args[1:], deps, stdout, stderr)
	case "history":
		return runHistory(args[1:], deps, stdout, stderr)
	case "notice-hook":
		return runNoticeHook(args[1:], stdout)
	case "install-hook":
		return runInstallHook(args[1:], deps, stdout, stderr)
	case "select":
		return runSelect(ctx, args[1:], deps, stdin, stdout, stderr)
	case "select-eval":
		return runSelectEval(ctx, args[1:], deps, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n", args[0])
		usage(stderr)
		return ExitRejected
	}
}

// --- notice-hook (in-session handler) ---

// runNoticeHook is the Polytoken hook handler entry: the operator installs it
// via `install-hook` and the daemon invokes it at session boundaries. It is
// deliberately dependency-free — no coordinator, no state store — and always
// exits 0: convergence misses and handler errors are silent no-ops and
// blocking events fail open (see AGENTS.md: Scoped daemon interaction).
func runNoticeHook(args []string, stdout io.Writer) int {
	var noticePath string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--notice" && i+1 < len(args):
			noticePath = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--notice="):
			noticePath = strings.TrimPrefix(args[i], "--notice=")
		case args[i] == "--help", args[i] == "-h":
			fmt.Fprintln(stdout, "usage: polytoken-quota notice-hook [--notice PATH]")
			fmt.Fprintln(stdout, "Invoked by Polytoken hooks (see polytoken-quota install-hook).")
			return ExitOK
		}
	}
	return notice.RunHook(notice.HookDeps{
		NoticePath: noticePath,
		Stdout:     stdout,
		Environ:    os.Getenv,
	})
}

// --- install-hook ---

// runInstallHook installs or removes the in-session hook entries from the
// Polytoken hooks.json. The notice path default honors a configured
// operational.notice_path when a policy loader is available.
func runInstallHook(args []string, deps Dependencies, stdout, stderr io.Writer) int {
	var opts notice.InstallOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		take := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case arg == "--config-dir":
			opts.ConfigDir = take()
		case strings.HasPrefix(arg, "--config-dir="):
			opts.ConfigDir = strings.TrimPrefix(arg, "--config-dir=")
		case arg == "--handler-path":
			opts.HandlerPath = take()
		case strings.HasPrefix(arg, "--handler-path="):
			opts.HandlerPath = strings.TrimPrefix(arg, "--handler-path=")
		case arg == "--notice":
			opts.NoticePath = take()
		case strings.HasPrefix(arg, "--notice="):
			opts.NoticePath = strings.TrimPrefix(arg, "--notice=")
		case arg == "--dry-run":
			opts.DryRun = true
		case arg == "--remove":
			opts.Remove = true
		case arg == "--help", arg == "-h":
			fmt.Fprintln(stdout, "usage: polytoken-quota install-hook [--config-dir DIR] [--handler-path PATH] [--notice PATH] [--dry-run] [--remove]")
			return ExitOK
		default:
			fmt.Fprintf(stderr, "unknown flag: %s\n", arg)
			return ExitRejected
		}
	}
	if opts.NoticePath == "" && deps.Policy != nil {
		if desired, err := deps.Policy.LoadPolicy(); err == nil {
			opts.NoticePath = desired.Operational.NoticePath
		}
	}
	return notice.Install(opts, stdout, stderr)
}

// --- init (AC.2) ---

// runInit handles init [--force] [--provider-only] [--preview]. The preview
// form is read-only: it renders the provider-only migration preview without
// writing anything.
func runInit(ctx context.Context, args []string, deps Dependencies, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		writeCommandHelp(stdout, "init")
		return ExitOK
	}
	force, providerOnly, preview, ok := parseInitFlags(args)
	if !ok {
		fmt.Fprintln(stderr, "init: invalid arguments")
		return ExitRejected
	}
	if preview {
		return runInitPreview(ctx, deps, stdout, stderr)
	}
	if deps.Mutator == nil {
		fmt.Fprintln(stderr, "init: mutator unavailable")
		return ExitRejected
	}
	out := deps.Mutator.InitWithOptions(ctx, service.InitOptions{Force: force, ProviderOnly: providerOnly})
	if out.Error != nil {
		fmt.Fprintln(stderr, validate.DefaultSanitize([]byte(out.Error.Error())))
	}
	code := MutationExitCode(out)
	if code == ExitOK {
		writeMigrationPreviewText(stdout, out.Migration)
		writeInitText(stdout, force, providerOnly)
	}
	return code
}

// runInitPreview renders the read-only provider-only migration preview.
func runInitPreview(ctx context.Context, deps Dependencies, stdout, stderr io.Writer) int {
	if deps.Previewer == nil {
		fmt.Fprintln(stderr, "init: migration preview unavailable")
		return ExitRejected
	}
	p, err := deps.Previewer.PreviewProviderOnlyMigration(ctx)
	if err != nil {
		fmt.Fprintln(stderr, validate.DefaultSanitize([]byte(err.Error())))
		return ExitRejected
	}
	writeMigrationPreviewText(stdout, &p)
	return ExitOK
}

// writeMigrationPreviewText renders the provider-only migration preview when
// one is attached to the outcome; a nil preview prints nothing.
func writeMigrationPreviewText(w io.Writer, m *service.MigrationPreview) {
	if m == nil {
		return
	}
	fmt.Fprintln(w, "provider-only migration preview:")
	fmt.Fprintf(w, "  enrolled providers: %s\n", strings.Join(m.EnrolledProviders, ", "))
	fmt.Fprintf(w, "  global root: %s\n", m.GlobalRoot)
	if len(m.LegacyOwnedEdits) > 0 {
		fmt.Fprintln(w, "  legacy quota-authored edits that persist as operator-owned:")
		for _, e := range m.LegacyOwnedEdits {
			fmt.Fprintf(w, "    - %s %s: %s (%s)\n", e.TargetID, e.File, e.Field, e.Detail)
		}
	} else {
		fmt.Fprintln(w, "  legacy quota-authored edits: none recorded (first init)")
	}
	if m.PolicyBackupPath != "" {
		fmt.Fprintf(w, "  replaced policy preserved at: %s (%s)\n", m.PolicyBackupPath, presenceText(m.PolicyBackupPresent))
	}
	fmt.Fprintln(w, "  rollback guidance:")
	for _, line := range m.Rollback {
		fmt.Fprintf(w, "    - %s\n", line)
	}
	fmt.Fprintln(w)
}

func presenceText(present bool) string {
	if present {
		return "present"
	}
	return "none yet"
}

func parseInitFlags(args []string) (force, providerOnly, preview, ok bool) {
	for _, a := range args {
		switch a {
		case "--force":
			force = true
		case "--provider-only":
			providerOnly = true
		case "--preview":
			preview = true
		default:
			return false, false, false, false
		}
	}
	return force, providerOnly, preview, true
}

// --- status (AC.5) ---

// runStatus handles status [--json].
func runStatus(ctx context.Context, args []string, deps Dependencies, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		writeCommandHelp(stdout, "status")
		return ExitOK
	}
	jsonOut, ok := parseBoolFlags(args, "--json")
	if !ok {
		fmt.Fprintln(stderr, "status: invalid arguments")
		return ExitRejected
	}
	if deps.Diagnoser == nil {
		fmt.Fprintln(stderr, "status: diagnoser unavailable")
		return ExitRejected
	}
	report := deps.Diagnoser.Status(ctx, jsonOut)
	if report.Error != "" {
		if jsonOut {
			encodeJSON(stdout, statusEnvelope(report))
		} else {
			fmt.Fprintln(stderr, validate.DefaultSanitize([]byte(report.Error)))
		}
		return ExitRejected
	}
	var writeErr error
	if jsonOut {
		writeErr = encodeJSON(stdout, statusEnvelope(report))
	} else {
		out := bufio.NewWriter(stdout)
		writeMergedStatusText(out, report, newStyler(stdout, false))
		writeErr = out.Flush()
	}
	if writeErr != nil {
		fmt.Fprintln(stderr, "status: could not write report")
		return ExitRejected
	}
	// A failed route projection leaves the report incomplete even when the
	// remaining tables render.
	for _, route := range report.Routes {
		if route.ProjectionError {
			return ExitRejected
		}
	}
	return DiagnosticExitCode(StatusCommand, report.Problem)
}

// --- check (promoted from quota check) ---

// runCheck handles check [--provider <id>] [--reconcile] [--reload-sessions]
// [--json] [--quiet].
func runCheck(ctx context.Context, args []string, deps Dependencies, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		writeCommandHelp(stdout, "check")
		return ExitOK
	}
	provider, jsonOut, reconcile, reloadSessions, quiet, ok := parseCheckFlags(args)
	if !ok {
		if quiet {
			return ExitRejected
		}
		emitMutationError(stdout, stderr, "check: invalid arguments", jsonOut)
		return ExitRejected
	}
	if reloadSessions && !reconcile {
		if quiet {
			return ExitRejected
		}
		emitMutationError(stdout, stderr, "check: --reload-sessions requires --reconcile", jsonOut)
		return ExitRejected
	}
	if deps.Mutator == nil {
		if quiet {
			return ExitRejected
		}
		emitMutationError(stdout, stderr, "check: mutator unavailable", jsonOut)
		return ExitRejected
	}
	out := deps.Mutator.QuotaCheck(ctx, provider, reconcile, reloadSessions)
	code := MutationExitCode(out)
	if quiet {
		return code
	}
	if out.Error != nil && !jsonOut {
		fmt.Fprintln(stderr, validate.DefaultSanitize([]byte(out.Error.Error())))
	}
	s := newStyler(stdout, jsonOut)
	if jsonOut {
		encodeJSON(stdout, mutationEnvelope(out))
	} else if out.Error == nil {
		writePendingTargets(out, stderr)
		writeMutationText(stdout, out, "check", s)
	}
	return code
}

// parseCheckFlags parses check arguments. On a parse error ok is false, but the
// jsonOut/reconcile/reloadSessions/quiet flags seen so far are preserved so the caller can still
// decide whether to emit a JSON error envelope (AC.9: every --json invocation
// writes exactly one JSON object, including rejected outcomes).
func parseCheckFlags(args []string) (provider string, jsonOut, reconcile, reloadSessions, quiet, ok bool) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--provider":
			if i+1 >= len(args) {
				return provider, jsonOut, reconcile, reloadSessions, quiet, false
			}
			if strings.HasPrefix(args[i+1], "--") {
				return provider, jsonOut, reconcile, reloadSessions, quiet, false
			}
			if strings.TrimSpace(args[i+1]) == "" {
				return provider, jsonOut, reconcile, reloadSessions, quiet, false
			}
			provider = args[i+1]
			i++
		case "--json":
			jsonOut = true
		case "--reconcile":
			reconcile = true
		case "--reload-sessions":
			reloadSessions = true
		case "--quiet":
			quiet = true
		default:
			return provider, jsonOut, reconcile, reloadSessions, quiet, false
		}
	}
	return provider, jsonOut, reconcile, reloadSessions, quiet, true
}

func emitMutationError(stdout, stderr io.Writer, msg string, jsonOut bool) {
	if jsonOut {
		encodeJSON(stdout, mutationEnvelope(service.Outcome{Accepted: false, Error: errors.New(msg)}))
		return
	}
	fmt.Fprintln(stderr, msg)
}

// --- reconcile ---

// runReconcile handles reconcile [--dry-run] [--keep-staging] [--verbose].
func runReconcile(ctx context.Context, args []string, deps Dependencies, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		writeCommandHelp(stdout, "reconcile")
		return ExitOK
	}
	dryRun, keepStaging, verbose, ok := parseReconcileFlags(args)
	if !ok {
		fmt.Fprintln(stderr, "reconcile: invalid arguments")
		return ExitRejected
	}
	if keepStaging && !dryRun {
		fmt.Fprintln(stderr, "reconcile: --keep-staging requires --dry-run")
		return ExitRejected
	}
	if deps.Mutator == nil {
		fmt.Fprintln(stderr, "reconcile: mutator unavailable")
		return ExitRejected
	}
	out := deps.Mutator.Reconcile(ctx, dryRun, keepStaging, verbose)
	if verbose {
		writeVerboseTrace(stdout, out)
	}
	if !out.Accepted && errors.Is(out.Error, service.ErrProviderOnlyUnsupported) {
		// A quiet reconcile prints nothing by contract (exit code only), but an
		// unsupported result must be clear, not a silent failure: surface the
		// provider-only rejection without changing legacy error rendering.
		fmt.Fprintln(stderr, validate.DefaultSanitize([]byte(out.Error.Error())))
	}
	if dryRun {
		return dryRunExitCode(out)
	}
	// Without --verbose a quiet reconcile prints nothing: exit code only.
	return MutationExitCode(out)
}

func parseReconcileFlags(args []string) (dryRun, keepStaging, verbose, ok bool) {
	for _, a := range args {
		switch a {
		case "--dry-run":
			dryRun = true
		case "--keep-staging":
			keepStaging = true
		case "--verbose":
			verbose = true
		default:
			return false, false, false, false
		}
	}
	return dryRun, keepStaging, verbose, true
}

// dryRunExitCode maps a dry-run outcome to its exit code: 0 when accepted,
// 1 when rejected. A quiet dry-run prints nothing on either stream — pending
// detail and retained staging roots are reported only under --verbose.
func dryRunExitCode(o service.Outcome) int {
	if !o.Accepted {
		return ExitRejected
	}
	return ExitOK
}

// writePendingTargets prints each pending target's stage/summary/remediation to
// stderr, sanitized via validate.DefaultSanitize. Used by runCheck; reconcile's
// dry-run path no longer calls it (a quiet reconcile prints nothing — pending
// detail renders only inside the --verbose document).
func writePendingTargets(o service.Outcome, stderr io.Writer) {
	for _, target := range o.Targets {
		if target.Pending != nil {
			fmt.Fprintf(stderr, "target %s pending: stage=%s summary=%q remediation=%s\n",
				validate.DefaultSanitize([]byte(target.TargetID)),
				validate.DefaultSanitize([]byte(target.Pending.Stage)),
				validate.DefaultSanitize([]byte(target.Pending.Summary)),
				validate.DefaultSanitize([]byte(target.Pending.Remediation)))
		}
	}
}

// --- doctor (AC.8) ---

// runDoctor handles doctor [--json].
func runDoctor(ctx context.Context, args []string, deps Dependencies, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		writeCommandHelp(stdout, "doctor")
		return ExitOK
	}
	jsonOut, ok := parseBoolFlags(args, "--json")
	if !ok {
		fmt.Fprintln(stderr, "doctor: invalid arguments")
		return ExitRejected
	}
	if deps.Diagnoser == nil {
		fmt.Fprintln(stderr, "doctor: diagnoser unavailable")
		return ExitRejected
	}
	report := deps.Diagnoser.Doctor(ctx, jsonOut)
	s := newStyler(stdout, jsonOut)
	if jsonOut {
		encodeJSON(stdout, doctorEnvelope(report))
	} else {
		writeDoctorText(stdout, report, s)
	}
	return DiagnosticExitCode(DoctorCommand, report.Actionable())
}

// parseBoolFlags reports whether every token in args is one of the allowed
// boolean flags, and whether at least one was present.
func parseBoolFlags(args []string, allowed ...string) (present, ok bool) {
	valid := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		valid[a] = true
	}
	for _, a := range args {
		if !valid[a] {
			return false, false
		}
		present = true
	}
	return present, true
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: polytoken-quota <command> [options]")
	fmt.Fprintln(w, "commands: init, status, check, reconcile, routing, doctor, history, select, select-eval, notice-hook, install-hook")
	fmt.Fprintln(w, "run 'polytoken-quota help' or 'polytoken-quota <command> --help' for details")
}
