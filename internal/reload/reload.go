// Package reload implements the best-effort post-commit session reload: the
// installed prepare-flex-config tool (when present), live session discovery
// through the Polytoken binary, and one authenticated POST /reload per
// discovered session. It is deliberately best effort — no convergence
// guarantee, no retries, no durable state (LAP-414 operator decisions).
//
// Every surfaced reason is a fixed code: tokens, credential contents,
// response bodies, and subprocess stderr never reach any output.
package reload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// Bounded timings. Flex prep runs once per committing pass; discovery must
// never hang the command; each reload request matches the former hook's
// five-second client timeout.
const (
	FlexPrepTimeout      = 60 * time.Second
	DiscoveryTimeout     = 10 * time.Second
	ReloadRequestTimeout = 5 * time.Second
)

// bodyBound caps every response body the executor reads. Classification only
// needs the queued flag and the 409 reason; nothing else is parsed.
const bodyBound = 4 << 10

// FlexPrepStatus is the prepare-flex-config outcome of one pass.
type FlexPrepStatus string

const (
	// FlexNotPresent records that prepare-flex-config is not installed.
	// Absence is a documented no-op, not an error.
	FlexNotPresent FlexPrepStatus = "not_present"
	// FlexRan records a successful flex preparation run.
	FlexRan FlexPrepStatus = "ran"
	// FlexFailed records a failed or timed-out flex preparation run. The
	// pass still proceeds to reload: the enabled change is committed truth
	// and flex is derived, transient config.
	FlexFailed FlexPrepStatus = "failed"
)

// DiscoveryStatus is the session-discovery outcome of one pass.
type DiscoveryStatus string

const (
	// DiscoveryOK records a successful discovery run; an empty array is a
	// successful zero-session pass.
	DiscoveryOK DiscoveryStatus = "ok"
	// DiscoveryCommandFailed records a discovery subprocess failure or an
	// unparseable discovery document. Zero sessions are reloaded.
	DiscoveryCommandFailed DiscoveryStatus = "command-failed"
	// DiscoveryTimedOut records a discovery run that exceeded its bounded
	// deadline. Zero sessions are reloaded.
	DiscoveryTimedOut DiscoveryStatus = "timed-out"
)

// SessionStatus is one session's reload result.
type SessionStatus string

const (
	// SessionAccepted records a 200 applied synchronously.
	SessionAccepted SessionStatus = "accepted"
	// SessionQueued records a reload that will run later: a 200 with
	// queued: true, or a 409 saying a reload is already queued. Queued counts
	// as accepted.
	SessionQueued SessionStatus = "queued"
	// SessionFailed records a surfaced failure with a fixed reason code.
	SessionFailed SessionStatus = "failed"
)

// Fixed reason codes. These are the only failure texts the executor produces;
// subprocess stderr, response bodies, and credentials never appear.
const (
	ReasonFlexPrepFailed                  = "flex_prep_failed"
	ReasonDiscoveryCommandFailed          = "discovery_command_failed"
	ReasonDiscoveryTimedOut               = "discovery_timed_out"
	ReasonDiscoveryMalformed              = "discovery_malformed"
	ReasonCredentialUnreadable            = "credential_unreadable"
	ReasonHTTPRedirect                    = "http_redirect"
	ReasonHTTP401                         = "http_401"
	ReasonHTTP409                         = "http_409"
	ReasonHTTP409TurnInFlight             = "http_409_turn_in_flight"
	ReasonHTTP409ReloadBlockedQueuedInput = "http_409_reload_blocked_queued_input"
	ReasonHTTP422                         = "http_422"
	ReasonHTTPTransportFailed             = "http_transport_failed"
)

// SessionResult is one discovered session's reload outcome.
type SessionResult struct {
	// SessionID is the discovered session id; empty when the record was
	// malformed and no usable id could be decoded.
	SessionID string        `json:"session_id,omitempty"`
	Status    SessionStatus `json:"status"`
	// Reason is a fixed reason code; empty for accepted and queued results.
	Reason string `json:"reason,omitempty"`
}

