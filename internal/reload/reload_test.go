package reload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRunner is an injected CommandRunner: it records each invocation and
// returns canned output or an error. A blocking runner honors context
// cancellation so timeout classification is exercisable.
type fakeRunner struct {
	invocations []fakeInvocation
	out         []byte
	err         error
	// errFor maps a command name to the error its invocation returns, after
	// recording the call.
	errFor map[string]error
	block  bool
}

type fakeInvocation struct {
	name string
	args []string
}

func (r *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.invocations = append(r.invocations, fakeInvocation{name: name, args: append([]string(nil), args...)})
	if r.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err, ok := r.errFor[name]; ok {
		return nil, err
	}
	return r.out, r.err
}

func (r *fakeRunner) count(name string) int {
	n := 0
	for _, inv := range r.invocations {
		if inv.name == name {
			n++
		}
	}
	return n
}

// harness wires an Executor over a fake runner, a flex tool presence switch,
// and a temp directory holding credential files.
type harness struct {
	runner *fakeRunner
	dir    string
	exec   Executor
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{runner: &fakeRunner{}, dir: dir}
	h.exec = Executor{
		Binary: "/fake/bin/polytoken",
		LookPath: func(string) (string, error) {
			return "", os.ErrNotExist
		},
		Run: h.runner,
	}
	return h
}

// writeCredential writes one session credential file and returns its path.
func (h *harness) writeCredential(t *testing.T, name, token string) string {
	t.Helper()
	path := filepath.Join(h.dir, name+".json")
	doc, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		t.Fatalf("marshal credential: %v", err)
	}
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatalf("write credential: %v", err)
	}
	return path
}

// discoveryDoc renders the sessions --format json array for the given
// records.
func discoveryDoc(t *testing.T, records ...map[string]any) []byte {
	t.Helper()
	// json.Marshal of a nil slice produces the literal null, which is a
	// discovery failure, not a zero-session pass: the empty case marshals an
	// explicit empty array.
	if records == nil {
		records = []map[string]any{}
	}
	out, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal discovery doc: %v", err)
	}
	return out
}

func serverPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	var port int
	if _, err := fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port); err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return port
}

func TestFlexPrepAbsentIsNoOp(t *testing.T) {
	h := newHarness(t)
	h.runner.out = discoveryDoc(t)
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.FlexPrep != FlexNotPresent || summary.FlexReason != "" {
		t.Fatalf("flex prep = %s/%q, want not_present", summary.FlexPrep, summary.FlexReason)
	}
	if summary.Discovery != DiscoveryOK {
		t.Fatalf("discovery = %s, want ok", summary.Discovery)
	}
	if summary.HasFailures() {
		t.Fatalf("absent flex tool must not be a failure: %+v", summary)
	}
}

func TestFlexPrepRanOnce(t *testing.T) {
	h := newHarness(t)
	h.exec.LookPath = func(string) (string, error) { return "/fake/bin/prepare-flex-config", nil }
	h.runner.out = discoveryDoc(t)
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.FlexPrep != FlexRan {
		t.Fatalf("flex prep = %s, want ran", summary.FlexPrep)
	}
	if got := h.runner.count("/fake/bin/prepare-flex-config"); got != 1 {
		t.Fatalf("flex tool invocations = %d, want 1", got)
	}
}

func TestFlexPrepFailureSurfacedButReloadProceeds(t *testing.T) {
	h := newHarness(t)
	h.exec.LookPath = func(string) (string, error) { return "/fake/bin/prepare-flex-config", nil }
	h.runner.out = discoveryDoc(t)
	// Fail only the flex tool so discovery output stays clean.
	h.runner.errFor = map[string]error{"/fake/bin/prepare-flex-config": fmt.Errorf("exit status 1")}
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.FlexPrep != FlexFailed || summary.FlexReason != ReasonFlexPrepFailed {
		t.Fatalf("flex prep = %s/%q, want failed/%s", summary.FlexPrep, summary.FlexReason, ReasonFlexPrepFailed)
	}
	if summary.Discovery != DiscoveryOK {
		t.Fatalf("discovery = %s, want ok after flex failure", summary.Discovery)
	}
	if got := h.runner.count("/fake/bin/prepare-flex-config"); got != 1 {
		t.Fatalf("flex tool invocations = %d, want 1", got)
	}
}

