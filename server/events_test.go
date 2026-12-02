package server

import (
	"path/filepath"
	"testing"
	"time"
)

func testSettings() Settings {
	return Settings{
		PollIntervalMinutes:  5,
		NotificationsEnabled: true,
		EarlyThresholdPct:    10,
		DangerThresholdPct:   10,
	}
}

func oneWindowSnap(providerID, name, key, title string, used float64, resetsAt *time.Time, fetchedAt time.Time) Snapshot {
	return Snapshot{
		FetchedAt: fetchedAt,
		Providers: []Provider{{
			ID:   providerID,
			Name: name,
			Windows: []Window{{
				ID:               providerID + "." + key,
				Key:              key,
				Title:            title,
				UsedPercent:      used,
				RemainingPercent: 100 - used,
				ResetsAt:         resetsAt,
			}},
		}},
	}
}

func seedWindow(t *testing.T, s *Store, windowID string, used float64, resetsAt *time.Time) {
	t.Helper()
	if err := s.SetWindowState(WindowState{WindowID: windowID, UsedPercent: used, ResetsAt: resetsAt}); err != nil {
		t.Fatalf("seed window: %v", err)
	}
}

func eventTypes(evs []Event) map[string]Event {
	m := make(map[string]Event, len(evs))
	for _, e := range evs {
		m[e.Type] = e
	}
	return m
}

func TestBaselineSuppressionOnFirstSight(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 95, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events on first sight, got %+v", evs)
	}

	ws, ok, err := s.GetWindowState("codex.primary")
	if err != nil || !ok {
		t.Fatalf("expected baseline recorded: ok=%v err=%v", ok, err)
	}
	if ws.UsedPercent != 95 {
		t.Fatalf("expected baseline used=95, got %v", ws.UsedPercent)
	}
}

func TestEarlyThresholdCrossing(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 5, nil)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 15, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	m := eventTypes(evs)
	if _, ok := m["early_threshold"]; !ok {
		t.Fatalf("expected early_threshold, got %+v", evs)
	}
	if _, ok := m["danger_threshold"]; ok {
		t.Fatalf("did not expect danger_threshold, got %+v", evs)
	}
}

func TestResetlessThresholdsRearmAfterDrop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		low, high float64
		eventType string
	}{
		{"early", 5, 15, "early_threshold"},
		{"danger", 85, 95, "danger_threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.db")
			now := time.Now().UTC()
			for i, used := range []float64{tc.low, tc.high, tc.high, tc.low, tc.high, tc.high} {
				store, err := OpenStore(path)
				if err != nil {
					t.Fatal(err)
				}
				events, err := NewEventEngine(store).Process(
					oneWindowSnap("codex", "Codex", "primary", "Primary", used, nil, now),
					testSettings(), now)
				store.Close()
				if err != nil {
					t.Fatal(err)
				}
				if i == 1 || i == 4 {
					if len(events) != 1 || events[0].Type != tc.eventType {
						t.Fatalf("poll %d: expected %s, got %+v", i, tc.eventType, events)
					}
				} else if len(events) != 0 {
					t.Fatalf("poll %d: expected no events, got %+v", i, events)
				}
			}
		})
	}
}

func TestEarlyThresholdDropIsNoop(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 50, nil)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 8, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events when usage drops below early with no reset, got %+v", evs)
	}
}

func TestDangerThresholdCrossing(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 50, nil)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 95, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	m := eventTypes(evs)
	if _, ok := m["danger_threshold"]; !ok {
		t.Fatalf("expected danger_threshold, got %+v", evs)
	}
	if _, ok := m["early_threshold"]; ok {
		t.Fatalf("did not expect early_threshold (already above), got %+v", evs)
	}
}

func TestEarlyAndDangerSamePoll(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 5, nil)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 95, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	m := eventTypes(evs)
	if _, ok := m["early_threshold"]; !ok {
		t.Fatalf("expected early_threshold, got %+v", evs)
	}
	if _, ok := m["danger_threshold"]; !ok {
		t.Fatalf("expected danger_threshold, got %+v", evs)
	}
}

