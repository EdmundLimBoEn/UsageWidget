package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestAPI(t *testing.T) (*API, *Store) {
	t.Helper()
	store := openTestStore(t)
	cfg := Config{Token: "secret-token", CrossUsageURL: "http://127.0.0.1:0/unreachable"}
	client := NewCrossUsageHTTPClient(cfg.CrossUsageURL)
	return NewAPI(cfg, store, client), store
}

func doRequest(t *testing.T, api *API, method, path, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAuthMissingToken(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/health", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestAuthWrongToken(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/health", "wrong-token", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestHealthShape(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/health", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var got healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode health response: %v", err)
	}
	if got.Service != "ok" {
		t.Fatalf("expected service ok, got %q", got.Service)
	}
	if got.CodexBar {
		t.Fatalf("expected codexbar false against unreachable URL")
	}
	if !got.Database {
		t.Fatalf("expected database true")
	}
	if got.APNs {
		t.Fatalf("expected apns false when APNs env unset")
	}
}

func TestSnapshotReturnsStoredData(t *testing.T) {
	api, store := newTestAPI(t)
	fetchedAt := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)
	snap := Snapshot{
		FetchedAt: fetchedAt,
		Stale:     true,
		Providers: []Provider{{ID: "codex", Name: "Codex", Raw: json.RawMessage(`{"private":"upstream"}`)}},
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if err := store.SaveSnapshot(fetchedAt, payload); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}

	rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var got Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if !got.FetchedAt.Equal(fetchedAt) {
		t.Fatalf("expected fetchedAt %v, got %v", fetchedAt, got.FetchedAt)
	}
	if !got.Stale {
		t.Fatalf("expected stale flag preserved from stored data")
	}
	if got.PollIntervalMinutes != 5 {
		t.Fatalf("expected pollIntervalMinutes from settings default 5, got %d", got.PollIntervalMinutes)
	}
	var foundCodex bool
	for _, p := range got.Providers {
		if p.ID == "codex" {
			foundCodex = true
		}
	}
	if !foundCodex {
		t.Fatalf("stored codex missing: %+v", got.Providers)
	}
	if strings.Contains(rec.Body.String(), `"private"`) {
		t.Fatalf("phone snapshot leaked raw upstream payload: %s", rec.Body.String())
	}
}

func TestSnapshotNotFoundWhenEmpty(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", "secret-token", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestGetSettingsDefaults(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if got.PollIntervalMinutes != 5 {
		t.Fatalf("expected default poll interval 5, got %d", got.PollIntervalMinutes)
	}
	if len(got.ProviderOrder) != 7 || got.ProviderOrder[0] != "cursor" {
		t.Fatalf("unexpected default provider order: %+v", got.ProviderOrder)
	}
	wantOrder := []string{"cursor", "codex", "claude_code", "copilot", "gemini_cli", "grok", "devin"}
	if strings.Join(got.ProviderOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("unexpected default provider order: %+v", got.ProviderOrder)
	}
	if !got.NotificationsEnabled {
		t.Fatalf("expected notifications enabled by default")
	}
}

