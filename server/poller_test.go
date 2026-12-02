package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func testHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const crossUsageBody = `{
  "schema": "crossusage.limits.v1",
  "providers": {
    "codex": {
      "displayName": "Codex",
      "resources": {
        "session": {"unit":"percent","used":42,"limit":100,"utilization":0.42,"resetsAt":"2026-07-17T20:00:00Z","label":"Session","windowSeconds":18000}
      }
    }
  },
  "errors": []
}`

func newPollerHarness(t *testing.T) (*Poller, *Store, *atomic.Bool, *CrossUsageClient) {
	t.Helper()
	store := openTestStore(t)
	healthy := &atomic.Bool{}
	healthy.Store(true)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(crossUsageBody))
	}))
	t.Cleanup(server.Close)

	client := NewCrossUsageHTTPClient(server.URL)
	api := NewAPI(Config{Token: "x"}, store, client)
	poller := NewPoller(store, client, noopNotifier{}, api)
	return poller, store, healthy, client
}

func latestSnap(t *testing.T, store *Store) Snapshot {
	t.Helper()
	_, payload, ok, err := store.LatestSnapshot()
	if err != nil || !ok {
		t.Fatalf("LatestSnapshot: ok=%v err=%v", ok, err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	return snapshot
}

func TestPollerSavesSnapshot(t *testing.T) {
	poller, store, _, _ := newPollerHarness(t)
	result := poller.PollNow(context.Background())
	if !result.Success {
		t.Fatalf("poll failed: %+v", result)
	}
	snapshot := latestSnap(t, store)
	if snapshot.Stale || len(snapshot.Providers) != 1 || snapshot.Providers[0].ID != "codex" {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
}

func TestPollerRejectsOlderLimitsReading(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	now := time.Now().UTC().Truncate(time.Second)
	observed := now.Add(-time.Minute)
	reset := now.Add(time.Hour)
	reading := func(at time.Time, used int) string {
		return fmt.Sprintf(`{"schema":"crossusage.limits.v1","generatedAt":%q,"providers":{"codex":{"resources":{"session":{"unit":"percent","used":%d,"limit":100,"resetsAt":%q}}}}}`, at.Format(time.RFC3339), used, reset.Format(time.RFC3339))
	}
	body := reading(observed, 30)
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusOK, body), nil
	})}
	if result := poller.PollNow(t.Context()); !result.Success {
		t.Fatalf("seed poll failed: %+v", result)
	}
	first := latestSnap(t, store)
	body = reading(observed.Add(-24*time.Hour), 95)
	if result := poller.PollNow(t.Context()); result.Success || result.Events != 0 || result.SnapshotChanged {
		t.Fatalf("older reading accepted: %+v", result)
	}
	if got := latestSnap(t, store); !got.FetchedAt.Equal(first.FetchedAt) || got.Providers[0].Windows[0].UsedPercent != 30 {
		t.Fatalf("older reading replaced snapshot: %+v", got)
	}
	if !first.FetchedAt.Equal(observed) {
		t.Fatalf("snapshot time = %v, want observation time %v", first.FetchedAt, observed)
	}
	var samples int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM window_samples").Scan(&samples); err != nil || samples != 1 {
		t.Fatalf("history samples = %d, err = %v; want one sample", samples, err)
	}
	body = reading(observed.Add(time.Second), 95)
	if result := poller.PollNow(t.Context()); !result.Success || result.Events == 0 {
		t.Fatalf("newer danger reading not processed: %+v", result)
	}
}

func TestPollerStaleFallback(t *testing.T) {
	poller, store, healthy, _ := newPollerHarness(t)
	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("seed poll failed: %+v", result)
	}
	fresh := latestSnap(t, store)

	healthy.Store(false)
	result := poller.PollNow(context.Background())
	if result.Success {
		t.Fatalf("failed upstream poll reported success: %+v", result)
	}
	stale := latestSnap(t, store)
	if !stale.Stale || len(stale.Providers) != len(fresh.Providers) || stale.Providers[0].ID != fresh.Providers[0].ID {
		t.Fatalf("expected stale previous snapshot, got %+v", stale)
	}
}

