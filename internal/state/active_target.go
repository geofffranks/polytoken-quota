package state

// ActiveTarget reports whether an observed target remains relevant to the
// global configuration or to a synthetic resolution failure.
func ActiveTarget(id, globalID string) bool {
	if globalID == "" {
		globalID = "global"
	}
	return id == globalID || id == "quota-reconcile" || id == "manual-resolution"
}