func TestPutSettingsUpdatesFields(t *testing.T) {
	api, _ := newTestAPI(t)
	body := []byte(`{"pollIntervalMinutes":15,"providerOrder":["claude","codex"],"earlyThresholdPct":20,"notificationsEnabled":false}`)
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var got Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if got.PollIntervalMinutes != 15 {
		t.Fatalf("expected updated poll interval 15, got %d", got.PollIntervalMinutes)
	}
	wantOrder := []string{"cursor", "claude_code", "codex", "copilot", "gemini_cli", "grok", "devin"}
	if strings.Join(got.ProviderOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("unexpected provider order: %+v", got.ProviderOrder)
	}
	if got.EarlyThresholdPct != 20 {
		t.Fatalf("expected early threshold 20, got %v", got.EarlyThresholdPct)
	}
	if got.NotificationsEnabled {
		t.Fatalf("expected notifications disabled")
	}
	if got.DangerThresholdPct != 10 {
		t.Fatalf("expected untouched danger threshold to stay at default 10, got %v", got.DangerThresholdPct)
	}

	rec2 := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
	var got2 Settings
	if err := json.Unmarshal(rec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if got2.PollIntervalMinutes != 15 {
		t.Fatalf("expected persisted poll interval 15, got %d", got2.PollIntervalMinutes)
	}
}

func TestPutSettingsAcceptsDevinHiddenAndOrder(t *testing.T) {
	api, _ := newTestAPI(t)
	body := []byte(`{"providerOrder":["devin","cursor"],"hiddenProviders":["cognition"]}`)
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ProviderOrder[0] != "devin" || got.ProviderOrder[1] != "cursor" {
		t.Fatalf("order=%v", got.ProviderOrder)
	}
	if len(got.HiddenProviders) != 1 || got.HiddenProviders[0] != "devin" {
		t.Fatalf("hidden=%v", got.HiddenProviders)
	}
}

func TestPutSettingsRejectsBadInterval(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"pollIntervalMinutes":7}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPutSettingsRejectsBadThreshold(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"earlyThresholdPct":0}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for zero threshold, got %d", rec.Code)
	}
	rec2 := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"dangerThresholdPct":100}`))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for threshold=100, got %d", rec2.Code)
	}
}

func TestPutSettingsPersistsAndValidatesAlertPolicy(t *testing.T) {
	api, _ := newTestAPI(t)
	body := []byte(`{"defaultRepeatIntervalMinutes":180,"quietHours":{"enabled":true,"startMinute":1320,"endMinute":420,"timeZone":"Asia/Singapore"},"alertOverrides":[{"providerID":"codex","rule":{"enabled":true,"earlyThresholdPct":25,"dangerThresholdPct":12,"repeatIntervalMinutes":60}},{"providerID":"codex","windowID":"codex.primary","rule":{"enabled":false,"earlyThresholdPct":30,"dangerThresholdPct":5,"repeatIntervalMinutes":0}}]}`)
	rec := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.DefaultRepeatIntervalMinutes != 180 || !got.QuietHours.Enabled || len(got.AlertOverrides) != 2 {
		t.Fatalf("settings=%+v", got)
	}
	if got.EffectiveRule("codex", "codex.primary").Enabled {
		t.Fatal("exact window override not effective")
	}
	bad := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"quietHours":{"enabled":true,"startMinute":60,"endMinute":60,"timeZone":"UTC"}}`))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("equal quiet hours status=%d", bad.Code)
	}
	bad = doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"defaultRepeatIntervalMinutes":30}`))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("repeat status=%d", bad.Code)
	}
}

func TestDeviceUpsertRotationAndDelete(t *testing.T) {
	api, store := newTestAPI(t)

	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token",
		[]byte(`{"deviceID":"dev-1","apnsToken":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","widgetToken":"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec2 := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token",
		[]byte(`{"deviceID":"dev-1","apnsToken":"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2","widgetToken":"d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"}`))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}

	devices, err := store.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devices) != 1 || devices[0].APNsToken != "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2" {
		t.Fatalf("expected rotated token, got %+v", devices)
	}

	rec3 := doRequest(t, api, http.MethodDelete, "/v1/devices/dev-1", "secret-token", nil)
	if rec3.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec3.Code, rec3.Body.String())
	}

	devices, err = store.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices after delete: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("expected no devices after delete, got %+v", devices)
	}
}

func TestDevicePartialUpdatePreservesOtherToken(t *testing.T) {
	api, store := newTestAPI(t)

	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token",
		[]byte(`{"deviceID":"dev-1","apnsToken":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","widgetToken":"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec2 := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token",
		[]byte(`{"deviceID":"dev-1","widgetToken":"d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"}`))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}

	var got map[string]json.RawMessage
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode device response: %v", err)
	}
	if len(got) != 1 || string(got["deviceID"]) != `"dev-1"` {
		t.Fatal("registration acknowledgement must contain only deviceID")
	}

	devices, err := store.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devices) != 1 || devices[0].APNsToken != "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1" || devices[0].WidgetToken != "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4" {
		t.Fatalf("unexpected persisted device: %+v", devices)
	}
}

func TestDevicePostRequiresDeviceID(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", []byte(`{"apnsToken":"x"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAPIRejectsUnknownAndOversizedJSON(t *testing.T) {
	api, _ := newTestAPI(t)
	unknown := doRequest(t, api, http.MethodPut, "/v1/settings", "secret-token", []byte(`{"unexpected":true}`))
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("expected unknown field rejection, got %d", unknown.Code)
	}
	oversized := []byte(`{"deviceID":"` + strings.Repeat("a", 17<<10) + `"}`)
	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", oversized)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected oversized body rejection, got %d", rec.Code)
	}
}

func TestHealthIsPassiveAndReportsLastPollOutcome(t *testing.T) {
	requests := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write([]byte(`{"providers":[]}`))
	}))
	defer upstream.Close()

	store := openTestStore(t)
	cfg := Config{Token: "secret-token", CrossUsageURL: upstream.URL}
	api := NewAPI(cfg, store, NewCrossUsageHTTPClient(upstream.URL))
	api.RecordPollOutcome(PollResult{PolledAt: time.Now().UTC(), Success: true})

	rec := doRequest(t, api, http.MethodGet, "/v1/health", "secret-token", nil)
	var got healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if !got.CodexBar {
		t.Fatalf("expected codexbar true after a successful poll")
	}
	if requests != 0 {
		t.Fatalf("health must not fetch upstream, got %d request(s)", requests)
	}
}

