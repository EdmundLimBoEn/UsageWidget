package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCrossUsageClientFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"schema":"crossusage.limits.v1","providers":{},"errors":[]}`))
	}))
	defer srv.Close()

	c := NewCrossUsageHTTPClient(srv.URL)
	body, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(body) != `{"schema":"crossusage.limits.v1","providers":{},"errors":[]}` {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestCrossUsageClientFetchNonOKStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("boom"))
	}))
	defer srv.Close()

	c := NewCrossUsageHTTPClient(srv.URL)
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatalf("expected error for non-200 status")
	}
}

func TestCrossUsageCommandClientFetch(t *testing.T) {
	c := NewCrossUsageCommandClient(`echo {"schema":"crossusage.limits.v1"}`)
	body, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(body) != "{\"schema\":\"crossusage.limits.v1\"}\n" && string(body) != `{"schema":"crossusage.limits.v1"}` {
		t.Fatalf("unexpected body: %q", body)
	}
}

func TestCrossUsageCommandOverridePreservesArgs(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, want string
	}{
		{"executable only", "", "0\n"},
		{"explicit arguments", " probe cursor", "2\nprobe\ncursor\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := filepath.Join(t.TempDir(), "args")
			t.Setenv("CROSSUSAGE_TEST_ARGS_FILE", argsFile)
			binary := collectorScript(t, `printf '%s\n' "$#" > "$CROSSUSAGE_TEST_ARGS_FILE"
for arg in "$@"; do printf '%s\n' "$arg" >> "$CROSSUSAGE_TEST_ARGS_FILE"; done
printf '%s' '{"schema":"crossusage.limits.v1","providers":{},"errors":[]}'`)
			client := NewUsageSourceFromConfig(Config{CrossUsageCmd: binary + tc.suffix})
			body, err := client.Fetch(context.Background())
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if !looksLikeLimitsV1(body) {
				t.Fatal("expected limits response")
			}
			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal("fixture did not record arguments")
			}
			if string(args) != tc.want {
				t.Fatalf("recorded arguments = %q, want %q", args, tc.want)
			}
		})
	}
}

func TestCrossUsageCommandClientFetchError(t *testing.T) {
	c := NewCrossUsageCommandClient("false")
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatalf("expected error for failing command")
	}
}

func TestCrossUsageBinaryClientSupportsPathsWithSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CrossUsage Test")
	script := `#!/bin/sh
if [ "$1" != "limits" ]; then exit 2; fi
printf '%s' '{"schema":"crossusage.limits.v1","providers":{"codex":{"displayName":"Codex","resources":{"session":{"unit":"percent","used":10,"limit":100,"utilization":0.1,"label":"Session"}}}},"errors":[]}'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := NewCrossUsageBinaryClient(path)
	body, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !looksLikeLimitsV1(body) {
		t.Fatalf("unexpected body: %q", body)
	}
}

func TestCrossUsageErrorsRedactedInPollAPI(t *testing.T) {
	diagnostic := "diagnostic-marker " + strings.Repeat("x", 500) + " tail-marker"
	httpClient := &CrossUsageClient{URL: "http://collector/usage", httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusBadGateway, diagnostic), nil
	})}}
	binary := collectorScript(t, "printf '%s ' \"$1\" >&2; printf '%s' '"+diagnostic+"' >&2; exit 1")
	for _, tc := range []struct {
		name     string
		client   *CrossUsageClient
		category string
	}{
		{"command", &CrossUsageClient{Cmd: []string{binary, "argument-marker"}}, "command failed"},
		{"binary", NewCrossUsageBinaryClient(binary), "command failed"},
		{"http status", httpClient, "unexpected HTTP status"},
		{"invalid URL", NewCrossUsageHTTPClient("http://invalid%url/credential-marker"), "build request failed"},
		{"transport", &CrossUsageClient{URL: "http://example.invalid/credential-marker", httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("transport credential-marker")
		})}}, "fetch failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			api, store := newTestAPI(t)
			poller := NewPoller(store, tc.client, noopNotifier{}, api)
			api.SetPoller(poller)
			rec := doRequest(t, api, http.MethodPost, "/v1/poll", "secret-token", nil)
			var got pollResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadGateway || got.Error != "crossusage: "+tc.category {
				t.Fatalf("expected fixed error category %q", tc.category)
			}
			for _, forbidden := range []string{"argument-marker", "credential-marker", "diagnostic-marker", "tail-marker", binary} {
				if strings.Contains(logs.String(), forbidden) || strings.Contains(rec.Body.String(), forbidden) {
					t.Fatal("sensitive diagnostic in log or poll response")
				}
			}
			if tc.category == "command failed" || tc.category == "unexpected HTTP status" {
				if !strings.Contains(logs.String(), "crossusage: "+tc.category) {
					t.Fatal("missing safe diagnostic category")
				}
			}
		})
	}
}

