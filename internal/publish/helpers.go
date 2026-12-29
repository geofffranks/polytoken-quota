package publish

import (
	"fmt"
	"io/fs"
	"path/filepath"
)

// sha256OfFile computes the SHA-256 digest of the file at path.
func sha256OfFile(fs DurableFS, path string) ([32]byte, error) {
	if fs == nil {
		fs = OSFS{}
	}
	data, err := fs.ReadFile(path)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256Bytes(data), nil
}

// fileMode reports the permission bits of the file at path, or 0600 on error.
func fileMode(fs DurableFS, path string) fs.FileMode {
	info, err := fs.Stat(path)
	if err != nil {
		return 0o600
	}
	return info.Mode().Perm()
}

// ensureNoSymlink rejects path if it (or any parent up to root) is a symlink,
// defending against TOCTOU path escape immediately before a live-file write. It
// returns an error if path is a symlink or escapes root after lexical cleanup.
func ensureNoSymlink(root, path string) error {
	cleanRoot, err := filepathAbs(root)
	if err != nil {
		return err
	}
	cleanPath, err := filepathAbs(path)
	if err != nil {
		return err
	}
	if !isWithin(cleanRoot, cleanPath) {
		// The trusted root may reach the managed tree through a symlinked
		// prefix (e.g. /var → /private/var on macOS) while live paths are
		// built from the fully canonicalized target root. Canonicalize the
		// root — never the untrusted path — and retry before rejecting.
		resolved, rerr := filepath.EvalSymlinks(cleanRoot)
		if rerr != nil || !isWithin(resolved, cleanPath) {
			return ErrPathEscape
		}
		cleanRoot = resolved
	}
	return walkNoSymlink(cleanRoot, cleanPath)
}

// errStep wraps a filesystem error with the durable-step name for diagnosis.
func errStep(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("publish: %s: %w", step, err)
}
