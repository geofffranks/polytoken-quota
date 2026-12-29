// Package target canonicalizes the global Polytoken configuration root.
package target

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/geofffranks/polytoken-quota/internal/policy"
)

// Resolved identifies the canonical global configuration root.
type Resolved struct {
	ID            string
	CanonicalRoot string
	Global        bool
}

// Resolve canonicalizes the global target root.
func Resolve(in policy.Target) (Resolved, error) {
	if !in.Global {
		return Resolved{}, fmt.Errorf("target: project targets are no longer supported")
	}
	if len(in.Definitions) != 0 {
		return Resolved{}, fmt.Errorf("target: definitions are no longer supported")
	}
	if in.Root == "" {
		return Resolved{}, fmt.Errorf("target: empty root")
	}
	root, err := filepath.Abs(filepath.Clean(in.Root))
	if err != nil {
		return Resolved{}, fmt.Errorf("target: canonicalize root failed")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return Resolved{}, fmt.Errorf("target global: resolve root failed")
	}
	if _, err := os.Stat(root); err != nil {
		return Resolved{}, fmt.Errorf("target: stat root failed")
	}
	return Resolved{ID: in.ID, CanonicalRoot: root, Global: true}, nil
}
