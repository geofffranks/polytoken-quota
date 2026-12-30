package service

// Controlled-session integration (ticket AC / plan §7): the real gate fixture
// coordinator wired to the REAL reload.Executor over a controlled discovery
// runner and loopback responders. These tests witness the full production
// transaction boundary: a committed scheduled pass, a no-change pass, and
// manual toggles each reach the executor exactly when they should, with one
// flex run per committing pass and one actual authenticated request per
// discovered session.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/reload"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

// integrationRunner is the controlled discovery/flex runner: it records every
// invocation and returns the canned sessions document for discovery.
type integrationRunner struct {
	t              *testing.T
	mu             sync.Mutex
	flexCalls      int
	discoveryCalls int
	doc            []byte
}

func (r *integrationRunner) Run(_ context.Context, name string, _ ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch name {
	case "/fake/prepare-flex-config":
		r.flexCalls++
		return nil, nil
	case "/fake/polytoken":
		r.discoveryCalls++
		return r.doc, nil
	default:
		r.t.Fatalf("unexpected subprocess %q", name)
		return nil, fmt.Errorf("integration runner: unexpected command")
	}
}

func (r *integrationRunner) counts() (flex, discovery int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flexCalls, r.discoveryCalls
}

// authRecorder is one loopback responder recording every request's
// Authorization header.
type authRecorder struct {
	mu    sync.Mutex
	auths []string
}

func (rec *authRecorder) handler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.auths = append(rec.auths, r.Header.Get("Authorization"))
		rec.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func (rec *authRecorder) hits() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]string(nil), rec.auths...)
}

func serverPortOf(t *testing.T, server *httptest.Server) int {
	t.Helper()
	var port int
	if _, err := fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port); err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return port
}

// reloadIntegrationHarness wires the gate fixture with the real reload
// Executor over two controlled loopback sessions.
type reloadIntegrationHarness struct {
	fixture *gateFixture
	runner  *integrationRunner
	recA    *authRecorder
	recB    *authRecorder
	exec    *reload.Executor
}