func TestDiscoveryEmptyArrayIsSuccessfulZeroSessionPass(t *testing.T) {
	h := newHarness(t)
	h.runner.out = discoveryDoc(t)
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.Discovery != DiscoveryOK || summary.Discovered != 0 || len(summary.Sessions) != 0 {
		t.Fatalf("empty discovery = %s/%d/%+v", summary.Discovery, summary.Discovered, summary.Sessions)
	}
	if summary.HasFailures() {
		t.Fatalf("empty discovery must not fail: %+v", summary)
	}
}

func TestDiscoveryCommandFailure(t *testing.T) {
	h := newHarness(t)
	h.runner.err = fmt.Errorf("boom")
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.Discovery != DiscoveryCommandFailed || summary.DiscoveryReason != ReasonDiscoveryCommandFailed {
		t.Fatalf("discovery = %s/%q", summary.Discovery, summary.DiscoveryReason)
	}
	if len(summary.Sessions) != 0 {
		t.Fatalf("zero reloads expected on discovery failure: %+v", summary.Sessions)
	}
	if !summary.HasFailures() {
		t.Fatal("discovery failure must surface")
	}
}

func TestDiscoveryUnparseableDocumentIsFailure(t *testing.T) {
	h := newHarness(t)
	h.runner.out = []byte("{not json")
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.Discovery != DiscoveryCommandFailed || summary.DiscoveryReason != ReasonDiscoveryCommandFailed {
		t.Fatalf("discovery = %s/%q, want command-failed", summary.Discovery, summary.DiscoveryReason)
	}
}

func TestDiscoveryNullDocumentIsFailure(t *testing.T) {
	h := newHarness(t)
	// A JSON null document decodes without error into a nil slice; it is a
	// faulty-binary discovery failure, never a silent zero-session pass.
	h.runner.out = []byte("null")
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.Discovery != DiscoveryCommandFailed || summary.DiscoveryReason != ReasonDiscoveryCommandFailed {
		t.Fatalf("discovery = %s/%q, want command-failed", summary.Discovery, summary.DiscoveryReason)
	}
	if len(summary.Sessions) != 0 {
		t.Fatalf("zero reloads expected on a null discovery document: %+v", summary.Sessions)
	}
	if !summary.HasFailures() {
		t.Fatal("null discovery must surface")
	}
}

func TestDiscoveryTimeout(t *testing.T) {
	h := newHarness(t)
	h.runner.block = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	summary := h.exec.ReloadAfterEnabledChange(ctx)
	if summary.Discovery != DiscoveryTimedOut || summary.DiscoveryReason != ReasonDiscoveryTimedOut {
		t.Fatalf("discovery = %s/%q, want timed-out", summary.Discovery, summary.DiscoveryReason)
	}
}

func TestMalformedRecordDoesNotSkipHealthyNeighbor(t *testing.T) {
	h := newHarness(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cred := h.writeCredential(t, "sess-good", "tok-good")
	h.runner.out = discoveryDoc(t,
		map[string]any{"session_id": "sess-bad", "port": "not-a-port", "credential_file_path": cred},
		map[string]any{"session_id": "sess-good", "port": serverPort(t, server), "credential_file_path": cred},
	)
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.Discovered != 1 {
		t.Fatalf("discovered = %d, want 1", summary.Discovered)
	}
	if len(summary.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want malformed failure plus healthy result", summary.Sessions)
	}
	if summary.Sessions[0].Status != SessionFailed || summary.Sessions[0].Reason != ReasonDiscoveryMalformed {
		t.Fatalf("malformed record = %+v", summary.Sessions[0])
	}
	if summary.Sessions[1].Status != SessionAccepted {
		t.Fatalf("healthy neighbor = %+v, want accepted", summary.Sessions[1])
	}
	if !summary.HasFailures() {
		t.Fatal("malformed record must surface")
	}
}

func TestReloadStatusClassification(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus SessionStatus
		wantReason string
	}{
		{"200 sync", http.StatusOK, `{"ok":true}`, SessionAccepted, ""},
		{"200 queued", http.StatusOK, `{"queued":true}`, SessionQueued, ""},
		{"200 unparseable body", http.StatusOK, `{bad`, SessionAccepted, ""},
		{"401", http.StatusUnauthorized, `secret-body`, SessionFailed, ReasonHTTP401},
		{"409 turn in flight", http.StatusConflict, `{"reason":"turn_in_flight"}`, SessionFailed, ReasonHTTP409TurnInFlight},
		{"409 reload already queued", http.StatusConflict, `{"code":"reload_already_queued"}`, SessionFailed, ReasonHTTP409ReloadAlreadyQueued},
		{"409 reload blocked queued input", http.StatusConflict, `{"error":"reload_blocked_queued_input"}`, SessionFailed, ReasonHTTP409ReloadBlockedQueuedInput},
		{"409 unknown", http.StatusConflict, `{"reason":"something_else"}`, SessionFailed, ReasonHTTP409},
		{"409 unparseable", http.StatusConflict, `secret-body`, SessionFailed, ReasonHTTP409},
		{"422", http.StatusUnprocessableEntity, `{"detail":"model unavailable"}`, SessionFailed, ReasonHTTP422},
		{"500", http.StatusInternalServerError, `secret-body`, SessionFailed, "http_500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			cred := h.writeCredential(t, "sess", "tok")
			h.runner.out = discoveryDoc(t, map[string]any{
				"session_id": "sess", "port": serverPort(t, server), "credential_file_path": cred,
			})
			summary := h.exec.ReloadAfterEnabledChange(context.Background())
			if len(summary.Sessions) != 1 {
				t.Fatalf("sessions = %+v", summary.Sessions)
			}
			got := summary.Sessions[0]
			if got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("result = %+v, want %s/%s", got, tc.wantStatus, tc.wantReason)
			}
		})
	}
}