func TestNonV1RouteBypassesAuth(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/", "", nil)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected non-/v1/ route to bypass auth, got 401")
	}
}

func TestContentTypeJSON(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodGet, "/v1/settings", "secret-token", nil)
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("expected application/json content type, got %q", ct)
	}
}

func TestFilterHidden(t *testing.T) {
	providers := []Provider{{ID: "codex"}, {ID: "kimi"}, {ID: "claude"}}
	got := filterHidden(providers, []string{"kimi"})
	if len(got) != 2 || got[0].ID != "codex" || got[1].ID != "claude" {
		t.Fatalf("unexpected result: %+v", got)
	}
	if len(filterHidden(providers, nil)) != 3 {
		t.Fatalf("nil hidden list should keep all providers")
	}
	if len(filterHidden([]Provider{{ID: "claude_code"}}, []string{"claude"})) != 0 {
		t.Fatal("hidden aliases must match canonical snapshot IDs")
	}
}

func TestSnapshotDoesNotInventMissingCatalogSlots(t *testing.T) {
	api, store := newTestAPI(t)
	if err := store.SetSetting("provider_order", `["cursor","codex","grok"]`); err != nil {
		t.Fatal(err)
	}
	fetchedAt := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	snap := Snapshot{
		FetchedAt: fetchedAt,
		Providers: []Provider{
			{ID: "codex", Name: "Codex", Windows: []Window{{ID: "codex.primary", Key: "primary", Title: "5h"}}},
			{ID: "grok", Name: "Grok", Windows: []Window{{ID: "grok.primary", Key: "primary", Title: "5h"}}},
		},
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSnapshot(fetchedAt, payload); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(got.Providers))
	for _, p := range got.Providers {
		ids = append(ids, p.ID)
		if p.ID == "cursor" {
			t.Fatalf("GET must not invent cursor: %+v", p)
		}
		if p.Error == "Not in the latest collection" {
			t.Fatalf("placeholder leaked: %+v", p)
		}
	}
	if strings.Join(ids, ",") != "codex,grok" {
		t.Fatalf("ids=%v", ids)
	}
}

func TestSnapshotDropsStoredAPINoiseAndCanonicalizes(t *testing.T) {
	api, store := newTestAPI(t)
	fetchedAt := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	snap := Snapshot{
		FetchedAt: fetchedAt,
		Providers: []Provider{
			{ID: "openai", Name: "OpenAI", Windows: []Window{{Title: "API"}}},
			{ID: "claude", Name: "Claude", Windows: []Window{{Title: "5h"}}},
			{ID: "codex", Name: "Codex", Windows: []Window{{Title: "5h"}}},
		},
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSnapshot(fetchedAt, payload); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(got.Providers))
	for _, p := range got.Providers {
		ids = append(ids, p.ID)
		if p.ID == "openai" || p.ID == "claude" {
			t.Fatalf("leaked %+v", p)
		}
		if p.ID == "claude_code" && p.Name != "Claude Code" {
			t.Fatalf("canonical name: %+v", p)
		}
	}
	joined := strings.Join(ids, ",")
	if !strings.Contains(joined, "claude_code") || !strings.Contains(joined, "codex") {
		t.Fatalf("ids=%v", ids)
	}
	if strings.Contains(joined, "cursor") {
		t.Fatalf("GET invented cursor: %v", ids)
	}
}

