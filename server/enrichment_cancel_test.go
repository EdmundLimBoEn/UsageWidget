package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParentCancellationDuringDevinEnrichment(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "synthetic-key")
	binary := collectorScript(t, "printf '%s' '"+crossUsageBody+"'")
	client := &CrossUsageClient{Cmd: []string{binary, "probe"}}

	for _, name := range []string{"fetch", "collector", "poll"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			previous := http.DefaultTransport
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				close(started)
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			defer func() { http.DefaultTransport = previous }()
			go func() {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
				}
			}()

			switch name {
			case "fetch":
				body, err := client.Fetch(ctx)
				if err == nil || body != nil {
					t.Fatalf("canceled fetch returned body=%s err=%v", body, err)
				}
			case "collector":
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/usage", nil).WithContext(ctx)
				NewCollectorWithArgs(binary, []string{"probe"}).Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusGatewayTimeout || rec.Header().Get("X-UsageWidget-Collected-At") != "" {
					t.Fatalf("canceled collection returned status=%d body=%s", rec.Code, rec.Body)
				}
			case "poll":
				store := openTestStore(t)
				poller := NewPoller(store, client, noopNotifier{}, nil)
				result := poller.pollOnceUnlocked(ctx)
				if result.Success {
					t.Error("canceled poll reported success")
				}
				if _, _, ok, err := store.LatestSnapshot(); err != nil || ok {
					t.Fatalf("canceled poll saved snapshot: ok=%v err=%v", ok, err)
				}
			}
		})
	}
}

func TestDevinOnlyTimeoutPreservesOtherProviders(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "synthetic-key")
	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})
	defer func() { http.DefaultTransport = previous }()
	binary := collectorScript(t, "printf '%s' '"+crossUsageBody+"'")
	client := &CrossUsageClient{Cmd: []string{binary, "probe"}}
	body, err := client.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	env, ok := limitsEnvelopeFromBody(body)
	if !ok || len(env.Providers["codex"].Resources) == 0 || len(env.Errors) != 1 || env.Errors[0].ProviderID != "devin" {
		t.Fatalf("expected partial response, got %s", body)
	}
}