func TestCrossUsageRedactedDiagnosticsPreserveRetryClassification(t *testing.T) {
	const sentinel = "dummy-sensitive-marker"
	for _, tc := range []struct {
		diagnostic string
		retry      bool
	}{
		{"connection timeout", true},
		{"rate limit: connection timeout", false},
		{"authentication failed", false},
		{"unknown plugin", false},
	} {
		for _, catalog := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/catalog=%t", tc.diagnostic, catalog), func(t *testing.T) {
				binary := collectorScript(t, "echo '"+sentinel+" "+tc.diagnostic+"' >&2; exit 1")
				client := NewCrossUsageBinaryClient(binary)
				if !catalog {
					client.Cmd = append(client.Cmd, "probe")
				}
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previous)
				_, err := client.Fetch(context.Background())
				if err == nil || isRetryablePollError(err) != tc.retry {
					t.Fatal("unexpected retry classification")
				}
				if strings.Contains(err.Error(), sentinel) || strings.Contains(logs.String(), sentinel) || !strings.Contains(logs.String(), "crossusage: command failed") {
					t.Fatal("expected only safe diagnostics")
				}
			})
		}
	}
	for _, status := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout, http.StatusBadGateway, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := &CrossUsageClient{URL: "http://collector/usage", httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return testHTTPResponse(status, sentinel+" connection timeout"), nil
			})}}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			_, err := client.Fetch(context.Background())
			if err == nil || isRetryablePollError(err) != (status == 408 || status == 504) {
				t.Fatal("unexpected HTTP retry classification")
			}
			if strings.Contains(err.Error(), sentinel) || strings.Contains(logs.String(), sentinel) || !strings.Contains(logs.String(), "unexpected HTTP status") {
				t.Fatal("expected only safe diagnostics")
			}
		})
	}
}

func TestExplicitCommandPollDeadline(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	binary := collectorScript(t, "printf '%s' '"+crossUsageBody+"'; if [ \"$1\" = wait ]; then sleep 30; fi")
	client := &CrossUsageClient{Cmd: []string{binary, "complete"}}
	store := openTestStore(t)
	poller := NewPoller(store, client, noopNotifier{}, nil)

	seed := poller.pollOnceUnlocked(context.Background())
	if !seed.Success {
		t.Fatalf("successful command did not poll: %+v", seed)
	}
	fresh := latestSnap(t, store)
	if fresh.Stale || !fresh.FetchedAt.Equal(seed.PolledAt) {
		t.Fatalf("successful command did not persist a fresh snapshot: %+v", fresh)
	}

	client.Cmd[1] = "wait"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := poller.pollOnceUnlocked(ctx)
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("expected collection deadline, got %v", ctx.Err())
	}
	if result.Success || !result.retryable || result.Error != "crossusage: command failed" {
		t.Errorf("deadline-canceled command reported unexpected result: %+v", result)
	}
	stale := latestSnap(t, store)
	if !stale.Stale || !stale.FetchedAt.Equal(fresh.FetchedAt) {
		t.Errorf("deadline-canceled command replaced the last fresh snapshot: %+v", stale)
	}
}
