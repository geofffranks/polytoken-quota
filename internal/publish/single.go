package publish

import (
	"context"
	"fmt"
	"os"
	"reflect"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

// applySingle publishes one validated replacement and preserves ownership across failures.
func (p Publisher) applySingle(_ context.Context, tx Transaction) (state.State, error) {
	last := tx.Prior
	if err := p.validateTransaction(tx); err != nil {
		return last, err
	}
	if tx.Replacement == nil {
		if err := p.saveState(tx.Next); err != nil {
			return last, err
		}
		return tx.Next, nil
	}
	r := *tx.Replacement
	data, err := p.fs().ReadFile(r.TempPath)
	if err != nil {
		return last, err
	}
	if sha256Bytes(data) != r.NewHash {
		return last, fmt.Errorf("publish: staged file hash mismatch")
	}
	temp, err := p.fs().CreateTemp(parentDir(r.LivePath), ".quota-publish-*")
	if err != nil {
		return last, err
	}
	r.TempPath = temp.Name()
	if err := temp.Chmod(r.Mode.Perm()); err != nil {
		_ = temp.Close()
		_ = p.fs().RemoveAll(r.TempPath)
		return last, err
	}
	if err := temp.Close(); err != nil {
		_ = p.fs().RemoveAll(r.TempPath)
		return last, err
	}
	defer func() { _ = p.fs().RemoveAll(r.TempPath) }()
	if err := p.prepareOne(p.managedRootFor(tx), &r, data); err != nil {
		return last, err
	}
	if r.OldHash == r.NewHash {
		if err := p.saveState(tx.Next); err != nil {
			return last, err
		}
		return tx.Next, nil
	}
	claims := cloneState(tx.Prior)
	if claims.ProviderOwnership == nil {
		claims.ProviderOwnership = map[string]state.ProviderOwnership{}
	}
	changed := false
	for id, claim := range tx.Next.ProviderOwnership {
		if prior, ok := claims.ProviderOwnership[id]; !ok || !reflect.DeepEqual(prior, claim) {
			claims.ProviderOwnership[id] = claim
			changed = true
		}
	}
	if changed {
		if err := p.saveState(claims); err != nil {
			return last, err
		}
		last = claims
	}
	current, err := sha256OfFile(p.fs(), r.LivePath)
	if os.IsNotExist(err) {
		current, err = [32]byte{}, nil
	}
	if err != nil || current != r.OldHash {
		if err == nil {
			err = fmt.Errorf("publish: live file %s changed since preparation", r.LivePath)
		}
		if changed {
			rollback := cloneState(claims)
			for id := range tx.Next.ProviderOwnership {
				if _, existed := tx.Prior.ProviderOwnership[id]; !existed {
					delete(rollback.ProviderOwnership, id)
				}
			}
			if saveErr := p.saveState(rollback); saveErr != nil {
				return last, fmt.Errorf("%w; restore ownership: %v", err, saveErr)
			}
			last = rollback
		}
		return last, err
	}
	if err := p.hook(stepRename); err != nil {
		return last, err
	}
	if err := p.fs().Rename(r.TempPath, r.LivePath); err != nil {
		return last, errStep(stepRename, err)
	}
	if err := p.hook(stepDirFsync); err != nil {
		return last, err
	}
	if err := p.fs().SyncDir(parentDir(r.LivePath)); err != nil {
		return last, errStep(stepDirFsync, err)
	}
	if err := p.hook(stepStatePublish); err != nil {
		return last, err
	}
	if err := p.saveState(tx.Next); err != nil {
		return last, err
	}
	return tx.Next, nil
}