func TestPollerNormalizationErrorMarksStale(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("seed poll failed: %+v", result)
	}
	fresh := latestSnap(t, store)
	if fresh.Stale {
		t.Fatal("seed snapshot is stale")
	}

	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusOK, `{}`), nil
	})}
	result := poller.PollNow(context.Background())
	if result.Success || result.Error != "normalize: unrecognized CrossUsage payload" {
		t.Fatalf("expected normalization failure, got %+v", result)
	}
	stale := latestSnap(t, store)
	if !stale.Stale || !stale.FetchedAt.Equal(fresh.FetchedAt) ||
		len(stale.Providers) != 1 || stale.Providers[0].ID != "codex" {
		t.Fatalf("expected stale previous snapshot, got %+v", stale)
	}
}

func TestPollerPreservesLastKnownUsageForErroredProvider(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	responses := []string{
		`{"schema":"crossusage.limits.v1","providers":{"claude":{"resources":{"session":{"unit":"percent","used":25,"limit":100,"utilization":0.25,"windowSeconds":18000,"label":"Session"}}},"codex":{"resources":{"session":{"unit":"percent","used":10,"limit":100,"utilization":0.1,"windowSeconds":18000,"label":"Session"}}}}}`,
		`{"schema":"crossusage.limits.v1","providers":{"claude":{"resources":{}},"codex":{"resources":{"session":{"unit":"percent","used":20,"limit":100,"utilization":0.2,"windowSeconds":18000,"label":"Session"}}}},"errors":[{"providerId":"claude","message":"rate limited"}]}`,
	}
	request := 0
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		body := responses[request]
		request++
		return testHTTPResponse(http.StatusOK, body), nil
	})}

	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("first poll failed: %+v", result)
	}
	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("partial poll failed: %+v", result)
	}

	snapshot := latestSnap(t, store)
	byID := map[string]Provider{}
	for _, p := range snapshot.Providers {
		byID[p.ID] = p
	}
	claude := byID["claude_code"]
	if claude.ID != "claude_code" || !claude.Stale || claude.Error != "" || len(claude.Windows) != 1 || claude.Windows[0].UsedPercent != 25 {
		t.Fatalf("Claude last-known usage was not preserved: %+v", claude)
	}
	codex := byID["codex"]
	if codex.Stale || len(codex.Windows) != 1 || codex.Windows[0].UsedPercent != 20 {
		t.Fatalf("fresh Codex usage was not saved: %+v", codex)
	}
}

func TestPollerPreservesLastKnownUsageForStaleProvider(t *testing.T) {
	for _, tc := range []struct {
		name    string
		balance string
		want    int
	}{
		{"reported", `"credits":{"kind":"balance","unit":"credits","available":7}`, 7},
		{"zero", `"credits":{"kind":"balance","unit":"credits","available":0}`, 0},
		{"absent", "", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poller, store, _, client := newPollerHarness(t)
			responses := []string{
				`{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","used":25,"limit":100,"utilization":0.25,"windowSeconds":18000,"label":"Session","resetsAt":"RESET"},"credits":{"kind":"balance","unit":"credits","available":10}}},"claude":{"resources":{"session":{"unit":"percent","used":10,"limit":100,"utilization":0.1,"windowSeconds":18000,"label":"Session"}}}}}`,
				`{"schema":"crossusage.limits.v1","providers":{"codex":{"stale":true,"resources":{BALANCE}},"claude":{"resources":{"session":{"unit":"percent","used":20,"limit":100,"utilization":0.2,"windowSeconds":18000,"label":"Session"}}}},"errors":[]}`,
			}
			reset := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			request := 0
			client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				body := strings.ReplaceAll(responses[request], "RESET", reset)
				body = strings.ReplaceAll(body, "BALANCE", tc.balance)
				request++
				return testHTTPResponse(http.StatusOK, body), nil
			})}

			if result := poller.PollNow(context.Background()); !result.Success {
				t.Fatalf("first poll failed: %+v", result)
			}
			for _, provider := range latestSnap(t, store).Providers {
				if provider.ID == "codex" && (len(provider.Windows) != 1 || provider.Windows[0].Forecast == nil) {
					t.Fatal("seed Codex reading must have a forecast")
				}
			}
			if result := poller.PollNow(context.Background()); !result.Success {
				t.Fatalf("second poll failed: %+v", result)
			}

			byID := map[string]Provider{}
			for _, provider := range latestSnap(t, store).Providers {
				byID[provider.ID] = provider
			}
			codex := byID["codex"]
			if !codex.Stale || codex.Error != "" || len(codex.Windows) != 1 || codex.Windows[0].UsedPercent != 25 || codex.Windows[0].Forecast != nil {
				t.Fatalf("stale Codex reading was not preserved without forecast: %+v", codex)
			}
			if codex.Credits == nil || codex.Credits.AvailableCount != tc.want {
				t.Fatalf("saved Codex credits = %+v, want %d", codex.Credits, tc.want)
			}
			claude := byID["claude_code"]
			if claude.Stale || claude.Error != "" || len(claude.Windows) != 1 || claude.Windows[0].UsedPercent != 20 {
				t.Fatalf("healthy Claude reading was not updated: %+v", claude)
			}
		})
	}
}

