package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"unicode"
)

func TestDispatchWidgetFailureLogsStoredDeviceIDAsSingleRecord(t *testing.T) {
	store := openTestStore(t)
	if err := store.UpsertDevice("phone\n\r\t\x1b\u0085", "", "widget"); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	notifier := terminalFailureNotifier{fail: func(string) error {
		return errors.New("delivery failed")
	}}
	result := NewPoller(store, nil, notifier, nil).dispatch(context.Background(), true)
	if result.Delivery.WidgetRefresh != (DeliveryCount{Attempted: 1, Failed: 1}) {
		t.Fatalf("unexpected delivery result: %+v", result)
	}
	record, ok := strings.CutSuffix(logs.String(), "\n")
	if !ok || strings.ContainsFunc(record, unicode.IsControl) {
		t.Fatalf("expected one log record without control characters: %q", logs.String())
	}
	if !strings.Contains(record, `poller: widget refresh to "phone\n\r\t\x1b\u0085": delivery failed`) {
		t.Fatalf("missing quoted device ID and failure: %q", record)
	}
}
