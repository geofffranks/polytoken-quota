// Package publish atomically publishes a validated global configuration and its state.
package publish

import (
	"io/fs"
	"os"

	"github.com/geofffranks/polytoken-quota/internal/state"
)

// Replacement describes the validated global configuration replacement.
type Replacement struct {
	LivePath string
	TempPath string
	OldHash  [32]byte
	NewHash  [32]byte
	Mode     fs.FileMode
}

// Transaction contains the prior and intended state and at most one replacement.
type Transaction struct {
	Prior       state.State
	Next        state.State
	TargetID    string
	ManagedRoot string
	Replacement *Replacement
}

// DurableFS provides the filesystem operations used by publication.
type DurableFS interface {
	MkdirAll(path string, perm os.FileMode) error
	Stat(path string) (fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	WriteFile(name string, data []byte, perm os.FileMode) error
	CreateTemp(dir, pattern string) (*os.File, error)
	Open(name string) (*os.File, error)
	Fsync(f *os.File) error
	Rename(oldpath, newpath string) error
	SyncDir(dir string) error
	RemoveAll(path string) error
}
