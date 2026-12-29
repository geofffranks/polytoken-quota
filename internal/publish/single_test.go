package publish

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

func TestSinglePublishModeNoopAndStaleClaim(t *testing.T) {
	for _, scenario := range []string{"mode", "noop", "stale", "other-path", "claim-save"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "config.yaml")
			staged := filepath.Join(t.TempDir(), "config.yaml")
			old := []byte("enabled: true\n")
			nextBytes := []byte("enabled: false\n")
			if scenario == "noop" {
				nextBytes = old
			}
			if err := os.WriteFile(live, old, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(staged, nextBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(live)
			if err != nil {
				t.Fatal(err)
			}
			store := state.Store{Path: filepath.Join(t.TempDir(), "state.json")}
			prior := state.State{Schema: 5, Revision: 1}
			if err := store.Save(prior); err != nil {
				t.Fatal(err)
			}
			next := prior
			next.Revision = 2
			next.ProviderOwnership = map[string]state.ProviderOwnership{"example": {Owned: true}}
			r := Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(nextBytes), Mode: 0o640}
			if scenario == "other-path" {
				r.LivePath = filepath.Join(root, "other.yaml")
			}
			p := Publisher{State: store}
			if scenario == "claim-save" {
				p.State.Fault = func() error { return ErrInjected }
			}
			if scenario == "stale" {
				p.Fault = func(step string) error {
					if step == stepStateFsync {
						return os.WriteFile(live, []byte("enabled: false\nother: edit\n"), 0o640)
					}
					return nil
				}
			}
			_, err = p.ApplyUnderLock(context.Background(), Transaction{Prior: prior, Next: next, TargetID: "global", ManagedRoot: root, Replacement: &r})
			if (scenario == "stale" || scenario == "other-path" || scenario == "claim-save") != (err != nil) {
				t.Fatalf("err=%v", err)
			}
			if scenario == "claim-save" {
				data, readErr := os.ReadFile(live)
				if readErr != nil || string(data) != string(old) {
					t.Fatalf("live=%q err=%v", data, readErr)
				}
				saved, loadErr := store.Load()
				if loadErr != nil || len(saved.ProviderOwnership) != 0 {
					t.Fatalf("saved=%+v err=%v", saved, loadErr)
				}
			}
			if scenario == "stale" {
				saved, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				if len(saved.ProviderOwnership) != 0 {
					t.Fatalf("claim survived: %+v", saved.ProviderOwnership)
				}
				data, err := os.ReadFile(live)
				if err != nil || string(data) != "enabled: false\nother: edit\n" {
					t.Fatalf("live=%q err=%v", data, err)
				}
			}
			if scenario == "mode" || scenario == "noop" {
				after, err := os.Stat(live)
				if err != nil {
					t.Fatal(err)
				}
				if after.Mode().Perm() != 0o640 {
					t.Fatalf("mode=%o", after.Mode().Perm())
				}
				if scenario == "noop" && !after.ModTime().Equal(before.ModTime()) {
					t.Fatal("no-op changed mtime")
				}
			}
		})
	}
}

func TestSinglePublishReadOnlyMode(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "config.yaml")
	staged := filepath.Join(t.TempDir(), "config.yaml")
	old, next := []byte("enabled: true\n"), []byte("enabled: false\n")
	if err := os.WriteFile(live, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, next, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Publisher{State: state.Store{Path: filepath.Join(t.TempDir(), "state.json")}}
	_, err := p.ApplyUnderLock(context.Background(), Transaction{
		Next: state.State{Revision: 1}, TargetID: "global", ManagedRoot: root,
		Replacement: &Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(next), Mode: 0o400},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(live)
	if err != nil || string(got) != string(next) {
		t.Fatalf("live=%q err=%v", got, err)
	}
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("mode=%o, want 400", info.Mode().Perm())
	}
}

func TestSinglePublishClaimBeforeRename(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "config.yaml")
	staged := filepath.Join(t.TempDir(), "config.yaml")
	old, nextBytes := []byte("enabled: true\n"), []byte("enabled: false\n")
	if err := os.WriteFile(live, old, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, nextBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	store := state.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	prior := state.State{Schema: 5, Revision: 1}
	if err := store.Save(prior); err != nil {
		t.Fatal(err)
	}
	claim := state.ProviderOwnership{Owned: true, BaselinePresent: true, BaselineValue: true, Axis: state.OwnershipAxisDisabled}
	next := prior
	next.Revision = 2
	next.ProviderOwnership = map[string]state.ProviderOwnership{"example": claim}
	tx := Transaction{Prior: prior, Next: next, TargetID: "global", ManagedRoot: root, Replacement: &Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(nextBytes), Mode: 0o640}}
	p := Publisher{State: store, Fault: func(step string) error {
		if step == stepRename {
			return ErrInjected
		}
		return nil
	}}
	got, err := p.applySingle(context.Background(), tx)
	if err == nil || got.ProviderOwnership["example"] != claim {
		t.Fatalf("state=%+v err=%v", got, err)
	}
	saved, err := store.Load()
	if err != nil || saved.ProviderOwnership["example"] != claim {
		t.Fatalf("saved=%+v err=%v", saved, err)
	}
	bytes, err := os.ReadFile(live)
	if err != nil || string(bytes) != string(old) {
		t.Fatalf("live=%q err=%v", bytes, err)
	}
}
