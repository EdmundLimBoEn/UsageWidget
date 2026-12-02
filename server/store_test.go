package server

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenStoreMigratesLegacyDatabaseWithoutDataLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := os.ReadFile("testdata/legacy.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(legacy)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if version, _ := store.SchemaVersion(); version != CurrentSchemaVersion {
		t.Fatalf("schema=%d", version)
	}
	if value, _ := store.GetSetting("poll_interval_minutes"); value != "15" {
		t.Fatalf("setting=%q", value)
	}
	if _, ok, _ := store.GetDevice("phone"); !ok {
		t.Fatal("device lost")
	}
	if notified, _ := store.EventNotified("danger:legacy"); !notified {
		t.Fatal("event state lost")
	}
	if state, ok, _ := store.GetWindowState("codex.primary"); !ok || state.UsedPercent != 42 {
		t.Fatalf("window state=%+v ok=%v", state, ok)
	}
	if _, _, ok, _ := store.LatestSnapshot(); !ok {
		t.Fatal("snapshot lost")
	}
}

func TestOpenStoreRejectsFutureSchemaWithoutWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO settings VALUES ('poll_interval_minutes', '15');
		INSERT INTO schema_migrations VALUES (?, '2026-01-01T00:00:00Z');
	`, CurrentSchemaVersion+1); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	store, err := OpenStoreWithDeviceLimit(path, DefaultMaxDevices)
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Error("opening future schema succeeded")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("opening future schema modified database")
	}
}

func TestOpenStoreReopensCurrentSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "current.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStoreWithDeviceLimit(path, DefaultMaxDevices)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if version, err := store.SchemaVersion(); err != nil || version != CurrentSchemaVersion {
		t.Fatalf("schema version=%d, err=%v", version, err)
	}
}

func TestOpenStoreUsesPrivateFilePermissions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "private.db")
	if err := os.WriteFile(dbPath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("database mode=%#o want 0600", got)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestStoreDefaultSettings(t *testing.T) {
	s := openTestStore(t)

	got, err := s.GetSetting("poll_interval_minutes")
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if got != "5" {
		t.Fatalf("expected default poll_interval_minutes=5, got %q", got)
	}
}

func TestStoreSetSettingOverridesDefault(t *testing.T) {
	s := openTestStore(t)

	if err := s.SetSetting("poll_interval_minutes", "15"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	got, err := s.GetSetting("poll_interval_minutes")
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if got != "15" {
		t.Fatalf("expected overridden value 15, got %q", got)
	}
}

func TestStoreSnapshotKeepsOnlyLatest(t *testing.T) {
	s := openTestStore(t)
	t1 := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)

	if err := s.SaveSnapshot(t1, []byte(`{"n":1}`)); err != nil {
		t.Fatalf("SaveSnapshot 1: %v", err)
	}
	if err := s.SaveSnapshot(t2, []byte(`{"n":2}`)); err != nil {
		t.Fatalf("SaveSnapshot 2: %v", err)
	}

	fetchedAt, payload, ok, err := s.LatestSnapshot()
	if err != nil {
		t.Fatalf("LatestSnapshot: %v", err)
	}
	if !ok {
		t.Fatalf("expected a snapshot to exist")
	}
	if !fetchedAt.Equal(t2) {
		t.Fatalf("expected latest snapshot fetchedAt %v, got %v", t2, fetchedAt)
	}
	if string(payload) != `{"n":2}` {
		t.Fatalf("unexpected payload: %s", payload)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM snapshots`).Scan(&count); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected only 1 snapshot retained, got %d", count)
	}
}

func TestStoreEventDedup(t *testing.T) {
	s := openTestStore(t)

	notified, err := s.EventNotified("codex.primary.early")
	if err != nil {
		t.Fatalf("EventNotified: %v", err)
	}
	if notified {
		t.Fatalf("expected event not notified yet")
	}

	if err := s.RecordEvent("codex.primary.early"); err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}
	if err := s.RecordEvent("codex.primary.early"); err != nil {
		t.Fatalf("RecordEvent (duplicate insert): %v", err)
	}

	notified, err = s.EventNotified("codex.primary.early")
	if err != nil {
		t.Fatalf("EventNotified: %v", err)
	}
	if !notified {
		t.Fatalf("expected event to be marked notified")
	}
}

