package state

// State-compatibility tests for the retired notice-hook machinery (LAP-414):
// state files written by earlier versions carry the onChangeExecutedRevision
// and pendingProviderNotice keys and notice/hook event categories. The
// removed struct fields are ignored on unmarshal, and the legacy event
// categories remain valid to load — the code simply stops writing them.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRetiredNoticeKeysAndEventsLoadCleanly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	body := `{
	  "schema": 5,
	  "revision": 3,
	  "providers": {},
	  "targets": {},
	  "onChangeExecutedRevision": 2,
	  "pendingProviderNotice": {"Revision": 2, "Providers": [{"ID": "gp", "Enabled": false}]},
	  "eventHistory": {
	    "events": [
	      {"Sequence": 1, "Revision": 2, "Ordinal": 0, "At": "2026-12-01T12:00:00Z", "RecordedAt": "2026-12-01T12:00:00Z", "Category": "notice", "Action": "notice-publish", "Result": "failed"},
	      {"Sequence": 2, "Revision": 3, "Ordinal": 0, "At": "2026-12-01T12:01:00Z", "RecordedAt": "2026-12-01T12:01:00Z", "Category": "hook", "Action": "quota_reached", "Result": "changed"}
	    ]
	  }
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Store{Path: path}.Load()
	if err != nil {
		t.Fatalf("legacy state file must load cleanly: %v", err)
	}
	if st.Revision != 3 {
		t.Fatalf("revision = %d, want 3", st.Revision)
	}
	if len(st.EventHistory.Events) != 2 {
		t.Fatalf("events = %d, want 2 (legacy categories stay load-valid)", len(st.EventHistory.Events))
	}
	if st.EventHistory.Events[0].Category != EventNotice || st.EventHistory.Events[1].Category != EventHook {
		t.Fatalf("event categories = %q/%q", st.EventHistory.Events[0].Category, st.EventHistory.Events[1].Category)
	}
	// A re-save of the loaded state keeps the legacy events and must not
	// resurrect the removed keys.
	out := filepath.Join(dir, "out.json")
	if err := (Store{Path: out}).Save(st); err != nil {
		t.Fatalf("re-save failed: %v", err)
	}
	reloaded, err := Store{Path: out}.Load()
	if err != nil {
		t.Fatalf("reloaded state must load cleanly: %v", err)
	}
	if len(reloaded.EventHistory.Events) != 2 {
		t.Fatalf("reloaded events = %d, want 2", len(reloaded.EventHistory.Events))
	}
}