func TestLoadSettingsPrunesHiddenAndPrependsCursor(t *testing.T) {
	store := openTestStore(t)
	hidden := make([]string, 0, 58)
	for i := 0; i < 57; i++ {
		hidden = append(hidden, fmt.Sprintf("ghost_%d", i))
	}
	hidden = append(hidden, "claude")
	hiddenJSON, err := json.Marshal(hidden)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetSetting("hidden_providers", string(hiddenJSON)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSetting("provider_order", `["demo","codex"]`); err != nil {
		t.Fatal(err)
	}

	got, err := loadSettings(store)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.HiddenProviders) != 1 || got.HiddenProviders[0] != "claude_code" {
		t.Fatalf("hidden=%v", got.HiddenProviders)
	}
	wantOrder := []string{"cursor", "codex", "claude_code", "copilot", "gemini_cli", "grok", "devin"}
	if strings.Join(got.ProviderOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("order=%v", got.ProviderOrder)
	}

	again, err := loadSettings(store)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(again.ProviderOrder, ",") != strings.Join(got.ProviderOrder, ",") ||
		strings.Join(again.HiddenProviders, ",") != strings.Join(got.HiddenProviders, ",") {
		t.Fatalf("second load mutated settings: %+v vs %+v", again, got)
	}
	orderJSON, err := store.GetSetting("provider_order")
	if err != nil {
		t.Fatal(err)
	}
	hiddenStored, err := store.GetSetting("hidden_providers")
	if err != nil {
		t.Fatal(err)
	}
	again2, err := loadSettings(store)
	if err != nil {
		t.Fatal(err)
	}
	orderJSON2, _ := store.GetSetting("provider_order")
	hiddenStored2, _ := store.GetSetting("hidden_providers")
	if orderJSON != orderJSON2 || hiddenStored != hiddenStored2 {
		t.Fatalf("second load persisted again: order %q -> %q hidden %q -> %q", orderJSON, orderJSON2, hiddenStored, hiddenStored2)
	}
	_ = again2
}

type stubPoller struct {
	calls  int
	result PollResult
}

func (s *stubPoller) PollNow(context.Context) PollResult {
	s.calls++
	return s.result
}

type recordingNotifier struct {
	alerts  []Event
	widgets int
}

func (r *recordingNotifier) SendAlert(_ context.Context, _ string, ev Event) error {
	r.alerts = append(r.alerts, ev)
	return nil
}

func (r *recordingNotifier) SendWidgetRefresh(_ context.Context, _ string) error {
	r.widgets++
	return nil
}