func TestStoreDeviceUpsertAndDelete(t *testing.T) {
	s := openTestStore(t)

	if err := s.UpsertDevice("dev-1", "apns-a", "widget-a"); err != nil {
		t.Fatalf("UpsertDevice: %v", err)
	}
	if err := s.UpsertDevice("dev-1", "apns-b", "widget-b"); err != nil {
		t.Fatalf("UpsertDevice (rotation): %v", err)
	}

	devices, err := s.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devices) != 1 || devices[0].APNsToken != "apns-b" || devices[0].WidgetToken != "widget-b" {
		t.Fatalf("expected rotated tokens for dev-1, got %+v", devices)
	}

	if err := s.DeleteDevice("dev-1"); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}
	devices, err = s.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices after delete: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("expected no devices after delete, got %+v", devices)
	}

	if err := s.DeleteDevice("does-not-exist"); err != nil {
		t.Fatalf("DeleteDevice missing device should be a no-op: %v", err)
	}
}

func TestStoreClearsTokensIndependently(t *testing.T) {
	s := openTestStore(t)
	if err := s.UpsertDevice("dev-1", "apns", "widget"); err != nil {
		t.Fatal(err)
	}
	device, ok, err := s.GetDevice("dev-1")
	if err != nil || !ok {
		t.Fatalf("get device: found=%v err=%v", ok, err)
	}
	if err := s.ClearWidgetToken("dev-1", "widget", device.registrationGeneration); err != nil {
		t.Fatal(err)
	}
	device, ok, err = s.GetDevice("dev-1")
	if err != nil || !ok || device.APNsToken != "apns" || device.WidgetToken != "" {
		t.Fatalf("unexpected device after widget clear: %+v ok=%v err=%v", device, ok, err)
	}
	if err := s.ClearAPNsToken("dev-1", "apns"); err != nil {
		t.Fatal(err)
	}
	device, _, _ = s.GetDevice("dev-1")
	if device.APNsToken != "" {
		t.Fatalf("APNs token was not cleared: %+v", device)
	}
}

