package server

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestSaveSnapshotWithForecastsComputesRegression(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	base := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
	reset := base.Add(5 * time.Hour)
	for i, used := range []float64{10, 11, 12} {
		snap := Snapshot{FetchedAt: base.Add(time.Duration(i) * 15 * time.Minute), Providers: []Provider{{ID: "codex", Name: "Codex", Windows: []Window{{ID: "codex.primary", Key: "primary", Title: "5h", UsedPercent: used, RemainingPercent: 100 - used, ResetsAt: &reset}}}}}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
	}
	_, payload, ok, err := store.LatestSnapshot()
	if err != nil || !ok {
		t.Fatalf("latest: %v %v", ok, err)
	}
	var got Snapshot
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	f := got.Providers[0].Windows[0].Forecast
	if f == nil {
		t.Fatal("forecast missing")
	}
	if f.SampleCount != 3 {
		t.Fatalf("sample count=%d", f.SampleCount)
	}
	if f.BurnRatePercentPerHour < 3.99 || f.BurnRatePercentPerHour > 4.01 {
		t.Fatalf("burn rate=%v", f.BurnRatePercentPerHour)
	}
	if f.ExhaustsBeforeReset {
		t.Fatal("slow burn should last until reset")
	}
}

func TestForecastSkipsStaleProviders(t *testing.T) {
	store, _ := OpenStore(":memory:")
	defer store.Close()
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	snap := Snapshot{FetchedAt: now, Providers: []Provider{{ID: "codex", Stale: true, Windows: []Window{{ID: "codex.primary", ResetsAt: &reset, UsedPercent: 50}}}}}
	if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM window_samples`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("recorded %d excluded samples", count)
	}
}

func TestForecastUsesCurrentMonotonicSegment(t *testing.T) {
	store, _ := OpenStore(":memory:")
	defer store.Close()
	base := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
	reset := base.Add(10 * time.Hour)
	for i, used := range []float64{10, 15, 5, 6, 7} {
		snap := Snapshot{FetchedAt: base.Add(time.Duration(i) * 15 * time.Minute), Providers: []Provider{{ID: "codex", Windows: []Window{{ID: "codex.primary", UsedPercent: used, RemainingPercent: 100 - used, ResetsAt: &reset}}}}}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
	}
	_, payload, _, _ := store.LatestSnapshot()
	var got Snapshot
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	f := got.Providers[0].Windows[0].Forecast
	if f == nil || f.SampleCount != 3 {
		t.Fatalf("forecast=%+v", f)
	}
}

func TestSnapshotAndSamplesRollbackTogether(t *testing.T) {
	store, _ := OpenStore(":memory:")
	defer store.Close()
	if _, err := store.db.Exec(`CREATE TRIGGER reject_snapshot BEFORE INSERT ON snapshots BEGIN SELECT RAISE(ABORT, 'reject'); END`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	snap := Snapshot{FetchedAt: now, Providers: []Provider{{ID: "codex", Windows: []Window{{ID: "codex.primary", UsedPercent: 20, RemainingPercent: 80, ResetsAt: &reset}}}}}
	if err := store.SaveSnapshotWithForecasts(&snap); err == nil {
		t.Fatal("expected snapshot failure")
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM window_samples`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("samples committed after snapshot rollback: %d", count)
	}
}

