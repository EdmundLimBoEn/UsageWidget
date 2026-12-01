package server

import (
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
