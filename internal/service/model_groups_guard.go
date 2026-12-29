package service

// The legacy modelgroups guard leaves tier defaults operator-owned when the
// global config defines modelgroups, because Polytoken rejects their combination.
// Provider-only reconciliation never writes tier defaults and skips this guard.

import (
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// layerConfigFile names the per-layer Polytoken config document the detection
// reads; it matches the staging layer reader's root config.yaml.
const layerConfigFile = "config.yaml"

// applyModelGroupsGuard stamps the global target when its config has modelgroups.
func applyModelGroupsGuard(targets []RegisteredTarget) {
	if len(targets) > 0 && detectModelGroups(targets) {
		targets[0].Policy.UsesModelGroups = true
	}
}

// detectModelGroups leaves unreadable or invalid input to staging and validation.
func detectModelGroups(targets []RegisteredTarget) bool {
	if len(targets) == 0 {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(targets[0].Resolved.CanonicalRoot, layerConfigFile))
	return err == nil && hasTopLevelModelGroups(raw)
}

// hasTopLevelModelGroups reports whether the document's top-level mapping
// carries a modelgroups key. Anything unparseable reads as no.
func hasTopLevelModelGroups(raw []byte) bool {
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false
	}
	_, ok := doc["modelgroups"]
	return ok
}