func TestTransportFailureSurfaced(t *testing.T) {
	h := newHarness(t)
	// Nothing listens on this port: the request fails at transport level.
	h.runner.out = discoveryDoc(t, map[string]any{
		"session_id": "sess", "port": 1, "credential_file_path": h.writeCredential(t, "sess", "tok"),
	})
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if len(summary.Sessions) != 1 || summary.Sessions[0].Reason != ReasonHTTPTransportFailed {
		t.Fatalf("sessions = %+v, want transport failure", summary.Sessions)
	}
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	// The second listener proves the redirect is never followed and the
	// bearer token never reaches it.
	var secondHits int
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/reload", http.StatusFound)
	}))
	defer first.Close()

	h := newHarness(t)
	h.exec.HTTPClient = defaultClient()
	cred := h.writeCredential(t, "sess", "tok-secret")
	h.runner.out = discoveryDoc(t, map[string]any{
		"session_id": "sess", "port": serverPort(t, first), "credential_file_path": cred,
	})
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if len(summary.Sessions) != 1 || summary.Sessions[0].Reason != ReasonHTTPRedirect {
		t.Fatalf("sessions = %+v, want http_redirect", summary.Sessions)
	}
	if secondHits != 0 {
		t.Fatalf("redirect target received %d requests, want 0", secondHits)
	}
}

