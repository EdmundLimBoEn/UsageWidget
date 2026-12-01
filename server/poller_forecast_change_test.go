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