// ReloadSummary is the complete result of one best-effort reload pass.
type ReloadSummary struct {
	FlexPrep        FlexPrepStatus  `json:"flex_prep"`
	FlexReason      string          `json:"flex_reason,omitempty"`
	Discovery       DiscoveryStatus `json:"discovery"`
	DiscoveryReason string          `json:"discovery_reason,omitempty"`
	// Discovered counts the well-formed session records discovery produced;
	// malformed records are surfaced separately as session failures.
	Discovered int             `json:"discovered"`
	Sessions   []SessionResult `json:"sessions"`
}

// HasFailures reports whether the pass surfaced any failure: a flex-prep
// failure, a discovery failure, or any session failure. Accepted and queued
// results are never failures.
func (s ReloadSummary) HasFailures() bool {
	if s.FlexPrep == FlexFailed || s.Discovery != DiscoveryOK {
		return true
	}
	for _, session := range s.Sessions {
		if session.Status == SessionFailed {
			return true
		}
	}
	return false
}

// SessionReloader performs the post-commit reload for one committed
// provider enabled change. The production implementation is Executor; tests
// inject spies or controlled servers.
type SessionReloader interface {
	ReloadAfterEnabledChange(ctx context.Context) ReloadSummary
}

var _ SessionReloader = Executor{}

// CommandRunner executes one subprocess under the given context and returns
// its stdout. Implementations must never fold stderr into the returned error
// text: the executor maps every error to a fixed reason code.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// discardRunner is the optional production seam for a command whose output
// the executor never reads (flex prep). Connecting stdout/stderr to
// /dev/null avoids inherited pipes entirely, so a descendant cannot keep a
// cancelled run waiting for EOF.
type discardRunner interface {
	RunDiscard(ctx context.Context, name string, args ...string) error
}

// defaultPipeWaitDelay bounds how long the production runner waits for the
// command's I/O pipes to close after the process exits or the context is
// canceled. CommandContext kills only the direct process; a descendant that
// inherits a pipe would otherwise keep the wait alive indefinitely.
const defaultPipeWaitDelay = 5 * time.Second

// execRunner is the production CommandRunner: a plain subprocess with the
// inherited environment. A context-deadline kill is reported as the context
// error so callers can classify timeouts. waitDelay overrides the production
// pipe-wait bound for tests; zero selects the default.
type execRunner struct {
	waitDelay time.Duration
}

var (
	_ CommandRunner = execRunner{}
	_ discardRunner = execRunner{}
)

func (r execRunner) pipeWaitDelay() time.Duration {
	if r.waitDelay > 0 {
		return r.waitDelay
	}
	return defaultPipeWaitDelay
}

func (r execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = r.pipeWaitDelay()
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("reload: command failed")
	}
	return out, nil
}

// RunDiscard runs a command whose stdout/stderr the caller never reads: both
// connect to /dev/null, so no pipes exist for a descendant to hold open.
func (r execRunner) RunDiscard(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = r.pipeWaitDelay()
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New("reload: command failed")
	}
	return nil
}

// Executor is the production SessionReloader. Binary is the Polytoken
// executable used for discovery (resolved by the caller the same way the
// validation runner resolves it). SessionsDir, when non-empty, is passed to
// discovery so a contract test can isolate the fixture registry; production
// leaves it empty.
type Executor struct {
	Binary      string
	SessionsDir string
	// LookPath resolves the flex tool; nil defaults to exec.LookPath.
	LookPath func(string) (string, error)
	// Run executes subprocesses; nil defaults to a plain exec runner.
	Run CommandRunner
	// HTTPClient issues reload requests; nil defaults to a five-second
	// client that never follows redirects.
	HTTPClient *http.Client
}