func TestCredentialUnreadableSurfaced(t *testing.T) {
	h := newHarness(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	h.runner.out = discoveryDoc(t, map[string]any{
		"session_id": "sess", "port": serverPort(t, server),
		"credential_file_path": filepath.Join(h.dir, "missing.json"),
	})
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if len(summary.Sessions) != 1 || summary.Sessions[0].Reason != ReasonCredentialUnreadable {
		t.Fatalf("sessions = %+v, want credential_unreadable", summary.Sessions)
	}
}

func TestTokenNeverAppearsInSummary(t *testing.T) {
	h := newHarness(t)
	var seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	cred := h.writeCredential(t, "sess", "tok-canary")
	h.runner.out = discoveryDoc(t, map[string]any{
		"session_id": "sess", "port": serverPort(t, server), "credential_file_path": cred,
	})
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if seenAuth != "Bearer tok-canary" {
		t.Fatalf("authorization header = %q, want the session's own bearer token", seenAuth)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if strings.Contains(string(encoded), "tok-canary") {
		t.Fatalf("token leaked into summary: %s", encoded)
	}
	if strings.Contains(string(encoded), "secret") {
		t.Fatalf("summary carries non-fixed text: %s", encoded)
	}
}

func TestFailureIsolationAcrossSessions(t *testing.T) {
	h := newHarness(t)
	var hits int
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer bad.Close()
	cred := h.writeCredential(t, "sess", "tok")
	h.runner.out = discoveryDoc(t,
		map[string]any{"session_id": "a", "port": serverPort(t, bad), "credential_file_path": cred},
		map[string]any{"session_id": "b", "port": serverPort(t, good), "credential_file_path": cred},
		map[string]any{"session_id": "c", "port": serverPort(t, good), "credential_file_path": cred},
	)
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if hits != 2 {
		t.Fatalf("healthy daemons received %d requests, want 2", hits)
	}
	if summary.Sessions[0].Reason != ReasonHTTP401 || summary.Sessions[1].Status != SessionAccepted || summary.Sessions[2].Status != SessionAccepted {
		t.Fatalf("sessions = %+v", summary.Sessions)
	}
}

func TestDiscoveryArgsUseBinaryAndFormat(t *testing.T) {
	h := newHarness(t)
	h.exec.SessionsDir = "/fixture/registry"
	h.runner.out = discoveryDoc(t)
	h.exec.ReloadAfterEnabledChange(context.Background())
	if len(h.runner.invocations) == 0 {
		t.Fatal("no discovery invocation recorded")
	}
	inv := h.runner.invocations[0]
	if inv.name != "/fake/bin/polytoken" {
		t.Fatalf("discovery binary = %q", inv.name)
	}
	want := []string{"sessions", "--format", "json", "--sessions-dir", "/fixture/registry"}
	if strings.Join(inv.args, " ") != strings.Join(want, " ") {
		t.Fatalf("discovery args = %v, want %v", inv.args, want)
	}
}

// --- production runner pipe-wait bounds -------------------------------------

// writeHolderScript writes a POSIX shell script that starts a background
// child inheriting the script's stdout/stderr. The child outlives the direct
// command, holding the inherited pipes open past any deadline that does not
// bound the wait.
func writeHolderScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "holder.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestExecRunnerBoundedPipeWait drives the REAL production runner with a
// controlled descendant retaining the pipes: the wait must be finite, never
// the indefinite EOF wait of a zero WaitDelay.
func TestExecRunnerBoundedPipeWait(t *testing.T) {
	t.Run("context deadline with descendant holding pipes", func(t *testing.T) {
		script := writeHolderScript(t, "sleep 4 &\nsleep 4")
		runner := execRunner{waitDelay: 250 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := runner.Run(ctx, script)
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the context deadline error", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("runner waited %v for descendant-held pipes; the WaitDelay bound must hold", elapsed)
		}
	})

	t.Run("clean exit with descendant holding pipes", func(t *testing.T) {
		// The direct command exits immediately; only the descendant keeps the
		// pipe open. The runner must still return within the bound.
		script := writeHolderScript(t, "sleep 4 &\nexit 0")
		runner := execRunner{waitDelay: 250 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, _ = runner.Run(ctx, script)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("runner waited %v for a descendant-held pipe; WaitDelay must bound it", elapsed)
		}
	})

	t.Run("discard seam avoids pipes entirely", func(t *testing.T) {
		script := writeHolderScript(t, "sleep 4 &\nsleep 4")
		runner := execRunner{waitDelay: 250 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := runner.RunDiscard(ctx, script)
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the context deadline error", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("discard runner waited %v; the bound must hold", elapsed)
		}
	})
}

// discardRecordingRunner implements both runner seams and records which one
// the executor used for flex prep.
type discardRecordingRunner struct {
	fakeRunner
	discardUsed bool
}

func (r *discardRecordingRunner) RunDiscard(ctx context.Context, name string, args ...string) error {
	r.discardUsed = true
	_, err := r.fakeRunner.Run(ctx, name, args...)
	return err
}

func TestFlexPrepPrefersDiscardSeam(t *testing.T) {
	h := newHarness(t)
	inner := &discardRecordingRunner{fakeRunner: fakeRunner{out: discoveryDoc(t)}}
	h.exec.Run = inner
	h.exec.LookPath = func(string) (string, error) { return "/fake/bin/prepare-flex-config", nil }
	summary := h.exec.ReloadAfterEnabledChange(context.Background())
	if summary.FlexPrep != FlexRan {
		t.Fatalf("flex prep = %s, want ran", summary.FlexPrep)
	}
	if !inner.discardUsed {
		t.Fatal("flex prep must use the discard seam when the runner provides it")
	}
	if got := inner.count("/fake/bin/prepare-flex-config"); got != 1 {
		t.Fatalf("flex tool invocations = %d, want 1", got)
	}
}