func TestSaveSnapshotWithForecastsWindowExpiry(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		offset       time.Duration
		wantForecast bool
		wantSamples  int
	}{
		{"expired", -time.Hour, false, 0},
		{"at reset", 0, false, 0},
		{"active", time.Hour, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			reset := now.Add(tc.offset)
			body := fmt.Sprintf(`{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","utilization":0.5,"used":50,"limit":100,"resetsAt":%q,"windowSeconds":18000,"label":"Session"}}}}}`, reset.Format(time.RFC3339))
			snap, err := Normalize([]byte(body), 5, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
				t.Fatal(err)
			}
			_, payload, ok, err := store.LatestSnapshot()
			if err != nil || !ok {
				t.Fatalf("latest: %v %v", ok, err)
			}
			var got Snapshot
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			w := got.Providers[0].Windows[0]
			if w.UsedPercent != 50 || w.RemainingPercent != 50 {
				t.Errorf("usage changed: %+v", w)
			}
			if (w.Forecast != nil) != tc.wantForecast {
				t.Errorf("forecast=%+v, want forecast=%v", w.Forecast, tc.wantForecast)
			}
			var count int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM window_samples`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != tc.wantSamples {
				t.Errorf("sample count=%d, want %d", count, tc.wantSamples)
			}
		})
	}
}

func TestSaveSnapshotWithForecastsHistoryExhaustionAnnotation(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 7, 19, 2, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	for i, used := range []float64{70, 75, 80} {
		snap := Snapshot{
			FetchedAt: now.Add(time.Duration(i-2) * 15 * time.Minute),
			Providers: []Provider{{ID: "codex", Windows: []Window{{
				ID: "codex.primary", WindowLabel: "5h", UsedPercent: used,
				RemainingPercent: 100 - used, ResetsAt: &reset,
			}}}},
		}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
	}
	_, payload, ok, err := store.LatestSnapshot()
	if err != nil || !ok {
		t.Fatalf("latest: %v %v", ok, err)
	}
	var got Snapshot
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	f := got.Providers[0].Windows[0].Forecast
	if f == nil || f.Source != "history" || !f.ExhaustsBeforeReset || !f.EstimatedExhaustionAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("expected history exhaustion in one hour, got %+v", f)
	}
	if want := "resets 3h · 100% in 1h"; f.Annotation != want {
		t.Errorf("annotation=%q, want %q (ETA=%v)", f.Annotation, want, f.EstimatedExhaustionAt.Sub(f.ComputedAt))
	}
}

func TestSaveSnapshotWithForecastsPaceBeyondDurationRange(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	body := fmt.Sprintf(`{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","utilization":0.0000001,"used":0.00001,"limit":100,"resetsAt":%q,"windowSeconds":18000,"label":"Session"}}}}}`, reset.Format(time.RFC3339))
	snap, err := Normalize([]byte(body), 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
		t.Fatal(err)
	}
	_, payload, ok, err := store.LatestSnapshot()
	if err != nil || !ok {
		t.Fatalf("latest: %v %v", ok, err)
	}
	var got Snapshot
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	f := got.Providers[0].Windows[0].Forecast
	if f == nil || f.Source != "pace" || f.ExhaustsBeforeReset || !f.EstimatedExhaustionAt.Equal(reset) {
		t.Fatalf("expected reset fallback without exhaustion before reset, got %+v", f)
	}
	if f.ProjectedPercentAtReset == nil || *f.ProjectedPercentAtReset != 0 || f.Annotation != "resets 3h · ~0% by reset" {
		t.Fatalf("expected by-reset projection, got %+v", f)
	}
}

func TestForecastOnPaceAtReset(t *testing.T) {
	now := time.Date(2026, 7, 19, 2, 30, 0, 0, time.UTC)
	reset := now.Add(150 * time.Minute)
	check := func(t *testing.T, f *WindowForecast, source string, now time.Time) {
		t.Helper()
		if f == nil || f.Source != source || f.ExhaustsBeforeReset || !f.EstimatedExhaustionAt.Equal(reset) {
			t.Fatalf("expected %s exhaustion exactly at reset, got %+v", source, f)
		}
		if f.ProjectedPercentAtReset != nil {
			t.Errorf("exact-reset forecast should not carry a projected percent: %v", *f.ProjectedPercentAtReset)
		}
		if want := "resets " + formatDurationShort(reset.Sub(now)) + " · on track until reset"; f.Annotation != want {
			t.Errorf("annotation=%q, want %q", f.Annotation, want)
		}
	}

	t.Run("pace", func(t *testing.T) {
		for percent := 1; percent < 100; percent++ {
			t.Run(fmt.Sprintf("%d%%", percent), func(t *testing.T) {
				now := reset.Add(-time.Duration(100-percent) * 3 * time.Minute)
				check(t, paceProjection(float64(percent), reset, "5h", now), "pace", now)
			})
		}
	})

	t.Run("genuinely early pace", func(t *testing.T) {
		f := paceProjection(60, reset, "5h", now)
		if f == nil || !f.ExhaustsBeforeReset || !f.EstimatedExhaustionAt.Equal(now.Add(100*time.Minute)) {
			t.Fatalf("expected early exhaustion at 04:10, got %+v", f)
		}
	})

	t.Run("history", func(t *testing.T) {
		store, err := OpenStore(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		for i, used := range []float64{40, 45, 50} {
			snap := Snapshot{
				FetchedAt: now.Add(time.Duration(i-2) * 15 * time.Minute),
				Providers: []Provider{{ID: "codex", Windows: []Window{{
					ID: "codex.primary", WindowLabel: "5h", UsedPercent: used,
					RemainingPercent: 100 - used, ResetsAt: &reset,
				}}}},
			}
			if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
				t.Fatal(err)
			}
			if i == 2 {
				check(t, snap.Providers[0].Windows[0].Forecast, "history", now)
			}
		}
	})
}

func TestSaveSnapshotWithForecastsHistoryPercentAtReset(t *testing.T) {
	now := time.Date(2026, 7, 19, 2, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	for _, tc := range []struct {
		source     string
		samples    []float64
		rate       float64
		eta        time.Time
		percent    float64
		annotation string
	}{
		{"history", []float64{30, 31, 32}, 4, now.Add(17 * time.Hour), 44, "resets 3h · ~44% by reset"},
		{"pace", []float64{32}, 16, now.Add(255 * time.Minute), 80, "resets 3h · ~80% by reset"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for i, used := range tc.samples {
				snap := Snapshot{
					FetchedAt: now.Add(time.Duration(i-len(tc.samples)+1) * 15 * time.Minute),
					Providers: []Provider{{ID: "codex", Windows: []Window{{
						ID: "codex.primary", WindowLabel: "5h", UsedPercent: used,
						RemainingPercent: 100 - used, ResetsAt: &reset,
					}}}},
				}
				if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
					t.Fatal(err)
				}
			}
			_, payload, ok, err := store.LatestSnapshot()
			if err != nil || !ok {
				t.Fatalf("latest: %v %v", ok, err)
			}
			var got Snapshot
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			f := got.Providers[0].Windows[0].Forecast
			if f == nil || f.Source != tc.source || f.ExhaustsBeforeReset || !f.EstimatedExhaustionAt.Equal(tc.eta) || f.BurnRatePercentPerHour != tc.rate {
				t.Fatalf("expected %s forecast with %v pp/hour and ETA %v, got %+v", tc.source, tc.rate, tc.eta, f)
			}
			if f.ProjectedPercentAtReset == nil {
				t.Error("projected percent missing")
			} else if *f.ProjectedPercentAtReset != tc.percent {
				t.Errorf("projected percent=%v, want %v", *f.ProjectedPercentAtReset, tc.percent)
			}
			if f.Annotation != tc.annotation {
				t.Errorf("annotation=%q, want %q", f.Annotation, tc.annotation)
			}
		})
	}
}

func TestForecastFractionalSecondHistory(t *testing.T) {
	reset := time.Date(2026, 7, 19, 5, 0, 0, 0, time.UTC)
	base := reset.Add(-5*time.Hour + time.Minute)
	for _, tc := range []struct {
		name   string
		fourth float64
		source string
		count  int
	}{
		{"increasing", 13, "history", 4},
		{"decreasing", 5, "pace", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			save := func(at time.Time, used float64) *WindowForecast {
				t.Helper()
				snap := Snapshot{
					FetchedAt: at,
					Providers: []Provider{{ID: "codex", Windows: []Window{{
						ID: "codex.primary", WindowLabel: "5h", UsedPercent: used,
						RemainingPercent: 100 - used, ResetsAt: &reset,
					}}}},
				}
				if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
					t.Fatal(err)
				}
				_, payload, ok, err := store.LatestSnapshot()
				if err != nil || !ok {
					t.Fatalf("latest: %v %v", ok, err)
				}
				var got Snapshot
				if err := json.Unmarshal(payload, &got); err != nil {
					t.Fatal(err)
				}
				return got.Providers[0].Windows[0].Forecast
			}
			save(base, 10)
			save(base.Add(15*time.Minute), 11)
			f := save(base.Add(30*time.Minute), 12)
			if f == nil || f.Source != "history" || f.SampleCount != 3 || f.ExhaustsBeforeReset {
				t.Fatalf("expected initial history forecast, got %+v", f)
			}
			fourthAt := base.Add(30*time.Minute + 500*time.Millisecond)
			f = save(fourthAt, tc.fourth)
			if f == nil || f.Source != tc.source || f.SampleCount != tc.count || f.ExhaustsBeforeReset {
				t.Fatalf("expected %s with %d samples and no exhaustion warning, got %+v", tc.source, tc.count, f)
			}
			if tc.name == "decreasing" {
				save(fourthAt.Add(15*time.Minute), 6)
				f = save(fourthAt.Add(30*time.Minute), 7)
				if f == nil || f.Source != "history" || f.SampleCount != 3 || f.ExhaustsBeforeReset {
					t.Fatalf("expected history from only the new segment, got %+v", f)
				}
			}
		})
	}
}