func TestReadinessTestTargetsDevicePersistsAndRateLimits(t *testing.T) {
	store := openTestStore(t)
	cfg := Config{Token: "secret-token", CrossUsageURL: "http://127.0.0.1:0", APNsKeyPath: "key", APNsKeyID: "kid", APNsTeamID: "team", APNsBundleID: "app"}
	api := NewAPI(cfg, store, NewCrossUsageHTTPClient(cfg.CrossUsageURL))
	notifier := &recordingNotifier{}
	api.SetNotifier(notifier)
	if err := store.UpsertDevice("phone-a", "alert-a", "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDevice("phone-b", "alert-b", "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, api, http.MethodPost, "/v1/readiness/phone-a/test", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(notifier.alerts) != 1 || notifier.widgets != 1 {
		t.Fatalf("delivery alerts=%d widgets=%d", len(notifier.alerts), notifier.widgets)
	}
	var result ReadinessTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.AlertAccepted || !result.WidgetAccepted {
		t.Fatalf("result=%+v", result)
	}
	stored, ok, err := store.LatestDeviceTestResult("phone-a")
	if err != nil || !ok || !stored.AlertAccepted {
		t.Fatalf("stored=%+v ok=%v err=%v", stored, ok, err)
	}
	rec = doRequest(t, api, http.MethodPost, "/v1/readiness/phone-a/test", "secret-token", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d", rec.Code)
	}
	rec = doRequest(t, api, http.MethodGet, "/v1/readiness/phone-a", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "alert-a") || strings.Contains(rec.Body.String(), "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3") {
		t.Fatalf("readiness leaked token: %s", rec.Body.String())
	}
}

type readinessFailingNotifier struct {
	recordingNotifier
	enabled bool
}

func (n *readinessFailingNotifier) Enabled() bool { return n.enabled }

func (n *readinessFailingNotifier) SendAlert(ctx context.Context, token string, ev Event) error {
	_ = n.recordingNotifier.SendAlert(ctx, token, ev)
	return fmt.Errorf("synthetic alert failure")
}

func (n *readinessFailingNotifier) SendWidgetRefresh(ctx context.Context, token string) error {
	_ = n.recordingNotifier.SendWidgetRefresh(ctx, token)
	return fmt.Errorf("synthetic widget failure")
}

func TestReadinessTestAttemptFlags(t *testing.T) {
	for _, tc := range []struct {
		name      string
		enabled   bool
		wantCalls int
	}{
		{"disabled", false, 0},
		{"enabled with errors", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			cfg := Config{Token: "secret-token", CrossUsageURL: "http://127.0.0.1:0", APNsKeyPath: "key", APNsKeyID: "kid", APNsTeamID: "team", APNsBundleID: "app"}
			api := NewAPI(cfg, store, NewCrossUsageHTTPClient(cfg.CrossUsageURL))
			notifier := &readinessFailingNotifier{enabled: tc.enabled}
			api.SetNotifier(notifier)
			if err := store.UpsertDevice("phone", strings.Repeat("a", 64), strings.Repeat("b", 64)); err != nil {
				t.Fatal(err)
			}
			rec := doRequest(t, api, http.MethodPost, "/v1/readiness/phone/test", "secret-token", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if len(notifier.alerts) != tc.wantCalls || notifier.widgets != tc.wantCalls {
				t.Errorf("calls: alerts=%d widgets=%d want %d each", len(notifier.alerts), notifier.widgets, tc.wantCalls)
			}
			var response ReadinessTestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.AlertAttempted != tc.enabled || response.WidgetAttempted != tc.enabled || response.AlertAccepted || response.WidgetAccepted {
				t.Errorf("unexpected response flags: %+v", response)
			}
			stored, ok, err := store.LatestDeviceTestResult("phone")
			if err != nil || !ok {
				t.Fatalf("stored=%+v ok=%v err=%v", stored, ok, err)
			}
			if stored.AlertAttempted != tc.enabled || stored.WidgetAttempted != tc.enabled || stored.AlertAccepted || stored.WidgetAccepted {
				t.Errorf("unexpected stored flags: %+v", stored)
			}
		})
	}
}

type readinessSnapshotNotifier struct {
	recordingNotifier
	onAlert func()
}

func (n *readinessSnapshotNotifier) SendAlert(ctx context.Context, token string, ev Event) error {
	n.onAlert()
	return n.recordingNotifier.SendAlert(ctx, token, ev)
}

func TestReadinessResultRegistrationSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*Store) error
		wantStored bool
	}{
		{"unchanged", func(*Store) error { return nil }, true},
		{"replacement", func(s *Store) error {
			if err := s.DeleteDevice("phone"); err != nil {
				return err
			}
			return s.UpsertDevice("phone", "alert", "widget")
		}, false},
		{"alert rotation", func(s *Store) error {
			return s.UpsertDevice("phone", "new-alert", "widget")
		}, false},
		{"widget rotation", func(s *Store) error {
			return s.UpsertDevice("phone", "alert", "new-widget")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			cfg := Config{Token: "secret-token", APNsKeyPath: "key", APNsKeyID: "kid", APNsTeamID: "team", APNsBundleID: "app"}
			api := NewAPI(cfg, store, NewCrossUsageHTTPClient(cfg.CrossUsageURL))
			if err := store.UpsertDevice("phone", "alert", "widget"); err != nil {
				t.Fatal(err)
			}
			api.SetNotifier(&readinessSnapshotNotifier{onAlert: func() {
				if err := tc.change(store); err != nil {
					t.Fatal(err)
				}
			}})
			rec := doRequest(t, api, http.MethodPost, "/v1/readiness/phone/test", "secret-token", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			result, found, err := store.LatestDeviceTestResult("phone")
			if err != nil || found != tc.wantStored {
				t.Fatalf("stored=%v want=%v err=%v", found, tc.wantStored, err)
			}
			if found && (!result.AlertAccepted || !result.WidgetAccepted) {
				t.Fatalf("result not accepted: %+v", result)
			}
		})
	}
}

