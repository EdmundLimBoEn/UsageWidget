package server

import (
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
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"No available fetch strategy for claude."`) {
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