func TestUnchangedFractionalResetDoesNotEmitReset(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	reset := time.Date(2026, 7, 21, 12, 0, 0, 750000000, time.UTC)
	before := time.Date(2026, 7, 21, 11, 59, 59, 0, time.UTC)
	after := time.Date(2026, 7, 21, 12, 0, 1, 0, time.UTC)
	nextReset := reset.Add(5 * time.Hour)

	for _, poll := range []struct {
		name      string
		now       time.Time
		reset     time.Time
		wantReset bool
	}{
		{"baseline", before, reset, false},
		{"unchanged", after, reset, false},
		{"next window", after.Add(time.Second), nextReset, true},
	} {
		t.Run(poll.name, func(t *testing.T) {
			snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 42, &poll.reset, poll.now)
			evs, err := e.Process(snap, testSettings(), poll.now)
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			if poll.wantReset {
				if len(evs) != 1 || evs[0].Type != "reset" {
					t.Fatalf("expected exactly one reset event, got %+v", evs)
				}
			} else if len(evs) != 0 {
				t.Fatalf("expected no events, got %+v", evs)
			}
		})
	}
}

func TestResetCycleFiresOnceAndDedupAcrossRestart(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	past := now.Add(-1 * time.Hour)
	future := now.Add(5 * time.Hour)

	seedWindow(t, s, "codex.primary", 80, &past)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 5, &future, now)

	e1 := NewEventEngine(s)
	evs, err := e1.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := eventTypes(evs)["reset"]; !ok {
		t.Fatalf("expected reset event, got %+v", evs)
	}

	// Simulate a restart that re-sees the old baseline; fresh engine, same store.
	seedWindow(t, s, "codex.primary", 80, &past)
	e2 := NewEventEngine(s)
	evs, err = e2.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process restart: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no repeat reset after restart (dedup), got %+v", evs)
	}
}

func TestTiboBoundaryCases(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(3 * time.Hour)

	cases := []struct {
		name     string
		prevUsed float64
		curUsed  float64
		want     bool
	}{
		{"50pp drop exactly", 60, 10, true},
		{"49pp drop no", 60, 11, false},
		{"20 to 5 yes", 20, 5, true},
		{"19 to 5 no", 19, 5, false},
		{"20 to 6 no", 20, 6, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			e := NewEventEngine(s)
			seedWindow(t, s, "codex.primary", tc.prevUsed, &future)
			snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", tc.curUsed, &future, now)
			evs, err := e.Process(snap, testSettings(), now)
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			_, fired := eventTypes(evs)["tibo_reset"]
			if fired != tc.want {
				t.Fatalf("tibo_reset fired=%v, want=%v (events %+v)", fired, tc.want, evs)
			}
		})
	}
}

func TestTiboTitleByProvider(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(3 * time.Hour)

	for _, tc := range []struct {
		providerID string
		name       string
		wantTitle  string
	}{
		{"claude", "Claude", "Claude usage reset early"},
		{"codex", "Codex", "Codex usage reset early"},
		{"grok", "Grok", "Grok usage reset early"},
	} {
		t.Run(tc.providerID, func(t *testing.T) {
			s := openTestStore(t)
			e := NewEventEngine(s)
			seedWindow(t, s, tc.providerID+".primary", 60, &future)
			snap := oneWindowSnap(tc.providerID, tc.name, "primary", "5h limit", 5, &future, now)
			evs, err := e.Process(snap, testSettings(), now)
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			ev, ok := eventTypes(evs)["tibo_reset"]
			if !ok {
				t.Fatalf("expected tibo_reset, got %+v", evs)
			}
			if ev.Title != tc.wantTitle {
				t.Fatalf("title=%q, want %q", ev.Title, tc.wantTitle)
			}
		})
	}
}

func creditsSnap(providerID string, count int, fetchedAt time.Time) Snapshot {
	return Snapshot{
		FetchedAt: fetchedAt,
		Providers: []Provider{{
			ID:      providerID,
			Name:    "Codex",
			Credits: &Credits{AvailableCount: count},
		}},
	}
}

func TestCreditsIncreaseDecreaseSame(t *testing.T) {
	now := time.Now().UTC()

	t.Run("increase fires", func(t *testing.T) {
		s := openTestStore(t)
		e := NewEventEngine(s)
		if _, err := e.Process(creditsSnap("codex", 1, now), testSettings(), now); err != nil {
			t.Fatalf("baseline: %v", err)
		}
		evs, err := e.Process(creditsSnap("codex", 3, now), testSettings(), now)
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		if _, ok := eventTypes(evs)["credits_increase"]; !ok {
			t.Fatalf("expected credits_increase, got %+v", evs)
		}
	})

	t.Run("decrease is noop", func(t *testing.T) {
		s := openTestStore(t)
		e := NewEventEngine(s)
		e.Process(creditsSnap("codex", 3, now), testSettings(), now)
		evs, _ := e.Process(creditsSnap("codex", 1, now), testSettings(), now)
		if len(evs) != 0 {
			t.Fatalf("expected no event on decrease, got %+v", evs)
		}
	})

	t.Run("same is noop", func(t *testing.T) {
		s := openTestStore(t)
		e := NewEventEngine(s)
		e.Process(creditsSnap("codex", 2, now), testSettings(), now)
		evs, _ := e.Process(creditsSnap("codex", 2, now), testSettings(), now)
		if len(evs) != 0 {
			t.Fatalf("expected no event when unchanged, got %+v", evs)
		}
	})
}

