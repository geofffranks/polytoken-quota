package contract

// Real-daemon reload contract: spawn a throwaway Polytoken daemon via
// `polytoken new --no-attach` against the synthetic global fixture under an
// isolated HOME. The daemon never touches live configuration: the fixture
// root is the sole config source, and the daemon is terminated on every exit
// path. The post-commit session reload executor contract is proven against
// this harness (see the reload contract tests).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/reload"
)

// daemonSpawn is one throwaway daemon lifecycle.
type daemonSpawn struct {
	bin       string
	sessions  string
	sessionID string
	port      int
	pid       int
	token     string
	// credPath is the session's own credential file path as reported by the
	// fixture startup artifact; discovery validation compares against it.
	credPath string
}

// requireDaemonCapabilities fails fast when the pinned binary lacks the
// surfaces this contract depends on, so a version regression is reported as
// a capability error rather than a mysterious spawn failure.
func requireDaemonCapabilities(t *testing.T, bin string) {
	t.Helper()
	work := t.TempDir()
	cmd := exec.Command(bin, "new", "--help")
	cmd.Dir = work
	cmd.Env = isolateEnv(t, work)
	help, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("capability check: %s new --help: %v\n%s", bin, err, help)
	}
	if !strings.Contains(string(help), "--no-attach") {
		t.Fatalf("capability check: %s new lacks --no-attach; the supported Polytoken version must provide headless session spawn", bin)
	}
	cmd = exec.Command(bin, "openapi", "--format", "json")
	cmd.Dir = work
	cmd.Env = isolateEnv(t, work)
	openapi, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("capability check: %s openapi: %v\n%s", bin, err, openapi)
	}
	if !strings.Contains(string(openapi), `"/health"`) || !strings.Contains(string(openapi), `"/reload"`) {
		t.Fatalf("capability check: %s openapi lacks /health or /reload routes", bin)
	}
	// The reload executor discovers sessions through the same binary; the
	// fixture-registry isolation depends on the sessions surface.
	cmd = exec.Command(bin, "sessions", "--help")
	cmd.Dir = work
	cmd.Env = isolateEnv(t, work)
	sessionsHelp, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("capability check: %s sessions --help: %v\n%s", bin, err, sessionsHelp)
	}
	if !strings.Contains(string(sessionsHelp), "--sessions-dir") || !strings.Contains(string(sessionsHelp), "--format") {
		t.Fatalf("capability check: %s sessions lacks --sessions-dir or --format; the reload contract needs an isolated registry and JSON discovery", bin)
	}
}

// spawnDaemon boots one throwaway daemon against the synthetic fixture and
// registers guaranteed teardown (SIGTERM, then SIGKILL) via t.Cleanup.
func spawnDaemon(t *testing.T, work string) *daemonSpawn {
	t.Helper()
	bin := polytokenBin(t)

	home := filepath.Join(work, "isohome")
	sessions := filepath.Join(work, "sessions")
	fixture := filepath.Join("testdata", "polytoken", "global")
	cfg := filepath.Join(home, ".config", "polytoken")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(cfg, os.DirFS(fixture)); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	proj := filepath.Join(work, "proj")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "new", "--no-attach",
		"--sessions-dir", sessions,
		"--log-dir", filepath.Join(work, "logs"),
	)
	cmd.Dir = proj
	cmd.Env = isolateEnv(t, work)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("spawn daemon: %v\n%s", err, out)
	}
	re := regexp.MustCompile(`session_id=([A-Za-z0-9_-]+) port=(\d+)`)
	m := re.FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("spawn daemon: cannot parse session output:\n%s", out)
	}
	sp := &daemonSpawn{bin: bin, sessions: sessions, sessionID: m[1]}
	fmt.Sscanf(m[2], "%d", &sp.port)

	startupPath := filepath.Join(filepath.Dir(sessions), "sessions-v1", sp.sessionID, "startup.json")
	deadline := time.Now().Add(15 * time.Second)
	for {
		var startup struct {
			State         string `json:"state"`
			PID           int    `json:"pid"`
			Port          int    `json:"port"`
			CredentialURL string `json:"credential_file_path"`
		}
		if b, rerr := os.ReadFile(startupPath); rerr == nil && json.Unmarshal(b, &startup) == nil {
			if startup.State == "ready" && startup.PID > 0 && startup.Port > 0 && startup.CredentialURL != "" {
				sp.pid, sp.port = startup.PID, startup.Port
				sp.credPath = startup.CredentialURL
				var cred struct {
					Token string `json:"token"`
				}
				cb, crerr := os.ReadFile(startup.CredentialURL)
				if crerr != nil || json.Unmarshal(cb, &cred) != nil || cred.Token == "" {
					t.Fatalf("read private session credential: %v", crerr)
				}
				sp.token = cred.Token
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never reached ready state (startup file: %s)", startupPath)
		}
		time.Sleep(100 * time.Millisecond)
	}

	t.Cleanup(func() { sp.terminate(t) })
	return sp
}

