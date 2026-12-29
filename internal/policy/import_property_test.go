package policy

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/geofffranks/polytoken-quota/internal/state"
	"pgregory.net/rapid"
)

// These properties exercise the in-memory Import proposal contract. Import uses
// a SourceReader and never writes desired.yaml; publication is a separate Writer.
func TestImportPropertyRoundTripsSyntheticSources(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		model := fmt.Sprintf("codex/model-%d", rapid.IntRange(0, 999).Draw(t, "model"))
		suffix := rapid.SampledFrom([]string{"", "(low)", "(medium)", "(high)"}).Draw(t, "suffix")
		global := SourceSet{ID: "global", Root: "/synthetic/global", Global: true, Config: SourceConfig{Providers: []SourceMapping{{ID: "codex", Models: map[string]ModelBaseline{model: {Enabled: true}}}}, Full: Chain{model + suffix}, Mini: Chain{model + "(mini)"}}, Definitions: []SourceDefinition{{Path: "agents/global.md", Model: model + suffix, FallbackModels: []string{model + "(fallback)"}}}}
		d, report, err := Import(context.Background(), staticReader{global: global}, normalState(), false)
		if err != nil {
			t.Fatalf("Import valid synthetic sources: %v", err)
		}
		if len(report.Drift) != 0 || len(report.Uncovered) != 0 {
			t.Fatalf("valid sources reported issues: %+v", report)
		}
		if d.Global.Full[0] != model+suffix || len(d.Global.Definitions) != 0 || len(d.Projects) != 0 {
			t.Fatalf("unexpected global proposal: %+v", d)
		}
		encoded, err := marshalDesired(d)
		if err != nil {
			t.Fatalf("marshal proposal: %v", err)
		}
		loaded, err := loadBytes(encoded)
		if err != nil {
			t.Fatalf("load proposal: %v\n%s", err, encoded)
		}
		if q := loaded.Providers["codex"].Quota; q == nil || q.Adapter != "codex" || q.FreshnessTTL != DefaultQuotaFreshness {
			t.Fatalf("implicit quota not resolved: %+v", q)
		}
		mapping := loaded.Providers["codex"]
		mapping.Quota = nil
		loaded.Providers["codex"] = mapping
		if !reflect.DeepEqual(loaded, d) {
			t.Fatalf("marshal/load changed proposal semantics")
		}
	})
}
func TestImportPropertyGuardRejectionReturnsNoProposal(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		model := fmt.Sprintf("codex/model-%d", rapid.IntRange(0, 999).Draw(t, "model"))
		suffix := rapid.SampledFrom([]string{"", "(low)", "(medium)", "(high)"}).Draw(t, "suffix")
		global := SourceSet{ID: "global", Root: "/synthetic/global", Global: true, Config: SourceConfig{Providers: []SourceMapping{{ID: "codex", Models: map[string]ModelBaseline{model: {Enabled: true}}}}}, Definitions: []SourceDefinition{{Path: "agent.md", Model: model + suffix}}}
		cases := []struct {
			name   string
			reader staticReader
			state  state.State
		}{{name: "degraded", reader: staticReader{global: global}, state: fixtureState(true)}, {name: "off-graph", reader: staticReader{global: SourceSet{ID: global.ID, Root: global.Root, Global: global.Global, Config: SourceConfig{Providers: global.Config.Providers, Full: Chain{"unmapped/model"}}}}, state: normalState()}}
		for _, tc := range cases {
			got, report, err := Import(context.Background(), tc.reader, tc.state, false)
			if err == nil {
				t.Fatalf("%s Import unexpectedly succeeded", tc.name)
			}
			if !reflect.DeepEqual(got, Desired{}) {
				t.Fatalf("%s rejection returned proposal: %#v", tc.name, got)
			}
			if tc.name == "off-graph" && len(report.Drift) == 0 {
				t.Fatalf("off-graph rejection omitted drift: %+v", report)
			}
		}
	})
}