func TestForecastFractionalSecondCutoff(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	for i, at := range []time.Time{now.Add(-24*time.Hour + 500*time.Millisecond), now.Add(-30 * time.Minute), now} {
		snap := Snapshot{
			FetchedAt: at,
			Providers: []Provider{{ID: "codex", Windows: []Window{{
				ID: "codex.weekly", WindowLabel: "7d", UsedPercent: float64(10 + i),
				RemainingPercent: float64(90 - i), ResetsAt: &reset,
			}}}},
		}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			f := snap.Providers[0].Windows[0].Forecast
			if f == nil || f.Source != "history" || f.SampleCount != 3 {
				t.Fatalf("expected all three samples in history, got %+v", f)
			}
		}
	}
}

func TestForecastExcludesFutureSamplesAfterClockRollback(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	for i, sample := range []struct {
		at   time.Time
		used float64
	}{
		{now.Add(-30 * time.Minute), 10},
		{now.Add(30 * time.Minute), 30},
		{now, 20},
	} {
		snap := Snapshot{
			FetchedAt: sample.at,
			Providers: []Provider{{ID: "codex", Windows: []Window{{
				ID: "codex.primary", WindowLabel: "5h", UsedPercent: sample.used,
				RemainingPercent: 100 - sample.used, ResetsAt: &reset,
			}}}},
		}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			f := snap.Providers[0].Windows[0].Forecast
			if f == nil || f.Source != "pace" || !f.ComputedAt.Equal(now) {
				t.Fatalf("expected noon pace forecast with only two eligible samples, got %+v", f)
			}
		}
	}
}

