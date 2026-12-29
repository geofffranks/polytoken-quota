package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

// Publisher applies a validated replacement under an advisory lock.
type Publisher struct {
	Locker      Locker
	State       state.Store
	FS          DurableFS
	ManagedRoot string
	Fault       FaultHook
}

func (p Publisher) fs() DurableFS {
	if p.FS != nil {
		return p.FS
	}
	return OSFS{}
}

func (p Publisher) hook(step string) error {
	if p.Fault == nil {
		return nil
	}
	return p.Fault(step)
}

func (p Publisher) saveState(s state.State) error {
	st := p.State
	originalFault := st.Fault
	st.Fault = func() error {
		if originalFault != nil {
			if err := originalFault(); err != nil {
				return err
			}
		}
		return p.hook(stepStateFsync)
	}
	return st.Save(s)
}

func (p Publisher) Apply(ctx context.Context, tx Transaction) (state.State, error) {
	if p.Locker == nil {
		return tx.Prior, errors.New("publish: no locker configured")
	}
	unlock, err := p.Locker.Lock(ctx)
	if err != nil {
		return tx.Prior, err
	}
	defer func() { _ = unlock() }()
	return p.ApplyUnderLock(ctx, tx)
}

func (p Publisher) ApplyUnderLock(ctx context.Context, tx Transaction) (state.State, error) {
	return p.applySingle(ctx, tx)
}

func (p Publisher) validateTransaction(tx Transaction) error {
	if tx.TargetID == "" {
		return errors.New("publish: empty target id")
	}
	if tx.Next.Revision == 0 {
		return errors.New("publish: next state has zero revision")
	}
	root := p.managedRootFor(tx)
	if r := tx.Replacement; r != nil {
		if r.LivePath == "" {
			return errors.New("publish: replacement empty live path")
		}
		if root == "" || filepath.Clean(r.LivePath) != filepath.Join(filepath.Clean(root), "config.yaml") {
			return fmt.Errorf("publish: replacement must be the global config.yaml")
		}
		if root != "" {
			if err := ensureNoSymlink(root, r.LivePath); err != nil {
				return fmt.Errorf("publish: live path %s: %w", r.LivePath, err)
			}
		}
	}
	return nil
}

func (p Publisher) managedRootFor(tx Transaction) string {
	if tx.ManagedRoot != "" {
		return tx.ManagedRoot
	}
	return p.ManagedRoot
}

func (p Publisher) prepareOne(root string, r *Replacement, data []byte) error {
	fs := p.fs()
	if r.TempPath == "" {
		return fmt.Errorf("publish: replacement %s has no temp path", r.LivePath)
	}
	if root != "" {
		if err := ensureNoSymlink(root, r.LivePath); err != nil {
			return err
		}
	}
	current, err := sha256OfFile(fs, r.LivePath)
	if err != nil && !os.IsNotExist(err) {
		return errStep(stepTempWrite, err)
	}
	if os.IsNotExist(err) {
		current = [32]byte{}
	}
	if current != r.OldHash {
		return fmt.Errorf("publish: live file %s changed since preparation", r.LivePath)
	}
	if err := p.hook(stepTempWrite); err != nil {
		return err
	}
	if err := fs.WriteFile(r.TempPath, data, r.Mode.Perm()); err != nil {
		return errStep(stepTempWrite, err)
	}
	return p.fsyncPath(r.TempPath, stepTempFsync, r.Mode.Perm())
}

func (p Publisher) fsyncPath(path, step string, mode os.FileMode) error {
	f, err := p.fs().Open(path)
	if err != nil {
		return errStep(step, err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return errStep(step, err)
	}
	if err := p.hook(step); err != nil {
		_ = f.Close()
		return err
	}
	if err := p.fs().Fsync(f); err != nil {
		_ = f.Close()
		return errStep(step, err)
	}
	return f.Close()
}

func cloneState(s state.State) state.State {
	out := s
	out.ProviderOwnership = state.CloneProviderOwnership(s.ProviderOwnership)
	return out
}
