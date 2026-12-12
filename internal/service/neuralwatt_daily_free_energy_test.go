package service

import (
	"testing"
	"time"

	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/quota"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

func TestDailyFreeEnergyEligibilityRequiresLabelsAndExplicitPositiveKeyRemainder(t *testing.T) {
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	mapping := policy.Mapping{Quota: &policy.QuotaConfig{Adapter: "neuralwatt", FreshnessTTL: time.Hour}}
	keyUsed, keyLimit := 10.0, 10.0
	daily := &quota.DailyFreeEnergy{Included: 0.15, Used: 0.0421, Remaining: 0.1079, ResetAt: now.Add(time.Hour), ModelLabels: []string{"DeepSeek-V4.1-Flash"}}
	snapshot := quota.QuotaSnapshot{MappingID: "neuralwatt", CheckedAt: now, Status: quota.SourceFresh, Windows: []quota.QuotaWindow{{Name: "key_allowance", Used: &keyUsed, Limit: &keyLimit}}, DailyFreeEnergy: daily}
	if dailyFreeEnergyEligible("neuralwatt", mapping, state.ProviderState{QuotaSnapshot: &snapshot}, now) {
		t.Fatal("explicit zero key allowance remained eligible because spend rounding derived a positive remainder")
	}
	keyUsed = 9.999
	if dailyFreeEnergyEligible("neuralwatt", mapping, state.ProviderState{QuotaSnapshot: &snapshot}, now) {
		t.Fatal("daily promo must not bypass the reserve on a positive key allowance")
	}
	snapshot.Windows = nil
	daily.ModelLabels = nil
	if dailyFreeEnergyEligible("neuralwatt", mapping, state.ProviderState{QuotaSnapshot: &snapshot}, now) {
		t.Fatal("daily promo with no covered model labels must not override the gate")
	}
}

func TestNeuralwattDailyFreeEnergyPersistsAndProjectsSeparately(t *testing.T) {
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	ordinaryReset := now.Add(30 * 24 * time.Hour)
	dailyReset := now.Add(12 * time.Hour)
	used, limit := 25.0, 100.0
	snap := quota.QuotaSnapshot{
		MappingID: "neuralwatt", CheckedAt: now, Availability: quota.QuotaAvailable, Status: quota.SourceFresh,
		Windows: []quota.QuotaWindow{{Name: "subscription_kwh", Used: &used, Limit: &limit, ResetAt: &ordinaryReset}},
		DailyFreeEnergy: &quota.DailyFreeEnergy{
			Included: 0.15, Used: 0.0421, Remaining: 0.1079, ResetAt: dailyReset,
			ModelLabels: []string{"DeepSeek-V4.1-Flash"},
		},
	}
	store := state.Store{Path: t.TempDir() + "/state.json"}
	if err := store.Save(state.State{Schema: state.CurrentSchema, Providers: map[string]state.ProviderState{
		"neuralwatt": {QuotaSnapshot: &snap},
	}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	persisted := loaded.Providers["neuralwatt"].QuotaSnapshot
	if persisted == nil || persisted.DailyFreeEnergy == nil || persisted.DailyFreeEnergy.Used != 0.0421 ||
		!persisted.DailyFreeEnergy.ResetAt.Equal(dailyReset) || persisted.DailyFreeEnergy.ModelLabels[0] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("daily free energy did not persist: %+v", persisted)
	}
	desired := policy.Desired{Providers: map[policy.MappingID]policy.Mapping{
		"neuralwatt": {Quota: &policy.QuotaConfig{Adapter: "neuralwatt", FreshnessTTL: time.Hour}},
	}}
	projected, errs := projectProviders(desired, loaded, now)
	if len(errs) != 0 || len(projected) != 1 || projected[0].DailyFreeEnergy == nil {
		t.Fatalf("projection=%+v errors=%v", projected, errs)
	}
	p := projected[0]
	if len(p.Windows) != 1 || p.Windows[0].Name != "subscription_kwh" || p.NextResetAt == nil || !p.NextResetAt.Equal(ordinaryReset) {
		t.Fatalf("daily promo changed ordinary quota windows/reset: %+v", p)
	}
	if p.DailyFreeEnergy.Used != 0.0421 || p.DailyFreeEnergy.Remaining != 0.1079 || len(p.DailyFreeEnergy.ModelLabels) != 1 {
		t.Fatalf("daily report=%+v", p.DailyFreeEnergy)
	}
	stale, errs := projectProviders(desired, loaded, dailyReset)
	if len(errs) != 0 || stale[0].DailyFreeEnergy != nil {
		t.Fatalf("expired daily report should be omitted at reset: %+v errors=%v", stale, errs)
	}

	// A failed refresh (including a missing/malformed API key) updates only the
	// attempt; the last successful daily observation remains durable.
	failed := quota.QuotaSnapshot{MappingID: "neuralwatt", Status: quota.SourceFailed, Error: "neuralwatt: could not resolve NEURALWATT_API_KEY"}
	next := applyQuotaObservations(loaded, desired, map[string]quota.QuotaSnapshot{"neuralwatt": failed})
	if got := next.Providers["neuralwatt"].QuotaSnapshot; got == nil || got.DailyFreeEnergy == nil || got.DailyFreeEnergy.Used != 0.0421 {
		t.Fatalf("failed refresh replaced last-good daily observation: %+v", got)
	}
	if got := next.Providers["neuralwatt"].QuotaAttempt; got == nil || got.Status != quota.SourceFailed {
		t.Fatalf("failed refresh attempt not recorded: %+v", got)
	}
}
