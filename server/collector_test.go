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

func collectorScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "crossusage-test")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCollectorReturnsValidCLIJSON(t *testing.T) {
	binary := collectorScript(t, `printf '{"schema":"crossusage.limits.v1","providers":{"claude":{"displayName":"Claude","resources":{}}},"errors":[]}'`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/usage", nil)
	NewCollectorWithArgs(binary, []string{"probe"}).Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"claude"`) {
		t.Fatalf("unexpected response %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-UsageWidget-Collected-At") == "" {
		t.Fatal("missing collection timestamp")
	}
}

func TestCollectorReturnsPartialJSONWhenCLIExitsNonZero(t *testing.T) {
	binary := collectorScript(t, `printf '{"schema":"crossusage.limits.v1","providers":{"codex":{"displayName":"Codex","resources":{}}},"errors":[{"providerId":"claude","message":"No available fetch strategy for claude."}]}'; exit 1`)
	rec := httptest.NewRecorder()
	NewCollectorWithArgs(binary, []string{"probe"}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authentication required"`) {
		t.Fatalf("unexpected partial response %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCollectorClassifiesRateLimitAndRejectsOtherRoutes(t *testing.T) {
	binary := collectorScript(t, `echo 'usage CLI overloaded / rate limited' >&2; exit 1`)
	handler := NewCollectorWithArgs(binary, []string{"probe"}).Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "rate limited") {
		t.Fatalf("unexpected failure %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/usage", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

func TestCollectorTimesOutAndRejectsInvalidJSON(t *testing.T) {
	timeoutBinary := collectorScript(t, `sleep 2 & wait`)
	collector := NewCollectorWithArgs(timeoutBinary, []string{"sleep"})
	collector.Timeout = 10 * time.Millisecond
	started := time.Now()
	rec := httptest.NewRecorder()
	collector.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected timeout, got %d: %s", rec.Code, rec.Body.String())
	}
	if time.Since(started) > time.Second {
		t.Fatalf("collector did not terminate the command process group promptly")
	}

	invalidBinary := collectorScript(t, `printf 'not-json'`)
	rec = httptest.NewRecorder()
	NewCollectorWithArgs(invalidBinary, []string{"probe"}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected invalid JSON failure, got %d", rec.Code)
	}
}

func TestRetryablePollErrorSkipsRateLimits(t *testing.T) {
	if retryablePollError("collector rate limited") {
		t.Fatal("rate limits must wait for the normal cadence")
	}
	if !retryablePollError("dial unix: connect: no such file") {
		t.Fatal("transport failures should receive one retry")
	}
}

func TestExtractJSONDocument(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"object", "  {\"a\":[1,2]}  ", "{\"a\":[1,2]}"},
		{"diagnostics", "warning\n{\"a\":1}\nfinished", "{\"a\":1}"},
		{"array", "warning\n[1,{\"a\":2}]\nfinished", "[1,{\"a\":2}]"},
		{"multiple documents", "{} []", "{}"},
		{"scalar", "true", "true"},
		{"empty", "", ""},
		{"truncated", "{\"a\":\"unfinished", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractJSONDocument([]byte(tc.input))
			if ok != (tc.want != "") || string(got) != tc.want {
				t.Fatalf("got %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

func TestExtractJSONDocumentLargeTruncatedString(t *testing.T) {
	raw := []byte("{\"value\":\"" + strings.Repeat("x", 4*1024*1024-10))
	done := make(chan bool, 1)
	go func() {
		_, ok := extractJSONDocument(raw)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("accepted truncated JSON")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parsing a 4 MiB truncated string exceeded two seconds")
	}
}

func TestCollectorRedactsCommandDiagnostics(t *testing.T) {
	const sentinel = "dummy-sensitive-marker"
	for _, tc := range []struct {
		name, diagnostic, want string
		args                   []string
	}{
		{"explicit", "unexpected failure", "collector command failed", []string{"probe"}},
		{"explicit rate limit", "rate limited", "collector rate limited", []string{"probe"}},
		{"explicit authentication", "authentication failed", "collector authentication required", []string{"probe"}},
		{"catalog", "unexpected failure", "crossusage: command failed", nil},
		{"catalog unknown plugin", "unknown plugin", "crossusage: unknown plugin", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := collectorScript(t, "echo '"+sentinel+" "+tc.diagnostic+"' >&2; exit 1")
			rec := httptest.NewRecorder()
			NewCollectorWithArgs(binary, tc.args).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
			if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != tc.want || strings.Contains(rec.Body.String(), sentinel) {
				t.Fatal("expected only the safe failure category")
			}
		})
	}
}

func TestCollectorCommandRetainsOnlyBoundedStreams(t *testing.T) {
	const stdoutTail = "dummy-stdout-past-bound"
	const stderrTail = "dummy-stderr-past-bound"
	binary := collectorScript(t, fmt.Sprintf(
		"exec 3>&2; dd if=/dev/zero bs=1024 count=%d 2>/dev/null; printf '%s'; dd if=/dev/zero bs=1024 count=%d 2>/dev/null >&3; printf '%s' >&3",
		collectorMaxResponseBytes/1024, stdoutTail, collectorMaxResponseBytes/1024, stderrTail))
	stdout, stderr, err := runCollectorCommand(context.Background(), binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, stream := range []struct {
		name   string
		output collectorOutput
		tail   string
	}{
		{"stdout", stdout, stdoutTail},
		{"stderr", stderr, stderrTail},
	} {
		t.Run(stream.name, func(t *testing.T) {
			retained := stream.output.Bytes()
			if !stream.output.overflow || len(retained) != collectorMaxResponseBytes {
				t.Fatalf("expected overflow and exactly %d retained bytes, got %d", collectorMaxResponseBytes, len(retained))
			}
			if bytes.Contains(retained[:cap(retained)], []byte(stream.tail)) {
				t.Fatal("output past the bound was retained")
			}
		})
	}
}

func TestCollectorOversizedCommandsKeepDiagnosticsRedacted(t *testing.T) {
	const tail = "dummy-past-bound-marker"
	for _, tc := range []struct {
		name, script, want string
		args               []string
		status             int
	}{
		{"stdout", "printf '{}'; dd if=/dev/zero bs=1024 count=%d 2>/dev/null; printf '%s'", "collector response too large", []string{"probe"}, http.StatusBadGateway},
		{"stderr", "exec 3>&2; printf 'rate limited' >&2; dd if=/dev/zero bs=1024 count=%d 2>/dev/null >&3; printf '%s' >&2; exit 1", "collector rate limited", []string{"probe"}, http.StatusServiceUnavailable},
		{"catalog stdout", "printf '{}'; dd if=/dev/zero bs=1024 count=%d 2>/dev/null; printf '%s'", "crossusage: response too large", nil, http.StatusServiceUnavailable},
		{"catalog stderr", "exec 3>&2; printf 'unknown plugin' >&2; dd if=/dev/zero bs=1024 count=%d 2>/dev/null >&3; printf '%s' >&2; exit 1", "crossusage: unknown plugin", nil, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			binary := collectorScript(t, fmt.Sprintf(tc.script, collectorMaxResponseBytes/1024, tail))
			rec := httptest.NewRecorder()
			NewCollectorWithArgs(binary, tc.args).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
			if rec.Code != tc.status || strings.TrimSpace(rec.Body.String()) != tc.want {
				t.Fatalf("expected status %d and category %q, got status %d", tc.status, tc.want, rec.Code)
			}
			if strings.Contains(rec.Body.String(), tail) || strings.Contains(logs.String(), tail) {
				t.Fatal("discarded output leaked into response or log")
			}
		})
	}
}

func TestCollectorCommandAcceptsExactOutputBound(t *testing.T) {
	binary := collectorScript(t, fmt.Sprintf("dd if=/dev/zero bs=1024 count=%d 2>/dev/null", collectorMaxResponseBytes/1024))
	stdout, stderr, err := runCollectorCommand(context.Background(), binary)
	if err != nil || stdout.overflow || len(stdout.Bytes()) != collectorMaxResponseBytes || stderr.overflow || len(stderr.Bytes()) != 0 {
		t.Fatal("exactly bounded output must not be treated as oversized")
	}
}

func TestDirectCollectionDiscardsOversizedDiagnostics(t *testing.T) {
	const tail = "dummy-direct-past-bound"
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	binary := collectorScript(t, fmt.Sprintf("exec 3>&2; printf 'connection timeout' >&2; dd if=/dev/zero bs=1024 count=%d 2>/dev/null >&3; printf '%s' >&2; exit 1", collectorMaxResponseBytes/1024, tail))
	client := NewCrossUsageBinaryClient(binary)
	client.Cmd = append(client.Cmd, "probe")
	_, err := client.Fetch(context.Background())
	if err == nil || err.Error() != "crossusage: command failed" || !isRetryablePollError(err) {
		t.Fatal("expected redacted retryable failure")
	}
	if !strings.Contains(logs.String(), "crossusage: command failed") || strings.Contains(logs.String(), tail) {
		t.Fatal("expected only safe diagnostics in log")
	}
}

func TestCollectorClassifiesProviderErrorsInEnvelope(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	const marker = "synthetic-provider-diagnostic"
	script := `printf '{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{}}},"errors":[{"providerId":"claude","message":"rate limited: ` + marker + `"},{"providerId":"devin","message":"unexpected failure: ` + marker + `"}]}'`
	for _, tc := range []struct {
		name   string
		args   []string
		prefix string
	}{
		{"catalog", nil, ""},
		{"catalog fallback", nil, `if [ "$#" -gt 2 ]; then echo "unknown plugin" >&2; exit 2; fi
`},
		{"explicit", []string{"probe"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := collectorScript(t, tc.prefix+script)
			rec := httptest.NewRecorder()
			NewCollectorWithArgs(binary, tc.args).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), marker) {
				t.Fatal("collector did not return a redacted successful envelope")
			}
			var env limitsV1Envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if _, ok := env.Providers["codex"]; !ok || len(env.Errors) != 2 ||
				env.Errors[0] != (limitsV1Error{ProviderID: "claude", Message: "rate limited"}) ||
				env.Errors[1] != (limitsV1Error{ProviderID: "devin", Message: "provider request failed"}) {
				t.Fatal("expected successful provider and classified error entries")
			}
		})
	}
}

func TestCollectorRejectsMalformedLimitsEnvelopeWithProviderDiagnostic(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	const marker = "synthetic-provider-diagnostic"
	binary := collectorScript(t, `printf '{"schema":"crossusage.limits.v1","providers":{},"errors":[{"providerId":"claude","message":"`+marker+`"},{"providerId":"devin","message":123}]}'`)
	for _, args := range [][]string{nil, {"probe"}} {
		rec := httptest.NewRecorder()
		NewCollectorWithArgs(binary, args).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
		if rec.Code < 400 || strings.Contains(rec.Body.String(), marker) {
			t.Fatal("malformed limits response must not expose unclassified diagnostics")
		}
	}
}

type blockedCollectorResponse struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	release chan struct{}
}

func (w *blockedCollectorResponse) Write(body []byte) (int, error) {
	close(w.writing)
	<-w.release
	return w.ResponseRecorder.Write(body)
}

func TestCollectorAdmissionBudget(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	for _, tc := range []struct {
		name   string
		wait   time.Duration
		cancel bool
		want   int
	}{
		{"remaining budget exhausted during collection", 450 * time.Millisecond, false, http.StatusGatewayTimeout},
		{"deadline while waiting", 0, false, http.StatusGatewayTimeout},
		{"canceled waiter", 0, true, http.StatusGatewayTimeout},
		{"enough time remaining", 20 * time.Millisecond, false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := collectorScript(t, `sleep 0.3; printf '{"schema":"crossusage.limits.v1","providers":{},"errors":[]}'`)
			collector := NewCollectorWithArgs(binary, []string{"probe"})
			collector.Timeout = 600 * time.Millisecond
			handler := collector.Handler()
			first := &blockedCollectorResponse{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
			firstDone := make(chan struct{})
			go func() {
				defer close(firstDone)
				handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/usage", nil))
			}()
			released := false
			release := func() {
				if !released {
					close(first.release)
					released = true
				}
			}
			defer func() {
				release()
				<-firstDone
			}()
			select {
			case <-first.writing:
			case <-time.After(2 * time.Second):
				t.Fatal("first request did not reach response")
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			second := httptest.NewRecorder()
			secondDone := make(chan struct{})
			go func() {
				defer close(secondDone)
				handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/usage", nil).WithContext(ctx))
			}()
			defer func() {
				release()
				<-secondDone
			}()
			if tc.cancel {
				select {
				case <-secondDone:
					t.Fatal("second request completed before cancellation")
				case <-time.After(20 * time.Millisecond):
				}
				cancel()
			}
			if tc.wait > 0 {
				select {
				case <-secondDone:
					t.Fatal("second request completed before admission")
				case <-time.After(tc.wait):
				}
				release()
			}
			limit := 800 * time.Millisecond
			if tc.cancel {
				limit = 200 * time.Millisecond
			}
			select {
			case <-secondDone:
				if second.Code != tc.want {
					t.Fatalf("second response = %d, want %d: %s", second.Code, tc.want, second.Body.String())
				}
			case <-time.After(limit):
				t.Fatal("second request did not complete within its remaining budget")
			}
		})
	}
}