func TestPollerDoesNotRestoreDroppedAPIProviders(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	responses := []string{
		`{"schema":"crossusage.limits.v1","providers":{"cursor":{"resources":{"total-usage":{"unit":"percent","used":10,"limit":100,"utilization":0.1,"windowSeconds":2592000,"label":"Total usage"}}},"openai":{"resources":{"session":{"unit":"percent","used":99,"limit":100,"utilization":0.99,"label":"API"}}}}}`,
		`{"schema":"crossusage.limits.v1","providers":{"cursor":{"resources":{"total-usage":{"unit":"percent","used":11,"limit":100,"utilization":0.11,"windowSeconds":2592000,"label":"Total usage"}}}},"errors":[{"providerId":"openai","message":"No available fetch strategy for openai."}]}`,
	}
	request := 0
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		body := responses[request]
		request++
		return testHTTPResponse(http.StatusOK, body), nil
	})}

	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("first poll failed: %+v", result)
	}
	if got := latestSnap(t, store); len(got.Providers) != 1 || got.Providers[0].ID != "cursor" {
		t.Fatalf("first snapshot leaked API provider: %+v", got.Providers)
	}
	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatalf("second poll failed: %+v", result)
	}
	got := latestSnap(t, store)
	if len(got.Providers) != 1 || got.Providers[0].ID != "cursor" || got.Providers[0].Windows[0].UsedPercent != 11 {
		t.Fatalf("openai came back or cursor broke: %+v", got.Providers)
	}
}

func TestPollerNoRepeatEventsOnDuplicate(t *testing.T) {
	poller, store, _, _ := newPollerHarness(t)
	seedWindow(t, store, "codex.session", 5, nil)

	first := poller.PollNow(context.Background())
	if !first.Success || first.Events < 1 {
		t.Fatalf("expected successful poll with events, got %+v", first)
	}
	snapshot := latestSnap(t, store)
	window := snapshot.Providers[0].Windows[0]
	key := eventKey("early", window.ID, window.ResetsAt)
	notified, err := store.EventNotified(key)
	if err != nil || !notified {
		t.Fatalf("event was not recorded: notified=%v err=%v", notified, err)
	}

	second := poller.PollNow(context.Background())
	if !second.Success || second.Events != 0 {
		t.Fatalf("duplicate poll emitted events: %+v", second)
	}
}