func newReloadIntegrationHarness(t *testing.T, enrolled ...string) *reloadIntegrationHarness {
	t.Helper()
	f := newGateFixture(t, enrolled, nil)
	for _, id := range enrolled {
		f.desired.Providers[policy.MappingID(id)] = policy.Mapping{
			Quota: &policy.QuotaConfig{Adapter: "codex", FreshnessTTL: 30 * time.Minute, BalanceGroup: "default", Weight: 1},
		}
	}

	recA := &authRecorder{}
	recB := &authRecorder{}
	serverA := httptest.NewServer(recA.handler(http.StatusOK, `{"ok":true}`))
	t.Cleanup(serverA.Close)
	serverB := httptest.NewServer(recB.handler(http.StatusOK, `{"ok":true}`))
	t.Cleanup(serverB.Close)

	dir := t.TempDir()
	writeCred := func(name, token string) string {
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"token":%q}`, token)), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	doc := fmt.Sprintf(
		`[{"session_id":"sess-a","port":%d,"credential_file_path":%q},{"session_id":"sess-b","port":%d,"credential_file_path":%q}]`,
		serverPortOf(t, serverA), writeCred("sess-a", "tok-a"),
		serverPortOf(t, serverB), writeCred("sess-b", "tok-b"),
	)

	runner := &integrationRunner{t: t, doc: []byte(doc)}
	h := &reloadIntegrationHarness{fixture: f, runner: runner, recA: recA, recB: recB}
	h.exec = &reload.Executor{
		Binary: "/fake/polytoken",
		LookPath: func(name string) (string, error) {
			if name == "prepare-flex-config" {
				return "/fake/prepare-flex-config", nil
			}
			return "", exec.ErrNotFound
		},
		Run: runner,
	}
	return h
}

func (h *reloadIntegrationHarness) coordinator() *Coordinator {
	coord := h.fixture.coordinator()
	coord.Reloader = h.exec
	return coord
}

// TestReloadIntegrationScheduledMultiProviderChange witnesses the scheduled
// form end to end: one check --reconcile --reload-sessions pass that commits
// a two-provider disable runs flex exactly once, reloads exactly one round,
// and every discovered session receives exactly one authenticated request —
// with both provider edits actually committed.
func TestReloadIntegrationScheduledMultiProviderChange(t *testing.T) {
	h := newReloadIntegrationHarness(t, "gp", "pp")
	f := h.fixture
	f.seedState(2, map[string]state.ProviderState{
		"gp": {Quota: state.QuotaLow, Availability: state.Available},
		"pp": {Quota: state.QuotaLow, Availability: state.Available},
	}, nil)
	before := f.readGlobalConfig()

	coord := h.coordinator()
	coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
		"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		"pp": {MappingID: "pp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
	}}
	out := coord.QuotaCheck(context.Background(), "", true, true)
	if !out.Accepted || out.Error != nil || out.PendingCount() != 0 {
		t.Fatalf("out=%+v err=%v", out, out.Error)
	}

	// Both provider edits are committed in the single pass.
	after := f.readGlobalConfig()
	if got := strings.Count(after, "    enabled: false\n"); got != 2 {
		t.Fatalf("committed provider disables = %d, want 2 (gp and pp):\n%s", got, after)
	}
	if got := strings.Count(after, "    enabled: true\n"); got != 1 {
		t.Fatalf("remaining provider enables = %d, want 1 (zz untouched):\n%s", got, after)
	}
	if before == after {
		t.Fatal("the scheduled pass committed no bytes")
	}

	// One refresh for the multi-change pass; one authenticated request per
	// discovered session, each with its own credential.
	flex, discovery := h.runner.counts()
	if flex != 1 {
		t.Fatalf("flex runs = %d, want exactly one for a multi-change pass", flex)
	}
	if discovery != 1 {
		t.Fatalf("discovery runs = %d, want 1", discovery)
	}
	if got := h.recA.hits(); len(got) != 1 || got[0] != "Bearer tok-a" {
		t.Fatalf("session-a requests = %v, want one request with its own bearer", got)
	}
	if got := h.recB.hits(); len(got) != 1 || got[0] != "Bearer tok-b" {
		t.Fatalf("session-b requests = %v, want one request with its own bearer", got)
	}
	if out.Reload == nil || out.Reload.Discovered != 2 || out.Reload.HasFailures() {
		t.Fatalf("reload summary = %+v, want two accepted sessions without failures", out.Reload)
	}
	if out.Problem {
		t.Fatal("a clean two-session reload must not set Problem")
	}
}

// TestReloadIntegrationNoOpPassDoesNothing witnesses the no-change leg: a
// scheduled pass with no proven enabled change performs no flex run, no
// discovery, and no requests at all.
func TestReloadIntegrationNoOpPassDoesNothing(t *testing.T) {
	h := newReloadIntegrationHarness(t, "gp", "pp")
	f := h.fixture
	f.seedState(2, map[string]state.ProviderState{
		"gp": {Quota: state.QuotaNormal, Availability: state.Available},
		"pp": {Quota: state.QuotaNormal, Availability: state.Available},
	}, nil)
	before := f.readGlobalConfig()

	coord := h.coordinator()
	coord.QuotaPoller = &fakePoller{results: map[string]quota.QuotaSnapshot{
		"gp": {MappingID: "gp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
		"pp": {MappingID: "pp", Status: quota.SourceFresh, CheckedAt: f.clock.t},
	}}
	out := coord.QuotaCheck(context.Background(), "", true, true)
	if !out.Accepted || out.Error != nil || out.PendingCount() != 0 {
		t.Fatalf("out=%+v err=%v", out, out.Error)
	}
	if got := f.readGlobalConfig(); got != before {
		t.Fatal("the no-change pass edited bytes")
	}
	flex, discovery := h.runner.counts()
	if flex != 0 || discovery != 0 {
		t.Fatalf("no-change pass ran flex=%d discovery=%d, want 0/0", flex, discovery)
	}
	if len(h.recA.hits()) != 0 || len(h.recB.hits()) != 0 {
		t.Fatalf("no-change pass sent requests: a=%v b=%v", h.recA.hits(), h.recB.hits())
	}
	if out.Reload != nil {
		t.Fatalf("no-change pass folded a reload summary: %+v", out.Reload)
	}
	if out.Problem {
		t.Fatal("a no-change pass must not set Problem")
	}
}

// TestReloadIntegrationManualToggle witnesses the manual form end to end:
// `routing disable` and `routing enable` on the fixture each commit their
// edit and each trigger exactly one reload pass with its own flex run and one
// authenticated request per discovered session.
func TestReloadIntegrationManualToggle(t *testing.T) {
	h := newReloadIntegrationHarness(t, "gp")
	f := h.fixture
	coord := h.coordinator()

	dis := coord.Disable(context.Background(), "gp")
	if !dis.Accepted || dis.Error != nil {
		t.Fatalf("disable out=%+v err=%v", dis, dis.Error)
	}
	afterDisable := f.readGlobalConfig()
	if got := strings.Count(afterDisable, "    enabled: false\n"); got != 1 {
		t.Fatalf("disable committed %d provider edits, want 1:\n%s", got, afterDisable)
	}
	flex, discovery := h.runner.counts()
	if flex != 1 || discovery != 1 {
		t.Fatalf("disable pass ran flex=%d discovery=%d, want 1/1", flex, discovery)
	}
	if got := h.recA.hits(); len(got) != 1 || got[0] != "Bearer tok-a" {
		t.Fatalf("disable pass session-a requests = %v", got)
	}
	if got := h.recB.hits(); len(got) != 1 || got[0] != "Bearer tok-b" {
		t.Fatalf("disable pass session-b requests = %v", got)
	}
	if dis.Reload == nil || dis.Reload.Discovered != 2 || dis.Reload.HasFailures() {
		t.Fatalf("disable reload summary = %+v", dis.Reload)
	}

	ena := coord.Enable(context.Background(), "gp")
	if !ena.Accepted || ena.Error != nil {
		t.Fatalf("enable out=%+v err=%v", ena, ena.Error)
	}
	afterEnable := f.readGlobalConfig()
	if got := strings.Count(afterEnable, "    enabled: false\n"); got != 0 {
		t.Fatalf("enable did not restore the baseline (%d disables remain):\n%s", got, afterEnable)
	}
	flex, discovery = h.runner.counts()
	if flex != 2 || discovery != 2 {
		t.Fatalf("two toggle passes ran flex=%d discovery=%d, want 2/2", flex, discovery)
	}
	if got := h.recA.hits(); len(got) != 2 {
		t.Fatalf("session-a requests after both toggles = %v, want one per pass", got)
	}
	if got := h.recB.hits(); len(got) != 2 {
		t.Fatalf("session-b requests after both toggles = %v, want one per pass", got)
	}
	if ena.Reload == nil || ena.Reload.Discovered != 2 || ena.Reload.HasFailures() {
		t.Fatalf("enable reload summary = %+v", ena.Reload)
	}
}