// ReloadAfterEnabledChange runs the single-pass sequence: flex prep, session
// discovery, then one authenticated reload per discovered session. A flex
// failure never skips reload; one session's failure never skips the others.
func (e Executor) ReloadAfterEnabledChange(ctx context.Context) ReloadSummary {
	summary := ReloadSummary{Sessions: []SessionResult{}}
	summary.FlexPrep, summary.FlexReason = e.flexPrep(ctx)

	records, status, reason := e.discover(ctx)
	summary.Discovery = status
	summary.DiscoveryReason = reason
	if status != DiscoveryOK {
		return summary
	}

	var discovered int
	for _, raw := range records {
		session, ok := decodeSession(raw)
		if !ok {
			// A malformed record never skips healthy neighbors: it is
			// dropped and surfaced as its own failure.
			summary.Sessions = append(summary.Sessions, SessionResult{
				Status: SessionFailed,
				Reason: ReasonDiscoveryMalformed,
			})
			continue
		}
		discovered++
		summary.Sessions = append(summary.Sessions, e.reloadSession(ctx, session))
	}
	summary.Discovered = discovered
	return summary
}

// flexPrep runs the installed prepare-flex-config exactly once under a
// bounded timeout. Absence is a documented no-op; every failure maps to the
// single fixed flex_prep_failed code.
func (e Executor) flexPrep(ctx context.Context) (FlexPrepStatus, string) {
	lookPath := e.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	path, err := lookPath(flexTool)
	if err != nil {
		return FlexNotPresent, ""
	}
	runCtx, cancel := context.WithTimeout(ctx, FlexPrepTimeout)
	defer cancel()
	runner := e.Run
	if runner == nil {
		runner = execRunner{}
	}
	// Flex output is never read: prefer the discard seam so a flex descendant
	// cannot hold an inherited pipe open past the bounded deadline.
	var runErr error
	if discard, ok := runner.(discardRunner); ok {
		runErr = discard.RunDiscard(runCtx, path)
	} else {
		_, runErr = runner.Run(runCtx, path)
	}
	if runErr != nil {
		return FlexFailed, ReasonFlexPrepFailed
	}
	return FlexRan, ""
}

const flexTool = "prepare-flex-config"

// discoveredSession is one defensively decoded discovery record. Every field
// is validated independently; the Polytoken binary is independently
// versioned, so no schema is assumed beyond this minimal shape.
type discoveredSession struct {
	SessionID      string
	Port           int
	CredentialFile string
}

// discover runs `polytoken sessions --format json` under its own bounded
// context and returns the raw records. A non-JSON or unparseable document is
// a discovery failure with zero records; an empty array is a successful
// zero-session pass.
func (e Executor) discover(ctx context.Context) ([]json.RawMessage, DiscoveryStatus, string) {
	if e.Binary == "" {
		return nil, DiscoveryCommandFailed, ReasonDiscoveryCommandFailed
	}
	args := []string{"sessions", "--format", "json"}
	if e.SessionsDir != "" {
		args = append(args, "--sessions-dir", e.SessionsDir)
	}
	runCtx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	runner := e.Run
	if runner == nil {
		runner = execRunner{}
	}
	out, err := runner.Run(runCtx, e.Binary, args...)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, DiscoveryTimedOut, ReasonDiscoveryTimedOut
		}
		return nil, DiscoveryCommandFailed, ReasonDiscoveryCommandFailed
	}
	// Reject null rather than silently treating it as an empty session list.
	if string(bytes.TrimSpace(out)) == "null" {
		return nil, DiscoveryCommandFailed, ReasonDiscoveryCommandFailed
	}
	var records []json.RawMessage
	if err := json.Unmarshal(out, &records); err != nil {
		return nil, DiscoveryCommandFailed, ReasonDiscoveryCommandFailed
	}
	return records, DiscoveryOK, ""
}