func TestForcePollRequiresAuth(t *testing.T) {
	api, _ := newTestAPI(t)
	api.SetPoller(&stubPoller{result: PollResult{Success: true, PolledAt: time.Now().UTC()}})
	rec := doRequest(t, api, http.MethodPost, "/v1/poll", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestForcePollUnavailableWithoutPoller(t *testing.T) {
	api, _ := newTestAPI(t)
	rec := doRequest(t, api, http.MethodPost, "/v1/poll", "secret-token", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestForcePollSuccess(t *testing.T) {
	api, _ := newTestAPI(t)
	polledAt := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	stub := &stubPoller{result: PollResult{
		PolledAt:        polledAt,
		Success:         true,
		Events:          2,
		SnapshotChanged: true,
	}}
	api.SetPoller(stub)

	rec := doRequest(t, api, http.MethodPost, "/v1/poll", "secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if stub.calls != 1 {
		t.Fatalf("expected 1 poll call, got %d", stub.calls)
	}
	var got pollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.OK || !got.Success || got.Events != 2 || !got.SnapshotChanged {
		t.Fatalf("unexpected response: %+v", got)
	}
	if !got.PolledAt.Equal(polledAt) {
		t.Fatalf("polledAt: got %v want %v", got.PolledAt, polledAt)
	}
}

func TestForcePollFailureBadGateway(t *testing.T) {
	api, _ := newTestAPI(t)
	api.SetPoller(&stubPoller{result: PollResult{
		PolledAt: time.Now().UTC(),
		Success:  false,
		Error:    "codexbar down",
	}})
	rec := doRequest(t, api, http.MethodPost, "/v1/poll", "secret-token", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
	var got pollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.OK || got.Success || got.Error != "codexbar down" {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestSnapshotFreshnessFlag(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		age                    time.Duration
		interval               int
		storedStale, wantStale bool
	}{
		{"future", -30 * time.Minute, 5, false, true},
		{"fresh", time.Minute, 5, false, false},
		{"aged", 11 * time.Minute, 5, false, true},
		{"minimum freshness", 9 * time.Minute, 1, false, false},
		{"minimum expired", 11 * time.Minute, 1, false, true},
		{"long interval fresh", 25 * time.Minute, 15, false, false},
		{"long interval expired", 31 * time.Minute, 15, false, true},
		{"already stale", time.Minute, 5, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, store := newTestAPI(t)
			if err := store.SetSetting("poll_interval_minutes", fmt.Sprint(tc.interval)); err != nil {
				t.Fatal(err)
			}
			fetchedAt := time.Now().UTC().Add(-tc.age)
			payload, err := json.Marshal(Snapshot{
				FetchedAt: fetchedAt,
				Stale:     tc.storedStale,
				Providers: []Provider{{ID: "codex", Name: "Codex", Windows: []Window{{
					ID: "codex.primary", Key: "primary", Title: "5h",
					Forecast: &WindowForecast{ComputedAt: fetchedAt},
				}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveSnapshot(fetchedAt, payload); err != nil {
				t.Fatal(err)
			}
			rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", "secret-token", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			var got Snapshot
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Stale != tc.wantStale {
				t.Errorf("stale = %v, want %v", got.Stale, tc.wantStale)
			}
			if len(got.Providers) != 1 || len(got.Providers[0].Windows) != 1 {
				t.Fatalf("expected stored window, got %+v", got.Providers)
			}
			if hasForecast := got.Providers[0].Windows[0].Forecast != nil; hasForecast == tc.wantStale {
				t.Errorf("forecast present = %v, want %v", hasForecast, !tc.wantStale)
			}
		})
	}
}

func TestSnapshotOmitsExpiredWindowForecast(t *testing.T) {
	api, store := newTestAPI(t)
	fetchedAt := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)
	firstReset := fetchedAt.Add(time.Minute)
	secondReset := fetchedAt.Add(time.Hour)
	payload, err := json.Marshal(Snapshot{
		FetchedAt: fetchedAt,
		Providers: []Provider{{ID: "codex", Windows: []Window{
			{ID: "codex.primary", Key: "primary", UsedPercent: 30, RemainingPercent: 70, ResetsAt: &firstReset, Forecast: &WindowForecast{ComputedAt: fetchedAt}},
			{ID: "codex.secondary", Key: "secondary", UsedPercent: 60, RemainingPercent: 40, ResetsAt: &secondReset, Forecast: &WindowForecast{ComputedAt: fetchedAt}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSnapshot(fetchedAt, payload); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, api, http.MethodGet, "/v1/snapshot", api.cfg.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Stale {
		t.Fatal("snapshot should remain fresh")
	}
	if len(got.Providers) != 1 || len(got.Providers[0].Windows) != 2 {
		t.Fatal("expected both stored usage windows")
	}
	for i, w := range got.Providers[0].Windows {
		wantUsed := float64(30 * (i + 1))
		if w.UsedPercent != wantUsed || w.RemainingPercent != 100-wantUsed {
			t.Errorf("window %d usage changed", i)
		}
		if (w.Forecast != nil) != (i == 1) {
			t.Errorf("window %d forecast present = %v, want %v", i, w.Forecast != nil, i == 1)
		}
	}
}

func TestReadinessPollAndSnapshotFreshness(t *testing.T) {
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"future", -30 * time.Minute, "fail"},
		{"zero age", 0, "pass"},
		{"exactly fresh limit", 10 * time.Minute, "pass"},
		{"expired", 10*time.Minute + time.Second, "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, store := newTestAPI(t)
			at := now.Add(-tc.age)
			api.RecordPollOutcome(PollResult{PolledAt: at, Success: true})
			payload, err := json.Marshal(Snapshot{FetchedAt: at})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveSnapshot(at, payload); err != nil {
				t.Fatal(err)
			}
			result, err := api.readiness("phone", now)
			if err != nil {
				t.Fatal(err)
			}
			statuses := make(map[string]string)
			for _, check := range result.Checks {
				statuses[check.ID] = check.Status
			}
			for _, id := range []string{"collector", "snapshot"} {
				if statuses[id] != tc.want {
					t.Errorf("%s status = %q, want %q", id, statuses[id], tc.want)
				}
			}
		})
	}
}

func TestDeviceRegistrationAcceptsValidHex(t *testing.T) {
	api, store := newTestAPI(t)
	alert := strings.Repeat("aB09", 16)
	widget := strings.Repeat("Cd12", 32)
	body := fmt.Sprintf(`{"deviceID":"phone","apnsToken":%q,"widgetToken":%q}`, alert, widget)
	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", []byte(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("registration status=%d", rec.Code)
	}
	got, found, err := store.GetDevice("phone")
	if err != nil || !found || got.APNsToken != alert || got.WidgetToken != widget {
		t.Fatal("valid tokens were not stored")
	}
	rec = doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", []byte(`{"deviceID":"phone","apnsToken":"","widgetToken":null}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status=%d", rec.Code)
	}
	got, found, err = store.GetDevice("phone")
	if err != nil || !found || got.APNsToken != "" || got.WidgetToken != widget {
		t.Fatal("clear or preserve semantics changed")
	}
}

func TestDeviceRegistrationRejectsMalformedTokensWithoutDisclosure(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	for _, field := range []string{"apnsToken", "widgetToken"} {
		for _, tc := range []struct {
			name, token string
		}{
			{"non_hex", "DUMMY_TOKEN_SENTINEL"},
			{"odd_length", "abc"},
			{"whitespace", "ab cd"},
			{"too_long", strings.Repeat("ab", 513)},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				api, store := newTestAPI(t)
				logs.Reset()
				body := fmt.Sprintf(`{"deviceID":"phone",%q:%q}`, field, tc.token)
				rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", []byte(body))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("registration status=%d, want 400", rec.Code)
				}
				if strings.Contains(rec.Body.String(), tc.token) || strings.Contains(logs.String(), tc.token) {
					t.Fatal("rejected token disclosed")
				}
				if _, found, err := store.GetDevice("phone"); err != nil || found {
					t.Fatal("malformed registration reached storage")
				}
			})
		}
	}
}

func TestDeviceRegistrationStorageErrorDoesNotDiscloseToken(t *testing.T) {
	api, store := newTestAPI(t)
	token := strings.Repeat("deadbeef", 8)
	// A database error containing the dummy token must not cross the API boundary.
	if _, err := store.db.Exec(`CREATE TRIGGER reject_device BEFORE INSERT ON devices BEGIN SELECT RAISE(ABORT, '` + token + `'); END`); err != nil {
		t.Fatal("failed to install test trigger")
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	body := fmt.Sprintf(`{"deviceID":"phone","apnsToken":%q}`, token)
	rec := doRequest(t, api, http.MethodPost, "/v1/devices", "secret-token", []byte(body))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("registration status=%d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), token) || strings.Contains(logs.String(), token) {
		t.Fatal("storage error disclosed token")
	}
}

func TestReadinessDeliveryTestAge(t *testing.T) {
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	api, store := newTestAPI(t)
	if err := store.UpsertDevice("phone", "alert", "widget"); err != nil {
		t.Fatal(err)
	}
	device, found, err := store.GetDevice("phone")
	if err != nil || !found {
		t.Fatalf("device not found: %v", err)
	}
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"clock rollback", -time.Hour, "fail"},
		{"future by one nanosecond", -time.Nanosecond, "fail"},
		{"zero age", 0, "pass"},
		{"exactly fifteen minutes", 15 * time.Minute, "pass"},
		{"expired by one nanosecond", 15*time.Minute + time.Nanosecond, "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := store.SaveDeviceTestResult(device, DeviceTestResult{
				DeviceID: device.DeviceID, AttemptedAt: now.Add(-tc.age),
				AlertAttempted: true, AlertAccepted: true,
				WidgetAttempted: true, WidgetAccepted: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := api.readiness(device.DeviceID, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range result.Checks {
				if check.ID == "delivery_test" {
					if check.Status != tc.want {
						t.Fatalf("delivery test status = %s, want %s", check.Status, tc.want)
					}
					return
				}
			}
			t.Fatal("delivery test check missing")
		})
	}
}

func TestReadinessChecksStoredSchemaVersion(t *testing.T) {
	for _, version := range []int{CurrentSchemaVersion - 1, CurrentSchemaVersion, CurrentSchemaVersion + 1} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			api, store := newTestAPI(t)
			if _, err := store.db.Exec("UPDATE schema_migrations SET version = ?", version); err != nil {
				t.Fatal(err)
			}
			result, err := api.readiness("phone", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range result.Checks {
				if check.ID != "database" {
					continue
				}
				if version == CurrentSchemaVersion {
					if check.Status != "pass" || check.Detail != fmt.Sprintf("Schema %d is available", version) {
						t.Fatalf("current database check=%+v", check)
					}
				} else if check.Status != "fail" || check.Detail != "Database check failed" {
					t.Fatalf("mismatched database check=%+v", check)
				}
				return
			}
			t.Fatal("database check missing")
		})
	}
}

func TestReadinessRejectsStoredInvalidDeviceTokensWithoutDisclosure(t *testing.T) {
	const invalid = "not-a-token"
	api, store := newTestAPI(t)
	api.cfg.APNsKeyPath = "test-key"
	api.cfg.APNsKeyID = "kid"
	api.cfg.APNsTeamID = "team"
	api.cfg.APNsBundleID = "app"
	api.SetNotifier(&apnsClient{})
	if err := store.UpsertDevice("phone", invalid, invalid); err != nil {
		t.Fatal(err)
	}
	test := doRequest(t, api, http.MethodPost, "/v1/readiness/phone/test", "secret-token", nil)
	if test.Code != http.StatusOK || strings.Contains(test.Body.String(), invalid) {
		t.Fatal("unexpected readiness test response or token disclosure")
	}
	stored, found, err := store.LatestDeviceTestResult("phone")
	if err != nil || !found || !stored.AlertAttempted || !stored.WidgetAttempted ||
		stored.AlertAccepted || stored.WidgetAccepted || stored.Detail != "alert: invalid device token; widget: invalid device token" {
		t.Fatal("expected fixed categories in stored readiness test result")
	}
	rec := doRequest(t, api, http.MethodGet, "/v1/readiness/phone", "secret-token", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), invalid) {
		t.Fatal("unexpected readiness response or token disclosure")
	}
	var result ReadinessResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	invalidChecks := 0
	for _, check := range result.Checks {
		if check.ID == "alert_token" || check.ID == "widget_token" {
			if check.Status != "fail" || check.Detail != "invalid device token" {
				t.Fatal("expected fixed invalid device token category")
			}
			invalidChecks++
		}
	}
	if result.Ready || invalidChecks != 2 {
		t.Fatal("expected both invalid tokens to fail readiness")
	}
}

func TestForcePollEventFailurePreservesFreshSnapshot(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	api := poller.api
	api.SetPoller(poller)
	seed := poller.PollNow(context.Background())
	if !seed.Success {
		t.Fatalf("seed poll failed: %+v", seed)
	}
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		body := strings.ReplaceAll(strings.ReplaceAll(crossUsageBody, `"used":42`, `"used":43`), `"utilization":0.42`, `"utilization":0.43`)
		return testHTTPResponse(http.StatusOK, body), nil
	})}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_window_state BEFORE INSERT ON window_state BEGIN SELECT RAISE(ABORT, 'event transaction failed'); END`); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, api, http.MethodPost, "/v1/poll", "x", nil)
	var result pollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadGateway || result.OK || result.Success || !result.SnapshotChanged ||
		!strings.Contains(result.Error, "event transaction failed") {
		t.Errorf("expected failed poll with changed snapshot; got %d: %+v", rec.Code, result)
	}

	snapshot := latestSnap(t, store)
	if snapshot.Stale || !snapshot.FetchedAt.Equal(result.PolledAt) || !snapshot.FetchedAt.After(seed.PolledAt) ||
		snapshot.Providers[0].Windows[0].UsedPercent != 43 {
		t.Errorf("expected newly persisted fresh usage: %+v", snapshot)
	}
	rec = doRequest(t, api, http.MethodGet, "/v1/snapshot", "x", nil)
	var served Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &served); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || served.Stale || !served.FetchedAt.Equal(snapshot.FetchedAt.Truncate(time.Second)) || served.Providers[0].Windows[0].UsedPercent != 43 {
		t.Errorf("expected fresh snapshot via API; got %d: %+v", rec.Code, served)
	}

	rec = doRequest(t, api, http.MethodGet, "/v1/health", "x", nil)
	var health healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || health.Collector.Status != "degraded" || health.Upstream ||
		health.Collector.ConsecutiveFailures != 1 || !strings.Contains(health.Collector.LastError, "event transaction failed") ||
		health.LastSuccessAt == nil || !health.LastSuccessAt.Equal(seed.PolledAt) {
		t.Errorf("expected notification processing failure in health; got %d: %+v", rec.Code, health.Collector)
	}
	if health.Collector.LastChangedAt == nil || !health.Collector.LastChangedAt.Equal(result.PolledAt) {
		t.Errorf("expected health to record snapshot change at %v; got %v", result.PolledAt, health.Collector.LastChangedAt)
	}
}
