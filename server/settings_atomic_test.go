package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const policyA = `{"pollIntervalMinutes":5,"providerOrder":["cursor","codex"],"hiddenProviders":["grok"],"notificationsEnabled":true,"earlyThresholdPct":10,"dangerThresholdPct":15,"defaultRepeatIntervalMinutes":60,"quietHours":{"enabled":false,"startMinute":1320,"endMinute":420,"timeZone":"UTC"},"alertOverrides":[{"providerID":"codex","rule":{"enabled":true,"earlyThresholdPct":12,"dangerThresholdPct":18,"repeatIntervalMinutes":60}}]}`
const policyB = `{"pollIntervalMinutes":30,"providerOrder":["devin","cursor"],"hiddenProviders":["copilot"],"notificationsEnabled":false,"earlyThresholdPct":20,"dangerThresholdPct":25,"defaultRepeatIntervalMinutes":180,"quietHours":{"enabled":true,"startMinute":1200,"endMinute":360,"timeZone":"UTC"},"alertOverrides":[{"providerID":"devin","rule":{"enabled":false,"earlyThresholdPct":22,"dangerThresholdPct":28,"repeatIntervalMinutes":180}}]}`

func TestSettingsPatchRollsBackOnOverrideFailure(t *testing.T) {
	api, store := newTestAPI(t)
	put := func(body string) *httptest.ResponseRecorder {
		return doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(body))
	}
	before := put(policyA)
	if before.Code != http.StatusOK {
		t.Fatal(before.Body.String())
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_override BEFORE INSERT ON alert_rules
		WHEN NEW.provider_id = 'devin' BEGIN SELECT RAISE(ABORT, 'forced override failure'); END`); err != nil {
		t.Fatal(err)
	}
	if failed := put(policyB); failed.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", failed.Code, failed.Body)
	}
	after := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
	if after.Code != http.StatusOK || after.Body.String() != before.Body.String() {
		t.Fatalf("failed patch changed settings:\nbefore: %s\nafter: %s", before.Body, after.Body)
	}
}

func TestConcurrentSettingsReadersSeeCompletePolicies(t *testing.T) {
	api, _ := newTestAPI(t)
	put := func(body string) *httptest.ResponseRecorder {
		return doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(body))
	}
	b := put(policyB)
	a := put(policyA)
	if a.Code != http.StatusOK || b.Code != http.StatusOK || a.Body.String() == b.Body.String() {
		t.Fatalf("invalid test policies: %s / %s", a.Body, b.Body)
	}
	wantA, wantB := a.Body.String(), b.Body.String()
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			for _, policy := range []string{policyB, policyA} {
				if rec := put(policy); rec.Code != http.StatusOK {
					t.Errorf("PUT failed: %d %s", rec.Code, rec.Body)
					return
				}
			}
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 200; j++ {
				rec := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
				if got := rec.Body.String(); rec.Code != http.StatusOK || (got != wantA && got != wantB) {
					t.Errorf("mixed policy: %d %s", rec.Code, got)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}

func TestLegacySettingsCleanupRollsBackTogether(t *testing.T) {
	api, store := newTestAPI(t)
	legacy := map[string]string{
		"provider_order":   `["demo","codex"]`,
		"hidden_providers": `["ghost","claude"]`,
	}
	for key, value := range legacy {
		if err := store.SetSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_cleanup BEFORE UPDATE ON settings
		WHEN NEW.key = 'hidden_providers' BEGIN SELECT RAISE(ABORT, 'forced cleanup failure'); END`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body)
	}
	for key, want := range legacy {
		got, err := store.GetSetting(key)
		if err != nil || got != want {
			t.Fatalf("%s changed during failed cleanup: got %q, want %q, err %v", key, got, want, err)
		}
	}
}

func TestOptOutInvalidatesEntireAlertQueue(t *testing.T) {
	for _, tc := range []struct {
		name, disable, enable, eventType string
	}{
		{"global", `{"notificationsEnabled":false}`, `{"notificationsEnabled":true}`, "credits_increase"},
		{"hidden", `{"hiddenProviders":["codex"]}`, `{"hiddenProviders":[]}`, "credits_increase"},
		{"provider", `{"alertOverrides":[{"providerID":"codex","rule":{"enabled":false,"earlyThresholdPct":80,"dangerThresholdPct":10}}]}`, `{"alertOverrides":[]}`, "credits_increase"},
		{"window", `{"alertOverrides":[{"providerID":"codex","windowID":"codex.session","rule":{"enabled":false,"earlyThresholdPct":80,"dangerThresholdPct":10}}]}`, `{"alertOverrides":[]}`, "credits_increase"},
		{"repeat", `{"defaultRepeatIntervalMinutes":0}`, `{"defaultRepeatIntervalMinutes":60}`, "danger_reminder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, store := newTestAPI(t)
			put := func(body string) {
				t.Helper()
				rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(body))
				if rec.Code != http.StatusOK {
					t.Fatal(rec.Body.String())
				}
			}
			put(tc.enable)
			if err := store.UpsertDevice("phone", "phone", ""); err != nil {
				t.Fatal(err)
			}
			for i := 0; i <= pendingAlertBatchSize; i++ {
				if err := store.enqueueAlert(Event{Key: fmt.Sprint(i), Type: tc.eventType, ProviderID: "codex", WindowID: "codex.session"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name != "global" {
				if err := store.enqueueAlert(Event{Key: "unaffected", Type: "credits_increase", ProviderID: "cursor", WindowID: "cursor.session"}); err != nil {
					t.Fatal(err)
				}
			}
			put(tc.disable)
			var count int
			want := 0
			if tc.name != "global" {
				want = 1
			}
			if err := store.db.QueryRow("SELECT count(*) FROM pending_alerts").Scan(&count); err != nil || count != want {
				t.Errorf("queue immediately after opt-out = %d, want %d, err=%v", count, want, err)
			}
			n := &retryAlertNotifier{attempts: map[string]int{}}
			poller := NewPoller(store, nil, n, nil)
			poller.dispatch(context.Background(), false)
			put(tc.enable)
			poller.dispatch(context.Background(), false)
			if len(n.events) != want || (want == 1 && n.events[0].Key != "unaffected") {
				t.Fatalf("unexpected deliveries after opt-out: %+v", n.events)
			}
		})
	}
}

func TestOptOutRollsBackIfQueueInvalidationFails(t *testing.T) {
	api, store := newTestAPI(t)
	if err := store.UpsertDevice("phone", "phone", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueueAlert(Event{Key: "pending", Type: "credits_increase", ProviderID: "codex"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_invalidation BEFORE DELETE ON pending_alerts
		BEGIN SELECT RAISE(ABORT, 'forced invalidation failure'); END`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"notificationsEnabled":false}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body)
	}
	settings, err := loadSettings(store)
	if err != nil || !settings.NotificationsEnabled {
		t.Fatalf("failed invalidation changed preferences: enabled=%v err=%v", settings.NotificationsEnabled, err)
	}
	pending, err := store.pendingAlerts()
	if err != nil || len(pending) != 1 {
		t.Fatalf("failed invalidation changed queue: pending=%d err=%v", len(pending), err)
	}
}
