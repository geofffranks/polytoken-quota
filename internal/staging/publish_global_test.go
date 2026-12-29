package staging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/geofffranks/polytoken-quota/internal/reconcile"
)

func TestLegacyPublishPreservesUnrelatedGlobalBytes(t *testing.T) {
	original := []byte("# keep this comment\ncustom:  'unchanged'\ndefaults:\n  full: old/model # keep inline\n")
	value := "new/model"
	plan := reconcile.Plan{Edits: []reconcile.FieldEdit{{File: "config.yaml", Path: []string{"defaults", "full"}, Scalar: &value}}}
	dir := t.TempDir()
	if err := buildPublishDir(dir, Layer{Config: original}, plan); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := "# keep this comment\ncustom:  'unchanged'\ndefaults:\n  full: new/model # keep inline\n"
	if string(got) != want {
		t.Fatalf("publication changed unrelated bytes:\n got %q\nwant %q", got, want)
	}
}
