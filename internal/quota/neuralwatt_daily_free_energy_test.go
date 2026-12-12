package quota

import (
	"context"
	"net/http"
	"testing"
	"time"
)

const dailyFreeEnergyBody = `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.0421,"kwh_remaining":0.1079,"reset_at":"2026-08-16T00:00:00Z","model_labels":["DeepSeek-V4.1-Flash"]}`

func TestNeuralwattDailyFreeEnergyParsedSeparately(t *testing.T) {
	body := `{"snapshot_at":"2026-08-15T12:00:00Z","balance":{"credits_remaining_usd":50,"total_credits_usd":100},` + dailyFreeEnergyBody + `}`
	src, _ := neuralwattTestSource(t, body, http.StatusOK, true)
	snap, err := src.Fetch(context.Background())
	if err != nil || snap.Status != SourceFresh || len(snap.Windows) != 1 || snap.Windows[0].Name != "balance_usd" {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
	daily := snap.DailyFreeEnergy
	if daily == nil || daily.Included != 0.15 || daily.Used != 0.0421 || daily.Remaining != 0.1079 ||
		!daily.ResetAt.Equal(time.Date(2026, 8, 16, 0, 0, 0, 0, time.UTC)) || len(daily.ModelLabels) != 1 || daily.ModelLabels[0] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("daily energy=%+v", daily)
	}
	if snap.Class() != ClassNormal {
		t.Fatalf("daily promo altered ordinary quota class: %s", snap.Class())
	}
	remaining := snap.EffectiveRemaining()
	if remaining == nil || *remaining != 0.5 {
		t.Fatalf("ordinary quota remaining was changed by promo data: %v", remaining)
	}
}

func TestNeuralwattDailyFreeEnergyAlongsideKeyRestriction(t *testing.T) {
	body := `{"snapshot_at":"2026-08-15T12:00:00Z","balance":{"credits_remaining_usd":50,"total_credits_usd":100},` +
		`"key":{"allowance":{"limit_usd":20,"spent_usd":20,"remaining_usd":0,"blocked":false}},` + dailyFreeEnergyBody + `}`
	src, _ := neuralwattTestSource(t, body, http.StatusOK, true)
	snap, err := src.Fetch(context.Background())
	if err != nil || snap.Availability != QuotaUnavailable || snap.DailyFreeEnergy == nil || len(snap.Windows) != 1 || snap.Windows[0].Name != "key_allowance" {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
}

func TestNeuralwattDailyFreeEnergyOptionalAndInvalidCoverage(t *testing.T) {
	valid := `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.05,"kwh_remaining":0.10,"reset_at":"2026-08-16T00:00:00Z","model_labels":["DeepSeek-V4.1-Flash"]}`
	cases := map[string]struct {
		field string
		want  bool
	}{
		"missing":          {field: "", want: false},
		"null":             {field: `"daily_free_energy":null`, want: false},
		"empty object":     {field: `"daily_free_energy":{}`, want: false},
		"valid":            {field: valid, want: true},
		"missing included": {field: `"daily_free_energy":{"kwh_used":0,"kwh_remaining":0.15,"reset_at":"2026-08-16T00:00:00Z"}`, want: false},
		"null used":        {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":null,"kwh_remaining":0.15,"reset_at":"2026-08-16T00:00:00Z"}`, want: false},
		"inconsistent":     {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.1,"kwh_remaining":0.1,"reset_at":"2026-08-16T00:00:00Z"}`, want: false},
		"overused":         {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.2,"kwh_remaining":0,"reset_at":"2026-08-16T00:00:00Z"}`, want: true},
		"invalid reset":    {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.05,"kwh_remaining":0.10,"reset_at":"tomorrow"}`, want: false},
		"expired reset":    {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0.05,"kwh_remaining":0.10,"reset_at":"2026-08-15T12:00:00Z"}`, want: false},
		"unsafe label":     {field: `"daily_free_energy":{"kwh_included":0.15,"kwh_used":0,"kwh_remaining":0.15,"reset_at":"2026-08-16T00:00:00Z","model_labels":["bad\nlabel"]}`, want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body := `{"snapshot_at":"2026-08-15T12:00:00Z","balance":{"credits_remaining_usd":50,"total_credits_usd":100}`
			if tc.field != "" {
				body += "," + tc.field
			}
			body += `}`
			src, _ := neuralwattTestSource(t, body, http.StatusOK, true)
			snap, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch error: %v", err)
			}
			if (snap.DailyFreeEnergy != nil) != tc.want {
				t.Fatalf("daily=%+v status=%s", snap.DailyFreeEnergy, snap.Status)
			}
			if name != "missing" && name != "null" && name != "valid" && name != "overused" {
				if snap.Status != SourceFresh || snap.Availability != QuotaAvailable || snap.Class() != ClassNormal {
					t.Fatalf("malformed optional daily field altered main quota status/signal: %+v", snap)
				}
				remaining := snap.EffectiveRemaining()
				if remaining == nil || *remaining != 0.5 {
					t.Fatalf("malformed daily field altered main remaining: %v", remaining)
				}
			}
		})
	}
}

func TestNeuralwattKeyAllowanceExplicitZeroSurvivesRoundingTolerance(t *testing.T) {
	body := `{"snapshot_at":"2026-08-15T12:00:00Z","subscription":{"in_overage":false,"kwh_included":1,"kwh_used":0,"kwh_remaining":1},` +
		`"key":{"allowance":{"limit_usd":10,"spent_usd":9.999,"remaining_usd":0,"blocked":false}},` + dailyFreeEnergyBody + `}`
	src, _ := neuralwattTestSource(t, body, http.StatusOK, true)
	snap, err := src.Fetch(context.Background())
	if err != nil || snap.Status != SourceFresh || len(snap.Windows) != 1 || snap.Windows[0].Name != "key_allowance" {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
	if snap.Availability != QuotaUnavailable {
		t.Fatalf("reported key exhaustion must determine availability despite rounded spend: %+v", snap)
	}
}

func TestNeuralwattDailyFreeEnergyExactResetAndAsOfExpiry(t *testing.T) {
	const reset = "2026-08-16T00:00:00.123456789Z"
	body := `{"snapshot_at":"2026-08-15T12:00:00Z","balance":{"credits_remaining_usd":50,"total_credits_usd":100},"daily_free_energy":{"kwh_included":0.15,"kwh_used":0,"kwh_remaining":0.15,"reset_at":"` + reset + `","model_labels":[]}}`
	src, _ := neuralwattTestSource(t, body, http.StatusOK, true)
	snap, err := src.Fetch(context.Background())
	if err != nil || snap.DailyFreeEnergy == nil || snap.DailyFreeEnergy.ResetAt.Nanosecond() != 123456789 {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
	if snap.Class() != ClassNormal || !snap.CheckedAt.Equal(neuralwattTestNow) {
		t.Fatalf("promo reset altered ordinary quota snapshot: %+v", snap)
	}
}
