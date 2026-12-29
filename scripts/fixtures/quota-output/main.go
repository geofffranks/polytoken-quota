// Command quota-output renders synthetic diagnostic reports through the CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/cli"
	"github.com/geofffranks/polytoken-quota/internal/doctor"
	"github.com/geofffranks/polytoken-quota/internal/service"
)

type diagnoser struct{ degraded bool }

func (d diagnoser) Status(context.Context, bool) service.MergedStatusReport {
	at := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	signal := 0.3
	p := service.MergedStatusProvider{Provider: "alpha", Status: service.StatusAvailable, Availability: "available", Freshness: "fresh", Eligible: true, Rank: 1, Signal: &signal, PollingStatus: "disabled", CheckedAt: at}
	r := service.MergedStatusReport{AsOf: at, LastChecked: at, Providers: []service.MergedStatusProvider{p}}
	if d.degraded {
		r.Providers[0].Status = service.StatusUnavailable
		r.Providers[0].Availability = "unavailable"
		r.Providers[0].Freshness = "stale"
		r.Problem = true
		r.PendingTargets = []string{"global"}
	}
	return r
}

func (d diagnoser) Doctor(context.Context, bool) doctor.Report {
	r := doctor.Report{AsOf: time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)}
	if d.degraded {
		r.Findings = []doctor.Finding{{Code: "quota-stale-snapshot", Message: "provider alpha snapshot is stale", Severity: doctor.Warning, TargetID: "alpha"}}
	}
	return r
}

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "healthy" && os.Args[1] != "degraded") || (os.Args[2] != "status" && os.Args[2] != "doctor") {
		fmt.Fprintln(os.Stderr, "usage: quota-output healthy|degraded status|doctor")
		os.Exit(64)
	}
	os.Exit(cli.Run(context.Background(), []string{os.Args[2], "--json"}, strings.NewReader(""), os.Stdout, os.Stderr, cli.Dependencies{Diagnoser: diagnoser{degraded: os.Args[1] == "degraded"}}))
}
