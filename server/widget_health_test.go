package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

type widgetHealthNotifier struct {
	alertErr, widgetErr error
	alerts, widgets     int
	cancel              context.CancelFunc
}

func (n *widgetHealthNotifier) SendAlert(context.Context, string, Event) error {
	n.alerts++
	return n.alertErr
}

func (n *widgetHealthNotifier) SendWidgetRefresh(context.Context, string) error {
	n.widgets++
	if n.cancel != nil {
		n.cancel()
	}
	return n.widgetErr
}

func TestHealthReportsWidgetPhase(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		alertErr, widgetErr       error
		wantStatus, wantDetail    string
		wantSucceeded, wantFailed int
	}{
		{"alert fails", errors.New("alert failure"), nil, "ok", "", 1, 0},
		{"widget fails", nil, errors.New("widget failure"), "warning", "1 of 1 deliveries failed", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poller, store, _, _ := newPollerHarness(t)
			notifier := &widgetHealthNotifier{alertErr: tc.alertErr, widgetErr: tc.widgetErr}
			poller.notifier = notifier
			if err := store.UpsertDevice("phone", "alert", "widget"); err != nil {
				t.Fatal(err)
			}
			if err := store.enqueueAlert(Event{Key: "pending", Type: "credits_increase", ProviderID: "codex"}); err != nil {
				t.Fatal(err)
			}
			if result := poller.PollNow(context.Background()); !result.Success || !result.SnapshotChanged {
				t.Fatalf("poll failed: %+v", result)
			}
			if notifier.alerts != 1 || notifier.widgets != 1 {
				t.Fatalf("expected one alert and one widget, got %d and %d", notifier.alerts, notifier.widgets)
			}
			rec := doRequest(t, poller.api, http.MethodGet, "/v1/health", "x", nil)
			var health healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			got := health.WidgetDelivery
			if rec.Code != http.StatusOK || got.Status != tc.wantStatus || got.Attempted != 1 ||
				got.Succeeded != tc.wantSucceeded || got.Failed != tc.wantFailed || got.LastError != tc.wantDetail || got.LastAttemptAt == nil {
				t.Fatalf("unexpected widget health: HTTP %d %+v", rec.Code, got)
			}
		})
	}
}

func TestHealthReportsWidgetPreparationAndSkippedPhase(t *testing.T) {
	for _, name := range []string{"disabled", "no widget token", "list devices fails"} {
		t.Run(name, func(t *testing.T) {
			poller, store, _, _ := newPollerHarness(t)
			notifier := &widgetHealthNotifier{alertErr: errors.New("alert failure")}
			poller.notifier = notifier
			widgetToken := "widget"
			if name == "no widget token" {
				widgetToken = ""
			}
			if err := store.UpsertDevice("phone", "alert", widgetToken); err != nil {
				t.Fatal(err)
			}
			if err := store.enqueueAlert(Event{Key: "pending", Type: "credits_increase", ProviderID: "codex"}); err != nil {
				t.Fatal(err)
			}
			wantStatus, wantDetail := "skipped", "no eligible APNs tokens"
			switch name {
			case "disabled":
				poller.notifier = noopNotifier{}
				wantDetail = "APNs disabled"
			case "list devices fails":
				if _, err := store.db.Exec("UPDATE devices SET updated_at = 'invalid'"); err != nil {
					t.Fatal(err)
				}
				_, err := store.ListDevices()
				if err == nil {
					t.Fatal("expected device preparation error")
				}
				wantStatus, wantDetail = "warning", truncateDiagnostic(err.Error(), 180)
			}
			if result := poller.PollNow(context.Background()); !result.Success || !result.SnapshotChanged {
				t.Fatalf("poll failed: %+v", result)
			}
			rec := doRequest(t, poller.api, http.MethodGet, "/v1/health", "x", nil)
			var health healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			got := health.WidgetDelivery
			if rec.Code != http.StatusOK || got.Status != wantStatus || got.Attempted != 0 ||
				got.Succeeded != 0 || got.Failed != 0 || got.LastError != wantDetail || got.LastAttemptAt == nil {
				t.Fatalf("unexpected widget health: HTTP %d %+v", rec.Code, got)
			}
		})
	}
}

func TestHealthReportsInterruptedWidgetPhase(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		cancelBeforeDispatch bool
		wantAttempts         int
	}{
		{"after first success", false, 1},
		{"before first send", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poller, store, _, _ := newPollerHarness(t)
			for _, device := range []string{"phone", "tablet"} {
				if err := store.UpsertDevice(device, "", device+"-widget"); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			notifier := &widgetHealthNotifier{cancel: cancel}
			poller.notifier = notifier
			if tc.cancelBeforeDispatch {
				cancel()
			}
			result := poller.dispatch(ctx, true)
			poller.api.RecordWidgetDelivery(result.WidgetPhase)
			rec := doRequest(t, poller.api, http.MethodGet, "/v1/health", "x", nil)
			var health healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			got := health.WidgetDelivery
			wantDetail := fmt.Sprintf("widget delivery interrupted: %d unattempted", 2-tc.wantAttempts)
			if rec.Code != http.StatusOK || got.Status != "warning" || got.LastError != wantDetail ||
				got.Attempted != tc.wantAttempts || got.Succeeded != tc.wantAttempts || got.Failed != 0 ||
				notifier.widgets != tc.wantAttempts || got.LastAttemptAt == nil {
				t.Fatalf("unexpected widget health: HTTP %d %+v (notifier calls: %d)", rec.Code, got, notifier.widgets)
			}
		})
	}
}