func TestStoreRetainsBoundedPollHistory(t *testing.T) {
	s := openTestStore(t)
	for i := 0; i < 55; i++ {
		if err := s.SavePollOutcome(PollResult{
			PolledAt: time.Date(2026, 7, 18, 0, i, 0, 0, time.UTC),
			Success:  i%2 == 0, SnapshotChanged: i == 54, DurationMS: int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	results, err := s.RecentPollOutcomes(50)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 50 || results[0].DurationMS != 5 || results[49].DurationMS != 54 {
		t.Fatalf("unexpected retained poll history: first=%+v last=%+v count=%d", results[0], results[len(results)-1], len(results))
	}
}

func TestStoreWindowStateRoundTrip(t *testing.T) {
	s := openTestStore(t)
	resetsAt := time.Date(2026, 7, 21, 0, 0, 0, 750123456, time.UTC)
	credits := 2

	ws := WindowState{
		WindowID:         "codex.primary",
		UsedPercent:      42.0,
		ResetsAt:         &resetsAt,
		CreditsAvailable: &credits,
	}
	if err := s.SetWindowState(ws); err != nil {
		t.Fatalf("SetWindowState: %v", err)
	}

	got, ok, err := s.GetWindowState("codex.primary")
	if err != nil {
		t.Fatalf("GetWindowState: %v", err)
	}
	if !ok {
		t.Fatalf("expected window state to exist")
	}
	if got.UsedPercent != 42.0 || got.ResetsAt == nil || !got.ResetsAt.Equal(resetsAt) {
		t.Fatalf("unexpected window state: %+v", got)
	}
	if got.CreditsAvailable == nil || *got.CreditsAvailable != 2 {
		t.Fatalf("unexpected credits: %+v", got.CreditsAvailable)
	}

	_, ok, err = s.GetWindowState("does-not-exist")
	if err != nil {
		t.Fatalf("GetWindowState missing: %v", err)
	}
	if ok {
		t.Fatalf("expected missing window state to report ok=false")
	}
}

func TestCreditsNonDecreaseDoesNotAccessEventHistory(t *testing.T) {
	store := openTestStore(t)
	// Make event history unavailable so even a no-op DELETE would fail.
	if _, err := store.db.Exec("ALTER TABLE events RENAME TO event_history"); err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{2, 2, 3} {
		if err := store.SetCreditsState("codex", count); err != nil {
			t.Fatalf("set credits to %d: %v", count, err)
		}
		state, ok, err := store.GetWindowState(creditsWindowID("codex"))
		if err != nil || !ok || state.CreditsAvailable == nil || *state.CreditsAvailable != count {
			t.Fatalf("baseline not updated: %+v, %v, %v", state, ok, err)
		}
	}
	if _, err := NewEventEngine(store).Process(creditsSnap("codex", 3, time.Now()), testSettings(), time.Now()); err != nil {
		t.Fatalf("unchanged credit poll accessed event history: %v", err)
	}
}

func TestCreditsRearmIsAtomicAndProviderScoped(t *testing.T) {
	store := openTestStore(t)
	if err := store.SetCreditsState("codex", 3); err != nil {
		t.Fatal(err)
	}
	keys := []string{creditsEventKey("codex", 3), creditsEventKey("claude", 3), "danger:codex.primary:epoch"}
	for _, key := range keys {
		if err := store.RecordEvent(key); err != nil {
			t.Fatal(err)
		}
	}
	// Force the baseline write to fail after the event deletion.
	if _, err := store.db.Exec(`CREATE TRIGGER reject_credit_update BEFORE UPDATE ON window_state
 BEGIN SELECT RAISE(ABORT, 'test baseline failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCreditsState("codex", 1); err == nil {
		t.Fatal("expected baseline failure")
	}
	if notified, err := store.EventNotified(keys[0]); err != nil || !notified {
		t.Fatalf("failed baseline update lost deduplication: notified=%v err=%v", notified, err)
	}
	if _, err := store.db.Exec("DROP TRIGGER reject_credit_update"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCreditsState("codex", 1); err != nil {
		t.Fatal(err)
	}
	for i, key := range keys {
		notified, err := store.EventNotified(key)
		if err != nil || notified != (i != 0) {
			t.Fatalf("key %q: notified=%v err=%v", key, notified, err)
		}
	}
	state, ok, err := store.GetWindowState(creditsWindowID("codex"))
	if err != nil || !ok || state.CreditsAvailable == nil || *state.CreditsAvailable != 1 {
		t.Fatalf("baseline not updated: %+v, %v, %v", state, ok, err)
	}
}

func TestPruneWindowSamplesNanosecondCutoff(t *testing.T) {
	for _, nanos := range []int{0, 500000000} {
		now := time.Date(2026, 9, 1, 12, 0, 0, nanos, time.UTC)
		cutoff := now.Add(-7 * 24 * time.Hour)
		store, err := OpenStore(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		for _, at := range []time.Time{cutoff.Add(-time.Nanosecond), cutoff, cutoff.Add(time.Nanosecond)} {
			if _, err := store.db.Exec("INSERT INTO window_samples(provider_id, window_id, reset_epoch, sampled_at, used_percent) VALUES(?,?,?,?,?)",
				"codex", "codex.weekly", "epoch", at.Format(time.RFC3339Nano), 10); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SaveSnapshotWithForecasts(&Snapshot{FetchedAt: now}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			at   time.Time
			want int
		}{{cutoff.Add(-time.Nanosecond), 0}, {cutoff, 1}, {cutoff.Add(time.Nanosecond), 1}} {
			var count int
			if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples WHERE sampled_at=?", tc.at.Format(time.RFC3339Nano)).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != tc.want {
				t.Errorf("cutoff %s, sample %s: count=%d, want %d", cutoff.Format(time.RFC3339Nano), tc.at.Format(time.RFC3339Nano), count, tc.want)
			}
		}
	}
}

func TestPruneWindowSamplesIndexedRange(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	path := filepath.Join(t.TempDir(), "samples.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(at time.Time) {
		t.Helper()
		if _, err := tx.Exec("INSERT INTO window_samples(provider_id, window_id, reset_epoch, sampled_at, used_percent) VALUES(?,?,?,?,?)",
			"codex", "codex.weekly", "epoch", at.Format(time.RFC3339Nano), 10); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 500; i++ {
		insert(now.Add(-time.Duration(i) * time.Minute))
	}
	insert(cutoff.Add(-time.Nanosecond))
	insert(cutoff)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Simulate a database created before the pruning index existed.
	if _, err := store.db.Exec("DROP INDEX IF EXISTS window_samples_expiry"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := 0; i < 2; i++ {
		var id, parent, unused int
		var plan string
		if err := store.db.QueryRow("EXPLAIN QUERY PLAN "+pruneWindowSamplesSQL, cutoff.Format(windowSampleTimeLayout)).Scan(&id, &parent, &unused, &plan); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "SEARCH window_samples USING INDEX window_samples_expiry (<expr><?)") {
			t.Fatalf("expected indexed range search, got %s", plan)
		}
		if err := store.SaveSnapshotWithForecasts(&Snapshot{FetchedAt: now}); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples").Scan(&count); err != nil || count != 501 {
			t.Fatalf("retained %d samples, want 501, err=%v", count, err)
		}
		var oldest string
		if err := store.db.QueryRow("SELECT sampled_at FROM window_samples ORDER BY " + windowSampleTimeKey + " LIMIT 1").Scan(&oldest); err != nil || oldest != cutoff.Format(time.RFC3339Nano) {
			t.Fatalf("oldest retained sample=%q, want %s, err=%v", oldest, cutoff.Format(time.RFC3339Nano), err)
		}
	}
}

func TestCapWindowSamplesFractionalSeconds(t *testing.T) {
	store := openTestStore(t)
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	reset := base.Add(time.Hour)
	halfSecond := base.Add(500 * time.Millisecond)
	times := []time.Time{base, halfSecond}
	for i := 1; i <= 498; i++ {
		times = append(times, base.Add(time.Duration(i)*time.Second))
	}
	for _, at := range times {
		if _, err := store.db.Exec("INSERT INTO window_samples(provider_id, window_id, reset_epoch, sampled_at, used_percent) VALUES(?,?,?,?,?)",
			"codex", "codex.primary", reset.Format(time.RFC3339), at.Format(time.RFC3339Nano), 10); err != nil {
			t.Fatal(err)
		}
	}
	snap := Snapshot{
		FetchedAt: base.Add(499 * time.Second),
		Providers: []Provider{{ID: "codex", Windows: []Window{{
			ID: "codex.primary", ResetsAt: &reset, UsedPercent: 10,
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
		t.Fatalf("retained %d samples, want 500", count)
	}
	for _, tc := range []struct {
		at   time.Time
		want int
	}{{base, 0}, {halfSecond, 1}} {
		if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples WHERE sampled_at=?", tc.at.Format(time.RFC3339Nano)).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != tc.want {
			t.Errorf("sample %s: count=%d, want %d", tc.at.Format(time.RFC3339Nano), count, tc.want)
		}
	}
}

func TestDeviceTestResultInvalidationOnTokenUpdate(t *testing.T) {
	alert, widget, replacement, empty := "alert", "widget", "replacement", ""
	for _, tc := range []struct {
		name          string
		alert, widget *string
		wantStored    bool
	}{
		{"unchanged", &alert, &widget, true},
		{"omitted", nil, nil, true},
		{"alert replacement", &replacement, nil, false},
		{"widget replacement", nil, &replacement, false},
		{"explicit clear", &empty, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			if err := s.UpsertDevice("phone", alert, widget); err != nil {
				t.Fatal(err)
			}
			device, found, err := s.GetDevice("phone")
			if err != nil || !found {
				t.Fatalf("get device: found=%v err=%v", found, err)
			}
			if err := s.SaveDeviceTestResult(device, DeviceTestResult{
				AttemptedAt: time.Now(), AlertAttempted: true, AlertAccepted: true,
				WidgetAttempted: true, WidgetAccepted: true,
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.upsertDevice("phone", tc.alert, tc.widget); err != nil {
				t.Fatal(err)
			}
			_, found, err = s.LatestDeviceTestResult("phone")
			if err != nil || found != tc.wantStored {
				t.Fatalf("stored=%v want=%v err=%v", found, tc.wantStored, err)
			}
		})
	}
}
