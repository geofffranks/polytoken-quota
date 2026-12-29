package publish

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

type countingWriteFS struct {
	OSFS
	writes int
}

func (fs *countingWriteFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	fs.writes++
	return fs.OSFS.WriteFile(name, data, perm)
}

func TestTempWriteFaultPrecedesOnlyWrite(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "config.yaml")
	staged := filepath.Join(t.TempDir(), "candidate")
	old, next := []byte("old"), []byte("new")
	if err := os.WriteFile(live, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, next, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{true, false} {
		fs := &countingWriteFS{}
		p := Publisher{FS: fs, State: state.Store{Path: filepath.Join(t.TempDir(), "state.json")}, Fault: func(step string) error {
			if fail && step == stepTempWrite {
				return ErrInjected
			}
			return nil
		}}
		_, err := p.ApplyUnderLock(context.Background(), Transaction{
			Next: state.State{Revision: 1}, TargetID: "global", ManagedRoot: root,
			Replacement: &Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(next), Mode: 0o600},
		})
		if fail {
			if !errors.Is(err, ErrInjected) || fs.writes != 0 {
				t.Fatalf("fault: err=%v writes=%d", err, fs.writes)
			}
		} else if err != nil || fs.writes != 1 {
			t.Fatalf("success: err=%v writes=%d", err, fs.writes)
		}
	}
}

func TestPublishFaultBoundaries(t *testing.T) {
	for _, step := range []string{stepTempWrite, stepTempFsync, stepRename, stepDirFsync, stepStatePublish} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "config.yaml")
			staged := filepath.Join(t.TempDir(), "candidate")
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
			next := prior
			next.Revision = 2
			next.ProviderOwnership = map[string]state.ProviderOwnership{"example": {Owned: true}}
			tx := Transaction{Prior: prior, Next: next, TargetID: "global", ManagedRoot: root, Replacement: &Replacement{LivePath: live, TempPath: staged, OldHash: sha256Bytes(old), NewHash: sha256Bytes(nextBytes), Mode: 0o640}}
			p := Publisher{State: store, Fault: func(s string) error {
				if s == step {
					return ErrInjected
				}
				return nil
			}}
			got, err := p.ApplyUnderLock(context.Background(), tx)
			if !errors.Is(err, ErrInjected) {
				t.Fatalf("error = %v", err)
			}
			saved, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			wantClaim := step == stepRename || step == stepDirFsync || step == stepStatePublish
			if got.ProviderOwnership["example"].Owned != wantClaim || saved.ProviderOwnership["example"].Owned != wantClaim {
				t.Fatalf("returned=%+v saved=%+v", got.ProviderOwnership, saved.ProviderOwnership)
			}
			contents, err := os.ReadFile(live)
			if err != nil {
				t.Fatal(err)
			}
			want := old
			if step == stepDirFsync || step == stepStatePublish {
				want = nextBytes
			}
			if string(contents) != string(want) {
				t.Fatalf("live = %q", contents)
			}
			temps, err := filepath.Glob(filepath.Join(root, ".quota-publish-*"))
			if err != nil || len(temps) != 0 {
				t.Fatalf("temps=%v err=%v", temps, err)
			}
		})
	}
}

func TestApplyRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "config.yaml")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, live); err != nil {
		t.Fatal(err)
	}
	p := Publisher{}
	_, err := p.ApplyUnderLock(context.Background(), Transaction{Next: state.State{Revision: 1}, TargetID: "global", ManagedRoot: root, Replacement: &Replacement{LivePath: live}})
	if !errors.Is(err, ErrPathEscape) {
		t.Fatalf("error = %v", err)
	}
}

func TestLockSerializationAndCancellation(t *testing.T) {
	locker := newFileLock(filepath.Join(t.TempDir(), "lock"))
	unlock, err := locker.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := locker.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	unlock, err = locker.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
}