func TestPollerClassifiesHTTPProviderErrorsBeforePersistingSnapshot(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	const marker = "synthetic-provider-diagnostic"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","utilization":0.42}}}},"errors":[{"providerId":"claude","message":"authentication failed: `+marker+`"},{"providerId":"devin","message":"unexpected failure: `+marker+`"}]}`)
	}))
	defer srv.Close()
	store := openTestStore(t)
	poller := NewPoller(store, NewCrossUsageHTTPClient(srv.URL), noopNotifier{}, nil)
	if result := poller.PollNow(context.Background()); !result.Success {
		t.Fatal("partial poll failed")
	}
	_, payload, ok, err := store.LatestSnapshot()
	if err != nil || !ok || strings.Contains(string(payload), marker) {
		t.Fatal("expected persisted snapshot without diagnostic marker")
	}
	snap := latestSnap(t, store)
	byID := map[string]Provider{}
	for _, provider := range snap.Providers {
		byID[provider.ID] = provider
	}
	if byID["claude_code"].Error != "authentication required" || byID["devin"].Error != "provider request failed" ||
		len(byID["codex"].Windows) != 1 || byID["codex"].Windows[0].UsedPercent != 42 {
		t.Fatal("expected classified errors and intact successful usage")
	}
}

func TestDispatchRefreshesWidgetWhenAlertPreparationFails(t *testing.T) {
	store := openTestStore(t)
	notifier := &recordingNotifier{}
	poller := NewPoller(store, nil, notifier, nil)
	seedMalformedPendingAlert(t, store)
	snapshot, err := Normalize([]byte(crossUsageBody), 5, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	changed := poller.snapshotChanged(snapshot)
	if !changed {
		t.Fatal("expected changed snapshot")
	}
	if err := store.SaveSnapshotWithForecasts(&snapshot); err != nil {
		t.Fatal(err)
	}

	result := poller.dispatch(context.Background(), changed)
	if len(notifier.alerts) != 0 || notifier.widgets != 1 {
		t.Fatalf("alerts=%d widgets=%d", len(notifier.alerts), notifier.widgets)
	}
	if result.Status != DeliveryWarning || result.Detail != "could not load pending alerts" ||
		result.Delivery.WidgetRefresh.Succeeded != 1 {
		t.Fatalf("delivery=%+v", result)
	}
	if phase := result.WidgetPhase; phase.Status != DeliveryOK || phase.Detail != "" ||
		phase.Count != (DeliveryCount{Attempted: 1, Succeeded: 1}) {
		t.Fatalf("widget phase=%+v", phase)
	}
}

func TestPollRefreshesWidgetWhenEventProcessingFails(t *testing.T) {
	poller, store, _, _ := newPollerHarness(t)
	notifier := &recordingNotifier{}
	poller.notifier = notifier
	seedMalformedPendingAlert(t, store)

	result := poller.PollNow(context.Background())
	if result.Success || !strings.Contains(result.Error, "malformed JSON") || !result.SnapshotChanged || result.Events != 0 {
		t.Fatalf("expected changed snapshot and event processing error: %+v", result)
	}
	if len(notifier.alerts) != 0 || notifier.widgets != 1 {
		t.Fatalf("alerts=%d widgets=%d", len(notifier.alerts), notifier.widgets)
	}
	if snapshot := latestSnap(t, store); snapshot.Stale || !snapshot.FetchedAt.Equal(result.PolledAt) || len(snapshot.Providers) != 1 {
		t.Fatalf("expected saved snapshot: %+v", snapshot)
	}
	rec := doRequest(t, poller.api, http.MethodGet, "/v1/health", "x", nil)
	var health healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	got := health.WidgetDelivery
	if rec.Code != http.StatusOK || got.Status != "ok" || got.Attempted != 1 ||
		got.Succeeded != 1 || got.Failed != 0 || got.LastError != "" || got.LastAttemptAt == nil {
		t.Fatalf("unexpected widget health: HTTP %d %+v", rec.Code, got)
	}
}

func seedMalformedPendingAlert(t *testing.T, store *Store) {
	t.Helper()
	if err := store.UpsertDevice("phone", "alert", "widget"); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueueAlert(Event{Key: "pending"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE pending_alerts SET payload = ?", "{"); err != nil {
		t.Fatal(err)
	}
}
