package policy

import (
	"strings"
	"testing"
)

func TestUnsupportedTargets(t *testing.T) {
	for _, mode := range []string{"legacy", "provider-only"} {
		base := "version: 1\nmode: " + mode + "\nproviders:\n  codex: {}\nglobal:\n  root: /tmp/polytoken\n"
		if mode == "legacy" {
			base = strings.Replace(base, "codex: {}", "codex: {models: [codex/example]}", 1)
		}
		for _, tc := range []struct{ name, input, field string }{
			{"projects", base + "projects:\n  - id: demo\n    root: /tmp/demo\n", "projects"},
			{"definitions", base + "  definitions: []\n", "global.definitions"},
			{"definitions-null", base + "  definitions: null\n", "global.definitions"},
			{"definitions-merge", base + "  <<: {definitions: [{path: agents/example.md, chain: [model]}]}\n", "global.definitions"},
			{"definitions-merge-null", base + "  <<: {definitions: null}\n", "global.definitions"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				_, err := Load(writeTemp(t, tc.input))
				if err == nil || !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "no longer supported") {
					t.Fatalf("error = %v, want unsupported %s", err, tc.field)
				}
			})
		}
		d, err := Load(writeTemp(t, base+"projects: []\noperational: {backup_count: 5}\n"))
		if err != nil {
			t.Fatalf("%s compatibility policy: %v", mode, err)
		}
		output, err := marshalDesired(d)
		if err != nil || strings.Contains(string(output), "backup_count") {
			t.Fatalf("%s serialized policy = %s, err = %v", mode, output, err)
		}
	}
}
