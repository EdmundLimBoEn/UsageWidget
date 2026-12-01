package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPollerForecastDoesNotTriggerDuplicateWidgetDelivery(t *testing.T) {
	poller, store, _, client := newPollerHarness(t)
	notifier := &recordingNotifier{}
	poller.notifier = notifier
	if err := store.UpsertDevice("phone", "", "widget"); err != nil {
		t.Fatal(err)
	}

	body := strings.ReplaceAll(crossUsageBody, "2026-07-17T20:00:00Z", time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	responses := []string{
		body,
		body,
		strings.ReplaceAll(strings.ReplaceAll(body, "used\":42", "used\":43"), "0.42", "0.43"),
	}
	request := 0
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		response := responses[request]
		request++
		return testHTTPResponse(http.StatusOK, response), nil
	})}

	for i, wantChanged := range []bool{true, false, true} {
		result := poller.PollNow(context.Background())
		if !result.Success || result.SnapshotChanged != wantChanged {
			t.Fatalf("poll %d: expected changed=%t, got %+v", i+1, wantChanged, result)
		}
		if got := latestSnap(t, store).Providers[0].Windows[0].Forecast; got == nil {
			t.Fatalf("poll %d: missing persisted forecast", i+1)
		}
		wantWidgets := []int{1, 1, 2}[i]
		if notifier.widgets != wantWidgets {
			t.Fatalf("poll %d: widget deliveries=%d, want %d", i+1, notifier.widgets, wantWidgets)
		}
	}
}

func TestPollerRecoveryRefreshesWidget(t *testing.T) {
	poller, store, healthy, client := newPollerHarness(t)
	notifier := &recordingNotifier{}
	poller.notifier = notifier
	if err := store.UpsertDevice("phone", "", "widget"); err != nil {
		t.Fatal(err)
	}
	body := strings.ReplaceAll(crossUsageBody, "2026-07-17T20:00:00Z", time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	client.httpClient = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if !healthy.Load() {
			return testHTTPResponse(http.StatusInternalServerError, "boom"), nil
		}
		return testHTTPResponse(http.StatusOK, body), nil
	})}

	for _, step := range []struct {
		name             string
		healthy, changed bool
		widgets          int
	}{
		{"initial", true, true, 1},
		{"failure", false, false, 1},
		{"recovery", true, true, 2},
		{"identical", true, false, 2},
	} {
		healthy.Store(step.healthy)
		result := poller.PollNow(context.Background())
		if result.Success != step.healthy || result.SnapshotChanged != step.changed {
			t.Fatalf("%s: unexpected poll result: %+v", step.name, result)
		}
		snapshot := latestSnap(t, store)
		if snapshot.Stale == step.healthy || (snapshot.Providers[0].Windows[0].Forecast != nil) != step.healthy {
			t.Fatalf("%s: unexpected stale or forecast state", step.name)
		}
		if notifier.widgets != step.widgets {
			t.Fatalf("%s: widget deliveries=%d, want %d", step.name, notifier.widgets, step.widgets)
		}
	}
}