// terminate stops the daemon on every exit path: SIGTERM first, bounded wait,
// then SIGKILL.
func (sp *daemonSpawn) terminate(t *testing.T) {
	t.Helper()
	if sp.pid <= 0 || sp.pid == os.Getpid() {
		return
	}
	_ = syscall.Kill(sp.pid, syscall.SIGTERM)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(sp.pid, 0) != nil {
			return // reaped
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(sp.pid, syscall.SIGKILL)
}

func (sp *daemonSpawn) health(t *testing.T) int {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", sp.port), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sp.token)
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// TestDaemonSpawnFailureFailsFast: a garbage config root produces a clear
// spawn error (never a hang), exercising the helper's failure path.
func TestDaemonSpawnFailureFailsFast(t *testing.T) {
	bin := polytokenBin(t)
	if bin == "" {
		t.Skip("POLYTOKEN_CONTRACT_BIN / POLYTOKEN_BIN not set; opt-in suite")
	}
	work := t.TempDir()
	home := filepath.Join(work, "isohome")
	badCfg := filepath.Join(home, ".config", "polytoken")
	if err := os.MkdirAll(filepath.Join(badCfg, "subagents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badCfg, "subagents", "broken.md"), []byte("---\ndescription: no name\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(work, "proj")
	_ = os.MkdirAll(proj, 0o700)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "new", "--no-attach",
		"--sessions-dir", filepath.Join(work, "sessions"),
		"--log-dir", filepath.Join(work, "logs"),
	)
	cmd.Dir = proj
	cmd.Env = isolateEnv(t, work)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("spawn against a broken config must fail, got success:\n%s", out)
	}
}

// contractRunner is the test-only CommandRunner for the real-daemon
// contract: every subprocess runs under the isolated environment and the
// fixture working directory, and the discovery document is validated against
// the sole fixture session BEFORE the executor can read credentials or send
// any request.
type contractRunner struct {
	t              *testing.T
	bin            string
	flexBin        string
	work           string
	sp             *daemonSpawn
	flexCalls      int
	discoveryCalls int
}

func (r *contractRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.t.Helper()
	switch name {
	case r.flexBin:
		r.flexCalls++
		return r.runIsolated(ctx, name, args...)
	case r.bin:
		r.discoveryCalls++
		// The discovery command must target the fixture registry.
		if !strings.Contains(strings.Join(args, " "), "--sessions-dir "+r.sp.sessions) {
			r.t.Fatalf("discovery args %v do not target the fixture registry %s", args, r.sp.sessions)
		}
		out, err := r.runIsolated(ctx, name, args...)
		if err != nil {
			return nil, err
		}
		r.validateDiscovery(out)
		return out, nil
	default:
		r.t.Fatalf("unexpected subprocess %q %v", name, args)
		return nil, fmt.Errorf("contract runner: unexpected command")
	}
}

// runIsolated runs one contract subprocess under the isolated environment and
// the fixture working directory, with a finite pipe-wait bound.
func (r *contractRunner) runIsolated(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = filepath.Join(r.work, "proj")
	cmd.Env = isolateEnv(r.t, r.work)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("contract runner: command failed")
	}
	return out, nil
}

// validateDiscovery enforces the fixture identity before any credential read
// or reload request: exactly one record, and it is the fixture session with
// the fixture port and the fixture credential path inside the session tree.
func (r *contractRunner) validateDiscovery(out []byte) {
	r.t.Helper()
	var records []struct {
		SessionID      string `json:"session_id"`
		Port           int    `json:"port"`
		CredentialFile string `json:"credential_file_path"`
	}
	if err := json.Unmarshal(out, &records); err != nil {
		r.t.Fatalf("discovery document is not a JSON array: %v", err)
	}
	if len(records) != 1 {
		r.t.Fatalf("discovery returned %d records, want exactly the fixture session", len(records))
	}
	rec := records[0]
	if rec.SessionID != r.sp.sessionID {
		r.t.Fatalf("discovery session_id = %q, want the fixture session %q", rec.SessionID, r.sp.sessionID)
	}
	if rec.Port != r.sp.port {
		r.t.Fatalf("discovery port = %d, want the fixture port %d", rec.Port, r.sp.port)
	}
	if rec.CredentialFile != r.sp.credPath {
		r.t.Fatalf("discovery credential_file_path = %q, want the fixture credential %q", rec.CredentialFile, r.sp.credPath)
	}
	sessionRoot := filepath.Join(filepath.Dir(r.sp.sessions), "sessions-v1", r.sp.sessionID)
	if !strings.HasPrefix(rec.CredentialFile, sessionRoot+string(os.PathSeparator)) {
		r.t.Fatalf("fixture credential %q is outside the fixture session tree %q", rec.CredentialFile, sessionRoot)
	}
}

// guardedTransport counts every reload request and refuses any request that
// does not target the fixture daemon's own loopback port with the fixture
// credential. It proves the request count and per-session isolation without
// trusting the summary alone.
type guardedTransport struct {
	port       int
	token      string
	requests   int
	violations int
}

func (g *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	g.requests++
	target := fmt.Sprintf("127.0.0.1:%d", g.port)
	if req.Method != http.MethodPost || req.URL.Host != target || req.URL.Path != "/reload" {
		g.violations++
		return nil, errors.New("guarded transport: request outside the fixture daemon")
	}
	if req.Header.Get("Authorization") != "Bearer "+g.token {
		g.violations++
		return nil, errors.New("guarded transport: request without the fixture credential")
	}
	return http.DefaultTransport.RoundTrip(req)
}

// TestReloadExecutorReloadsRealDaemon proves the production reload executor
// against a real throwaway daemon: discovery runs under the isolated
// environment and targets the fixture registry, the discovery document is
// validated against the sole fixture session before any credential read or
// request, the injected prepare-flex-config stand-in runs exactly once, and a
// guarded transport proves exactly one authenticated POST /reload that the
// daemon accepts (200, sync or queued). The daemon is terminated on every
// exit path by spawnDaemon's cleanup; the host registry and host flex
// tooling are never touched.
func TestReloadExecutorReloadsRealDaemon(t *testing.T) {
	bin := polytokenBin(t)
	if bin == "" {
		t.Skip("POLYTOKEN_CONTRACT_BIN / POLYTOKEN_BIN not set; opt-in suite")
	}
	requireDaemonCapabilities(t, bin)

	work := t.TempDir()
	sp := spawnDaemon(t, work)
	if code := sp.health(t); code != http.StatusOK {
		t.Fatalf("daemon unhealthy after spawn: /health = %d", code)
	}

	// Inject a controlled prepare-flex-config stand-in: LookPath resolves the
	// tool to a test-owned script, never to host PATH tooling, and the
	// contract runner executes it under the isolated environment.
	flexBin := filepath.Join(work, "prepare-flex-config")
	script := "#!/usr/bin/env bash\nexit 0\n"
	if err := os.WriteFile(flexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	runner := &contractRunner{t: t, bin: bin, flexBin: flexBin, work: work, sp: sp}
	guard := &guardedTransport{port: sp.port, token: sp.token}
	executor := reload.Executor{
		Binary:      bin,
		SessionsDir: sp.sessions,
		LookPath: func(name string) (string, error) {
			if name == "prepare-flex-config" {
				return flexBin, nil
			}
			return "", exec.ErrNotFound
		},
		Run:        runner,
		HTTPClient: guardedClient(guard),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	summary := executor.ReloadAfterEnabledChange(ctx)

	// The fixture-identity gate ran inside the runner before the executor
	// could read credentials or send requests; the guard now proves the
	// request side.
	if runner.discoveryCalls != 1 {
		t.Fatalf("discovery invocations = %d, want 1", runner.discoveryCalls)
	}
	if runner.flexCalls != 1 {
		t.Fatalf("flex invocations = %d, want exactly one", runner.flexCalls)
	}
	if guard.violations != 0 {
		t.Fatalf("guarded transport refused %d request(s) outside the fixture daemon", guard.violations)
	}
	if guard.requests != 1 {
		t.Fatalf("guarded transport saw %d request(s), want exactly one authenticated POST /reload", guard.requests)
	}
	if summary.FlexPrep != reload.FlexRan || summary.FlexReason != "" {
		t.Fatalf("flex prep = %s/%q, want ran", summary.FlexPrep, summary.FlexReason)
	}
	if summary.Discovery != reload.DiscoveryOK {
		t.Fatalf("discovery = %s/%q, want ok", summary.Discovery, summary.DiscoveryReason)
	}
	if summary.Discovered != 1 || len(summary.Sessions) != 1 {
		t.Fatalf("discovered = %d, sessions = %+v, want exactly the fixture session", summary.Discovered, summary.Sessions)
	}
	if summary.Sessions[0].SessionID != sp.sessionID {
		t.Fatalf("discovered session = %q, want the fixture session %q", summary.Sessions[0].SessionID, sp.sessionID)
	}
	if summary.Sessions[0].Status != reload.SessionAccepted && summary.Sessions[0].Status != reload.SessionQueued {
		t.Fatalf("reload result = %+v, want accepted or queued", summary.Sessions[0])
	}
	if summary.HasFailures() {
		t.Fatalf("summary carries failures: %+v", summary)
	}
	if code := sp.health(t); code != http.StatusOK {
		t.Fatalf("daemon unhealthy after reload: /health = %d", code)
	}
}

// guardedClient builds the reload client under test: the guarded transport
// with the production timeout and the production never-follow-redirects
// policy.
func guardedClient(guard *guardedTransport) *http.Client {
	return &http.Client{
		Timeout:   reload.ReloadRequestTimeout,
		Transport: guard,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// TestReloadExecutorQueuedAndConflictWithControlledResponders proves the
// queued-accepted and conflict-surfaced legs against controlled responders.
// The conflict session is discovered FIRST, ahead of the healthy queued
// session, so the assertions prove a surfaced conflict does not skip the
// session after it: a 409 turn_in_flight is surfaced with its fixed reason
// code, and the queued session still receives its own request and counts as
// accepted. A flex failure is surfaced without skipping reload. Discovery is
// a controlled stand-in binary, so the fixture registry and both responders
// are synthetic; the host registry and host flex tooling are never touched.
// This test is fully synthetic and runs without the opt-in contract binary:
// it is the safe isolated contract leg of this suite.
func TestReloadExecutorQueuedAndConflictWithControlledResponders(t *testing.T) {
	work := t.TempDir()
	queuedHits, conflictHits := 0, 0
	var queuedAuth, conflictAuth string
	queued := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queuedHits++
		queuedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"queued":true}`))
	}))
	defer queued.Close()
	conflict := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conflictHits++
		conflictAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"turn_in_flight"}`))
	}))
	defer conflict.Close()

	writeCred := func(name, token string) string {
		path := filepath.Join(work, name+".json")
		if err := os.WriteFile(path, []byte(`{"token":`+fmt.Sprintf("%q", token)+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	queuedCred := writeCred("queued", "tok-queued")
	conflictCred := writeCred("conflict", "tok-conflict")

	// Controlled discovery stand-in: emits the canned fixture registry.
	discovery := filepath.Join(work, "polytoken-fake")
	// The conflict record is listed first so the executor reaches the failing
	// session before the healthy queued one: a surfaced conflict must not skip
	// the session that follows it.
	doc := fmt.Sprintf(`[{"session_id":"sess-conflict","port":%d,"credential_file_path":%q},{"session_id":"sess-queued","port":%d,"credential_file_path":%q}]`,
		serverPort(t, conflict), conflictCred, serverPort(t, queued), queuedCred)
	if err := os.WriteFile(discovery, []byte("#!/usr/bin/env bash\ncat <<'JSON'\n"+doc+"\nJSON\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Controlled flex stand-in: always fails; reload must still proceed.
	flexBin := filepath.Join(work, "prepare-flex-config")
	if err := os.WriteFile(flexBin, []byte("#!/usr/bin/env bash\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	executor := reload.Executor{
		Binary: discovery,
		LookPath: func(name string) (string, error) {
			if name == "prepare-flex-config" {
				return flexBin, nil
			}
			return "", exec.ErrNotFound
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	summary := executor.ReloadAfterEnabledChange(ctx)

	if summary.FlexPrep != reload.FlexFailed || summary.FlexReason != reload.ReasonFlexPrepFailed {
		t.Fatalf("flex prep = %s/%q, want failed/%s", summary.FlexPrep, summary.FlexReason, reload.ReasonFlexPrepFailed)
	}
	if summary.Discovery != reload.DiscoveryOK || summary.Discovered != 2 {
		t.Fatalf("discovery = %s/%q discovered=%d, want ok/2", summary.Discovery, summary.DiscoveryReason, summary.Discovered)
	}
	if len(summary.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want two results", summary.Sessions)
	}
	if summary.Sessions[0].SessionID != "sess-conflict" || summary.Sessions[0].Status != reload.SessionFailed || summary.Sessions[0].Reason != reload.ReasonHTTP409TurnInFlight {
		t.Fatalf("conflict session = %+v, want failed/http_409_turn_in_flight", summary.Sessions[0])
	}
	if summary.Sessions[1].SessionID != "sess-queued" || summary.Sessions[1].Status != reload.SessionQueued {
		t.Fatalf("queued session = %+v, want queued (accepted) even after the preceding conflict failure", summary.Sessions[1])
	}
	if !summary.HasFailures() {
		t.Fatal("the surfaced conflict must make the summary a failure")
	}
	// Both requests must land: the conflict is served first and the healthy
	// queued session is still reached afterward, each with its own credential.
	if conflictHits != 1 || queuedHits != 1 {
		t.Fatalf("responder hits conflict=%d queued=%d, want 1/1", conflictHits, queuedHits)
	}
	if conflictAuth != "Bearer tok-conflict" || queuedAuth != "Bearer tok-queued" {
		t.Fatalf("bearer headers = %q/%q, want each session's own credential", conflictAuth, queuedAuth)
	}
}

// serverPort parses the port out of an httptest server URL.
func serverPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	var port int
	if _, err := fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port); err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return port
}