func TestHiddenProviderSuppression(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 5, nil)

	settings := testSettings()
	settings.HiddenProviders = []string{"codex"}

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 95, nil, now)
	evs, err := e.Process(snap, settings, now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events for hidden provider, got %+v", evs)
	}
}

func TestDuplicatePollNoRepeat(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 5, nil)

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 15, nil, now)
	evs, err := e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process 1: %v", err)
	}
	if len(evs) == 0 {
		t.Fatalf("expected an event on first crossing")
	}
	evs, err = e.Process(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("Process 2: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events on duplicate poll, got %+v", evs)
	}
}

func TestNotificationsDisabledSuppressesButAdvancesBaseline(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Now().UTC()
	seedWindow(t, s, "codex.primary", 5, nil)

	settings := testSettings()
	settings.NotificationsEnabled = false

	snap := oneWindowSnap("codex", "Codex", "primary", "5h limit", 15, nil, now)
	evs, err := e.Process(snap, settings, now)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events when notifications disabled, got %+v", evs)
	}
	ws, ok, _ := s.GetWindowState("codex.primary")
	if !ok || ws.UsedPercent != 15 {
		t.Fatalf("expected baseline advanced to 15, got ok=%v used=%v", ok, ws.UsedPercent)
	}
}

func TestProcessDetailedReturnsDeduplicatedOutcome(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	reset := now.Add(5 * time.Hour)
	seedWindow(t, s, "test.primary", 5, &reset)
	snap := oneWindowSnap("test", "Test", "primary", "Primary", 15, &reset, now)

	first, err := e.ProcessDetailed(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("ProcessDetailed first: %v", err)
	}
	if len(first.Emitted) != 1 || len(first.Outcomes) != 1 || first.Outcomes[0].Deduplicated {
		t.Fatalf("expected one newly emitted outcome, got %+v", first)
	}
	if first.Outcomes[0].Before.UsedPercent == nil || *first.Outcomes[0].Before.UsedPercent != 5 {
		t.Fatalf("unexpected before value: %+v", first.Outcomes[0].Before)
	}
	if first.Outcomes[0].After.UsedPercent == nil || *first.Outcomes[0].After.UsedPercent != 15 {
		t.Fatalf("unexpected after value: %+v", first.Outcomes[0].After)
	}

	// Recreate the same candidate as after a restart that retained the event claim.
	seedWindow(t, s, "test.primary", 5, &reset)
	second, err := e.ProcessDetailed(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("ProcessDetailed second: %v", err)
	}
	if len(second.Emitted) != 0 || len(second.Outcomes) != 1 || !second.Outcomes[0].Deduplicated {
		t.Fatalf("expected one deduplicated outcome and no emitted event, got %+v", second)
	}
}

func TestStaleProviderDoesNotEmitOrAdvanceBaseline(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	seedWindow(t, s, "test.primary", 5, nil)
	snap := oneWindowSnap("test", "Test", "primary", "Primary", 95, nil, now)
	snap.Providers[0].Stale = true

	result, err := e.ProcessDetailed(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("ProcessDetailed: %v", err)
	}
	if len(result.Emitted) != 0 || len(result.Outcomes) != 0 {
		t.Fatalf("stale provider produced events: %+v", result)
	}
	ws, ok, err := s.GetWindowState("test.primary")
	if err != nil || !ok || ws.UsedPercent != 5 {
		t.Fatalf("stale provider advanced baseline: ok=%v state=%+v err=%v", ok, ws, err)
	}
}

func TestErroredProviderDoesNotEmitOrAdvanceBaseline(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	seedWindow(t, s, "test.primary", 5, nil)
	snap := oneWindowSnap("test", "Test", "primary", "Primary", 95, nil, now)
	snap.Providers[0].Error = "provider unavailable"

	result, err := e.ProcessDetailed(snap, testSettings(), now)
	if err != nil {
		t.Fatalf("ProcessDetailed: %v", err)
	}
	if len(result.Emitted) != 0 || len(result.Outcomes) != 0 {
		t.Fatalf("errored provider produced events: %+v", result)
	}
	ws, ok, err := s.GetWindowState("test.primary")
	if err != nil || !ok || ws.UsedPercent != 5 {
		t.Fatalf("errored provider advanced baseline: ok=%v state=%+v err=%v", ok, ws, err)
	}
}

