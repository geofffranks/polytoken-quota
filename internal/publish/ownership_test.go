package publish

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

func TestMixedOwnershipClaimsRemainUntilReplacement(t *testing.T) {
	for _, step := range []string{stepRename, stepStatePublish, ""} {
		t.Run("fault="+step, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "config.yaml")
			staged := filepath.Join(t.TempDir(), "candidate")
			old, nextBytes := []byte("old"), []byte("new")
			if err := os.WriteFile(live, old, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(staged, nextBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			store := state.Store{Path: filepath.Join(t.TempDir(), "state.json")}
			claim := state.ProviderOwnership{Owned: true}
			prior := state.State{Schema: 5, Revision: 1, ProviderOwnership: map[string]state.ProviderOwnership{"release": claim}}
			if err := store.Save(prior); err != nil {
				t.Fatal(err)
			}
			next := prior
			next.Revision = 2
			next.ProviderOwnership = map[string]state.ProviderOwnership{"add": claim}
			p := Publisher{State: store, Fault: func(s string) error {
				if s == step {
					return ErrInjected
				}
				return nil
			}}
			tx := Transaction{Prior: prior, Next: next, TargetID: "global", ManagedRoot: root, Replacement: &Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(nextBytes), Mode: 0o600}}
			got, err := p.ApplyUnderLock(context.Background(), tx)
			if (err != nil) != (step != "") {
				t.Fatalf("error=%v", err)
			}
			saved, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !got.ProviderOwnership["add"].Owned || !saved.ProviderOwnership["add"].Owned {
				t.Fatal("new claim missing")
			}
			wantRelease := step != ""
			if got.ProviderOwnership["release"].Owned != wantRelease || saved.ProviderOwnership["release"].Owned != wantRelease {
				t.Fatalf("returned=%+v saved=%+v", got.ProviderOwnership, saved.ProviderOwnership)
			}
		})
	}
}
