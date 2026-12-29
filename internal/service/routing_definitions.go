package service

import "github.com/geofffranks/polytoken-quota/internal/policy"

// RoutingDefinition is service-ready route metadata.
type RoutingDefinition struct {
	TargetID   string       `json:"target_id"`
	Name       string       `json:"name"`
	SourcePath string       `json:"source_path,omitempty"`
	Desired    policy.Chain `json:"desired"`
}

const coreRoutingSource = "config.yaml"

type coreRoute struct {
	name  string
	chain policy.Chain
}

func coreRoutes(target policy.Target) []coreRoute {
	return []coreRoute{
		{name: "full", chain: target.Full},
		{name: "mini", chain: target.Mini},
		{name: "nano", chain: target.Nano},
		{name: "classifier", chain: target.Classifier},
	}
}

// RoutingDefinitionMetadata returns the global config's core route metadata.
func RoutingDefinitionMetadata(targets []RegisteredTarget) ([]RoutingDefinition, error) {
	var routes []RoutingDefinition
	for _, registered := range targets {
		if !registered.Policy.Global {
			continue
		}
		for _, core := range coreRoutes(registered.Policy) {
			if len(core.chain) == 0 {
				continue
			}
			routes = append(routes, RoutingDefinition{
				TargetID:   registered.Policy.ID,
				Name:       core.name,
				SourcePath: coreRoutingSource,
				Desired:    append(policy.Chain(nil), core.chain...),
			})
		}
	}
	return routes, nil
}