// decodeSession validates one discovery record independently. A record is
// usable only with a non-empty session id, a valid port, and a credential
// file path.
func decodeSession(raw json.RawMessage) (discoveredSession, bool) {
	var doc struct {
		SessionID      string `json:"session_id"`
		Port           int    `json:"port"`
		CredentialFile string `json:"credential_file_path"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return discoveredSession{}, false
	}
	if doc.SessionID == "" || doc.Port <= 0 || doc.Port > 65535 || doc.CredentialFile == "" {
		return discoveredSession{}, false
	}
	return discoveredSession{
		SessionID:      doc.SessionID,
		Port:           doc.Port,
		CredentialFile: doc.CredentialFile,
	}, true
}

// reloadSession reads the session's own credential token and POSTs /reload
// to its loopback daemon. One session's failure never affects the others:
// every outcome is a fixed reason code.
func (e Executor) reloadSession(ctx context.Context, session discoveredSession) SessionResult {
	token, err := readToken(session.CredentialFile)
	if err != nil {
		return SessionResult{SessionID: session.SessionID, Status: SessionFailed, Reason: ReasonCredentialUnreadable}
	}
	client := e.HTTPClient
	if client == nil {
		client = defaultClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/reload", session.Port), bytes.NewReader(nil))
	if err != nil {
		return SessionResult{SessionID: session.SessionID, Status: SessionFailed, Reason: ReasonHTTPTransportFailed}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return SessionResult{SessionID: session.SessionID, Status: SessionFailed, Reason: ReasonHTTPTransportFailed}
	}
	defer resp.Body.Close()
	return classifyReloadResponse(session.SessionID, resp)
}

// defaultClient is the production reload client: five seconds per request
// and redirects never followed — a redirect is that session's failure, so
// the per-daemon loopback boundary is enforced, not assumed.
func defaultClient() *http.Client {
	return &http.Client{
		Timeout: ReloadRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// classifyReloadResponse maps one reload response to its session result.
func classifyReloadResponse(sessionID string, resp *http.Response) SessionResult {
	failed := func(reason string) SessionResult {
		return SessionResult{SessionID: sessionID, Status: SessionFailed, Reason: reason}
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		if queuedReload(resp.Body) {
			return SessionResult{SessionID: sessionID, Status: SessionQueued}
		}
		return SessionResult{SessionID: sessionID, Status: SessionAccepted}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return failed(ReasonHTTPRedirect)
	case resp.StatusCode == http.StatusUnauthorized:
		return failed(ReasonHTTP401)
	case resp.StatusCode == http.StatusConflict:
		reason := conflictReason(resp.Body)
		if reason == conflictReloadAlreadyQueued {
			// The session will reload on its own, so nothing is wrong.
			return SessionResult{SessionID: sessionID, Status: SessionQueued}
		}
		return failed(reason)
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return failed(ReasonHTTP422)
	default:
		// Any other status is a fixed numeric code — never body text.
		return failed(fmt.Sprintf("http_%d", resp.StatusCode))
	}
}

// queuedReload reports whether a 200 body carries queued: true. The body is
// read bounded and best effort: an unreadable or unparseable body on a 200 is
// still an accepted synchronous reload.
func queuedReload(body io.Reader) bool {
	data, err := io.ReadAll(io.LimitReader(body, bodyBound))
	if err != nil {
		return false
	}
	var doc struct {
		Queued bool `json:"queued"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	return doc.Queued
}

// conflictReloadAlreadyQueued is the daemon's 409 code for a session that
// already has a reload waiting to run.
const conflictReloadAlreadyQueued = "reload_already_queued"

// conflictReason maps a 409 body to its fixed code. The three known conflict
// codes are matched on the body's reason/code/error string fields; anything
// else is the generic http_409.
func conflictReason(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, bodyBound))
	if err != nil {
		return ReasonHTTP409
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return ReasonHTTP409
	}
	for _, key := range []string{"reason", "code", "error"} {
		value, ok := doc[key].(string)
		if !ok {
			continue
		}
		switch value {
		case "turn_in_flight":
			return ReasonHTTP409TurnInFlight
		case conflictReloadAlreadyQueued:
			return conflictReloadAlreadyQueued
		case "reload_blocked_queued_input":
			return ReasonHTTP409ReloadBlockedQueuedInput
		}
	}
	return ReasonHTTP409
}

// readToken reads one session's credential file and returns its token. The
// read is bounded; the token never leaves this function except as the bearer
// header value of that session's own reload request.
func readToken(path string) (string, error) {
	data, err := readFileBounded(path)
	if err != nil {
		return "", err
	}
	var doc struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	if doc.Token == "" {
		return "", errors.New("reload: empty credential token")
	}
	return doc.Token, nil
}

// readFileBounded reads a credential file up to bodyBound bytes.
func readFileBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, bodyBound))
}