func TestRealProviderKeysRemainUnchanged(t *testing.T) {
	s := openTestStore(t)
	e := NewEventEngine(s)
	now := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	reset := now.Add(5 * time.Hour)
	seedWindow(t, s, "codex.primary", 5, &reset)

	result, err := e.ProcessDetailed(oneWindowSnap("codex", "Codex", "primary", "Primary", 15, &reset, now), testSettings(), now)
	if err != nil {
		t.Fatalf("ProcessDetailed: %v", err)
	}
	want := "early:codex.primary:" + reset.Format(time.RFC3339)
	if len(result.Emitted) != 1 || result.Emitted[0].Key != want {
		t.Fatalf("real-provider key changed: got %+v want %q", result.Emitted, want)
	}

	if _, err := e.ProcessDetailed(creditsSnap("codex", 1, now), testSettings(), now); err != nil {
		t.Fatalf("credits baseline: %v", err)
	}
	if _, ok, err := s.GetWindowState("codex#credits"); err != nil || !ok {
		t.Fatalf("real-provider credits key changed: ok=%v err=%v", ok, err)
	}
}

// Each drop re-arms the next replenishment, including across database reopen.
func TestCreditsRepeatedReplenishmentAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credits.db")
	now := time.Now().UTC()
	for i, count := range []int{1, 3, 3, 1, 3, 3, 1, 3} {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		events, err := NewEventEngine(store).Process(creditsSnap("codex", count, now), testSettings(), now)
		store.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if i == 1 || i == 4 || i == 7 {
			want = 1
		}
		if len(events) != want {
			t.Fatalf("step %d balance %d: got %d events, want %d", i, count, len(events), want)
		}
		if want == 1 && events[0].Type != "credits_increase" {
			t.Fatalf("unexpected event: %+v", events[0])
		}
	}
}

// Credit re-arming and baselines must roll back with the alert queue transaction.
func TestCreditsStateRollsBackWithPendingAlerts(t *testing.T) {
	for _, decrease := range []bool{false, true} {
		name := "replenishment"
		before, after := 1, 3
		if decrease {
			name, before, after = "rearm", 3, 1
		}
		t.Run(name, func(t *testing.T) {
			store := openTestStore(t)
			if err := store.UpsertDevice("phone", "fixture-token", ""); err != nil {
				t.Fatal(err)
			}
			if err := store.SetCreditsState("codex", before); err != nil {
				t.Fatal(err)
			}
			key := creditsEventKey("codex", 3)
			if decrease {
				if err := store.RecordEvent(key); err != nil {
					t.Fatal(err)
				}
			}
			seedWindow(t, store, "codex.session", 5, nil)
			now := time.Now().UTC()
			snap := creditsSnap("codex", after, now)
			snap.Providers[0].Windows = []Window{{ID: "codex.session", UsedPercent: 42, RemainingPercent: 58}}
			if _, err := store.db.Exec(`CREATE TRIGGER reject_pending BEFORE INSERT ON pending_alerts BEGIN SELECT RAISE(FAIL, 'queue unavailable'); END`); err != nil {
				t.Fatal(err)
			}
			engine := NewEventEngine(store)
			if _, err := engine.ProcessDetailed(snap, testSettings(), now); err == nil {
				t.Fatal("expected queue failure")
			}
			assertCredits := func(count int, claimed bool) {
				t.Helper()
				state, ok, err := store.GetWindowState(creditsWindowID("codex"))
				if err != nil || !ok || state.CreditsAvailable == nil || *state.CreditsAvailable != count {
					t.Fatalf("credit baseline: %+v, %v, %v", state, ok, err)
				}
				if got, err := store.EventNotified(key); err != nil || got != claimed {
					t.Fatalf("credit claim: got %v want %v, err=%v", got, claimed, err)
				}
			}
			assertCredits(before, decrease)
			if pending, err := store.pendingAlerts(); err != nil || len(pending) != 0 {
				t.Fatalf("failed transaction left pending alerts: %v, %v", pending, err)
			}
			if _, err := store.db.Exec(`DROP TRIGGER reject_pending`); err != nil {
				t.Fatal(err)
			}
			result, err := engine.ProcessDetailed(snap, testSettings(), now)
			want := 2 // Window crossing and credit replenishment.
			if decrease {
				want = 1
			}
			if err != nil || len(result.Emitted) != want {
				t.Fatalf("retry: %+v, %v", result, err)
			}
			assertCredits(after, !decrease)
			if pending, err := store.pendingAlerts(); err != nil || len(pending) != want {
				t.Fatalf("retry pending alerts: %v, %v", pending, err)
			}
		})
	}
}
