package service

import (
	"sort"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

type RouteProjection struct {
	TargetID   string   `json:"target_id"`
	Name       string   `json:"name"`
	SourcePath string   `json:"source_path,omitempty"`
	Desired    []string `json:"desired,omitempty"`
	Effective  []string `json:"effective"`
}

type RoutingReport struct {
	AsOf           time.Time         `json:"as_of"`
	RoutingEnabled bool              `json:"routing_enabled"`
	Routes         []RouteProjection `json:"routes,omitempty"`
	Errors         []DiagnosticError `json:"errors,omitempty"`
	Partial        bool              `json:"partial"`
	Error          string            `json:"error,omitempty"`
}

type ExplainRankProjection struct {
	MappingID   string `json:"mapping_id"`
	Rank        int    `json:"rank"`
	OffPeak     bool   `json:"off_peak"`
	Eligible    bool   `json:"eligible"`
	Status      string `json:"status"`
	Explanation string `json:"explanation"`
}

type ExplainRouteProjection struct {
	Name      string `json:"name"`
	Desired   string `json:"desired"`
	Effective string `json:"effective"`
}

type RoutingExplainReport struct {
	AsOf           time.Time                `json:"as_of"`
	RoutingEnabled bool                     `json:"routing_enabled"`
	Ranks          []ExplainRankProjection  `json:"ranks,omitempty"`
	Routes         []ExplainRouteProjection `json:"routes,omitempty"`
	PendingTargets []string                 `json:"pending_targets"`
	Errors         []DiagnosticError        `json:"errors,omitempty"`
	Partial        bool                     `json:"partial"`
	Error          string                   `json:"error,omitempty"`
}

func projectRoutes(desired policy.Desired, observed state.State, targets []RegisteredTarget, ranks reconcile.RankLookup) ([]RouteProjection, []DiagnosticError) {
	orderedTargets := append([]RegisteredTarget(nil), targets...)
	sort.SliceStable(orderedTargets, func(i, j int) bool {
		if orderedTargets[i].Policy.Global != orderedTargets[j].Policy.Global {
			return orderedTargets[i].Policy.Global
		}
		return orderedTargets[i].Policy.ID < orderedTargets[j].Policy.ID
	})
	var routes []RouteProjection
	var routeErrors []DiagnosticError
	for _, registered := range orderedTargets {
		if !registered.Policy.Global {
			continue
		}
		for _, core := range coreRoutes(registered.Policy) {
			if len(core.chain) == 0 {
				continue
			}
			route, projectionError := projectRoute(desired, observed, ranks, registered.Policy.ID, core.name, coreRoutingSource, core.chain)
			routes = append(routes, route)
			if projectionError != nil {
				routeErrors = append(routeErrors, *projectionError)
			}
		}
	}
	return routes, routeErrors
}

func projectRoute(desired policy.Desired, observed state.State, ranks reconcile.RankLookup, targetID, name, sourcePath string, chain policy.Chain) (RouteProjection, *DiagnosticError) {
	route := RouteProjection{TargetID: targetID, Name: name, SourcePath: sourcePath, Desired: append([]string(nil), chain...)}
	effective, err := reconcile.EffectiveOrder(desired, observed, chain, ranks)
	if err == nil {
		route.Effective = append([]string(nil), effective...)
		return route, nil
	}
	return route, &DiagnosticError{Scope: ErrorScopeRoute, TargetID: targetID, SourcePath: sourcePath, Summary: "route projection unavailable"}
}

func cloneRoutes(in []RouteProjection, includeDesired bool) []RouteProjection {
	out := make([]RouteProjection, len(in))
	for i := range in {
		out[i] = in[i]
		if includeDesired {
			out[i].Desired = append([]string(nil), in[i].Desired...)
		} else {
			out[i].Desired = nil
		}
		out[i].Effective = append([]string(nil), in[i].Effective...)
	}
	return out
}
