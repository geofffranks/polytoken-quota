package target

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/geofffranks/polytoken-quota/internal/policy"
)

func TestResolveGlobalCanonicalRoot(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(policy.Target{ID: "global", Root: link, Global: true})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.CanonicalRoot != want || got.ID != "global" || !got.Global {
		t.Fatalf("resolved = %+v", got)
	}
}

func TestResolveRejectsUnsupportedTargets(t *testing.T) {
	root := t.TempDir()
	for _, input := range []policy.Target{{Root: root}, {Root: root, Global: true, Definitions: []policy.Definition{{Path: "facets/a.md"}}}} {
		if _, err := Resolve(input); err == nil {
			t.Fatalf("accepted unsupported target: %+v", input)
		}
	}
}