func TestForecastRebuildsHistoryAfterClockRollbackAtRetentionCap(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	base := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	reset := base.Add(48 * time.Hour)
	for i := 0; i < 500; i++ {
		at := base.Add(24*time.Hour + time.Duration(i)*time.Second)
		if _, err := store.db.Exec("INSERT INTO window_samples(provider_id, window_id, reset_epoch, sampled_at, used_percent) VALUES(?,?,?,?,?)",
			"codex", "codex.primary", reset.Format(time.RFC3339), at.Format(time.RFC3339Nano), 50); err != nil {
			t.Fatal(err)
		}
	}
	for i, used := range []float64{10, 11, 12} {
		snap := Snapshot{
			FetchedAt: base.Add(time.Duration(i) * 30 * time.Minute),
			Providers: []Provider{{ID: "codex", Windows: []Window{{
				ID: "codex.primary", UsedPercent: used, RemainingPercent: 100 - used, ResetsAt: &reset,
			}}}},
		}
		if err := store.SaveSnapshotWithForecasts(&snap); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 500 {
			t.Fatalf("write %d: retained %d samples, want 500", i+1, count)
		}
		for j := 0; j <= i; j++ {
			at := base.Add(time.Duration(j) * 30 * time.Minute)
			if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples WHERE sampled_at=?", at.Format(time.RFC3339Nano)).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Errorf("write %d: sample %s retained %d times, want 1", i+1, at, count)
			}
		}
		if i == 2 {
			f := snap.Providers[0].Windows[0].Forecast
			if f == nil || f.Source != "history" || f.SampleCount != 3 {
				t.Fatalf("expected history forecast with three samples, got %+v", f)
			}
		}
	}
}
