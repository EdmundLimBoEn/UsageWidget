package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type apnsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apnsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

func TestProviderTokenShape(t *testing.T) {
	key := testKey(t)
	c := &apnsClient{key: key, keyID: "ABC123KEYID", teamID: "TEAM1234ID"}

	tok, err := c.providerToken()
	if err != nil {
		t.Fatalf("providerToken: %v", err)
	}

	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}

	var header map[string]any
	decodeSegment(t, parts[0], &header)
	if header["alg"] != "ES256" {
		t.Fatalf("alg=%v, want ES256", header["alg"])
	}
	if header["kid"] != "ABC123KEYID" {
		t.Fatalf("kid=%v, want ABC123KEYID", header["kid"])
	}

	var claims map[string]any
	decodeSegment(t, parts[1], &claims)
	if claims["iss"] != "TEAM1234ID" {
		t.Fatalf("iss=%v, want TEAM1234ID", claims["iss"])
	}
	if _, ok := claims["iat"]; !ok {
		t.Fatalf("expected iat claim")
	}

	// Signature must verify against the public key over the signing input.
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if len(sig) != 64 {
		t.Fatalf("expected 64-byte ES256 signature, got %d", len(sig))
	}
	digest := sha256.Sum256([]byte(signingInput))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		t.Fatalf("signature does not verify")
	}
}

func TestProviderTokenCached(t *testing.T) {
	c := &apnsClient{key: testKey(t), keyID: "K", teamID: "T"}
	first, err := c.providerToken()
	if err != nil {
		t.Fatalf("providerToken: %v", err)
	}
	second, err := c.providerToken()
	if err != nil {
		t.Fatalf("providerToken: %v", err)
	}
	if first != second {
		t.Fatalf("expected cached token to be reused")
	}

	c.issuedAt = time.Now().Add(-41 * time.Minute)
	third, err := c.providerToken()
	if err != nil {
		t.Fatalf("providerToken: %v", err)
	}
	if third == second {
		t.Fatalf("expected token to refresh after expiry")
	}
}

func TestInvalidProviderTokenRefreshesAndRetriesOnce(t *testing.T) {
	requests := 0
	var authorizations []string
	client := &apnsClient{
		key: testKey(t), keyID: "K", teamID: "T", bundleID: "bundle", host: "apns.test",
		http: &http.Client{Transport: apnsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			authorizations = append(authorizations, req.Header.Get("authorization"))
			if requests == 1 {
				return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"reason":"InvalidProviderToken"}`)), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		})},
	}
	if err := client.SendWidgetRefresh(context.Background(), "abcd"); err != nil {
		t.Fatalf("expected refreshed retry to succeed: %v", err)
	}
	if requests != 2 || authorizations[0] == authorizations[1] {
		t.Fatalf("expected two requests with distinct provider tokens: %v", authorizations)
	}
}

func TestConcurrentInvalidProviderTokenReusesRenewedToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type attempt struct {
		path, authorization string
		reject              chan struct{}
	}
	attempts := make(chan attempt)
	client := &apnsClient{
		key: testKey(t), keyID: "K", teamID: "T", bundleID: "bundle", host: "apns.test",
		http: &http.Client{Transport: apnsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			a := attempt{req.URL.Path, req.Header.Get("authorization"), make(chan struct{})}
			select {
			case attempts <- a:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			select {
			case <-a.reject:
				return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"reason":"InvalidProviderToken"}`))}, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})},
	}
	next := func(path string) attempt {
		t.Helper()
		select {
		case a := <-attempts:
			if a.path != "/3/device/"+path {
				t.Fatalf("unexpected request path: %s", a.path)
			}
			return a
		case <-ctx.Done():
			t.Fatal("timed out waiting for APNs attempt")
			return attempt{}
		}
	}
	done := make(chan error, 2)
	go func() { done <- client.SendWidgetRefresh(ctx, "abcd") }()
	first := next("abcd")
	go func() { done <- client.SendWidgetRefresh(ctx, "1234") }()
	second := next("1234")
	if first.authorization == "" || first.authorization != second.authorization {
		t.Fatal("initial requests must share the cached token")
	}

	close(first.reject)
	firstRetry := next("abcd")
	if firstRetry.authorization == first.authorization {
		t.Fatal("first rejection must renew the token")
	}
	close(second.reject)
	secondRetry := next("1234")
	if secondRetry.authorization != firstRetry.authorization {
		t.Fatal("delayed rejection discarded the renewed token")
	}

	// Reject both retries to verify neither request attempts a third send.
	close(firstRetry.reject)
	close(secondRetry.reject)
	for range 2 {
		select {
		case err := <-done:
			var apnsErr *APNSError
			if !errors.As(err, &apnsErr) || apnsErr.Reason != "InvalidProviderToken" {
				t.Fatalf("expected retry rejection to be returned: %v", err)
			}
		case <-attempts:
			t.Fatal("unexpected third attempt")
		case <-ctx.Done():
			t.Fatal("timed out waiting for sends to finish")
		}
	}
}

func TestAPNSErrorTerminalDeviceTokenClassification(t *testing.T) {
	if !(&APNSError{Reason: "Unregistered"}).TerminalDeviceToken() {
		t.Fatal("Unregistered must clear a device token")
	}
	if (&APNSError{Reason: "TooManyRequests"}).TerminalDeviceToken() {
		t.Fatal("transient APNs failures must retain device tokens")
	}
}

func TestAPNSTransportErrorsRedactPushTokens(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"timeout", context.DeadlineExceeded},
		{"canceled", context.Canceled},
		{"dns", &net.DNSError{Err: "no such host", Name: "apns.test", IsNotFound: true}},
		{"tls", &x509.UnknownAuthorityError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pushToken = "deadbeef0123456789abcdef"
			requests := 0
			client := &apnsClient{
				key: testKey(t), keyID: "K", teamID: "T", bundleID: "bundle", host: "apns.test",
				http: &http.Client{Transport: apnsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					if req.URL.Path != "/3/device/"+pushToken {
						t.Error("push request lost its destination token")
					}
					return nil, tc.cause
				})},
			}
			for _, send := range []func() error{
				func() error { return client.SendAlert(context.Background(), pushToken, Event{}) },
				func() error { return client.SendWidgetRefresh(context.Background(), pushToken) },
			} {
				err := send()
				if err == nil {
					t.Fatal("expected transport failure")
				}
				if strings.Contains(err.Error(), pushToken) {
					t.Error("transport error exposes push token")
				}
				if !errors.Is(err, tc.cause) {
					t.Error("transport error lost its underlying cause")
				}
				var urlErr *url.Error
				if !errors.As(err, &urlErr) || strings.Contains(urlErr.URL, pushToken) {
					t.Error("expected URL error with redacted URL")
				}
				var netErr net.Error
				if !errors.As(err, &netErr) || netErr.Timeout() != (tc.name == "timeout") {
					t.Error("transport error lost timeout classification")
				}
				if !strings.Contains(err.Error(), tc.cause.Error()) {
					t.Error("transport error lost diagnostic details")
				}
			}

			store := openTestStore(t)
			if err := store.UpsertDevice("phone", "", pushToken); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			poller := NewPoller(store, nil, client, nil)
			result := poller.dispatch(context.Background(), true)
			if result.Delivery.WidgetRefresh.Failed != 1 || requests != 3 {
				t.Fatal("expected all three pushes to fail in the transport")
			}
			if !strings.Contains(logs.String(), `poller: widget refresh to "phone": apns: send:`) {
				t.Error("expected widget transport failure in poller logs")
			}
			if strings.Contains(logs.String(), pushToken) {
				t.Error("poller log exposes push token")
			}
		})
	}
}

func TestNoopNotifierMode(t *testing.T) {
	n, err := NewNotifier(Config{})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}
	if _, ok := n.(noopNotifier); !ok {
		t.Fatalf("expected noopNotifier when APNs env unset, got %T", n)
	}
	if status, ok := n.(notifierStatus); !ok || status.Enabled() {
		t.Fatalf("noop notifier must report disabled, got %T", n)
	}
	if err := n.SendAlert(context.Background(), "token", Event{Type: "reset", WindowID: "codex.primary"}); err != nil {
		t.Fatalf("noop SendAlert: %v", err)
	}
	if err := n.SendWidgetRefresh(context.Background(), "token"); err != nil {
		t.Fatalf("noop SendWidgetRefresh: %v", err)
	}
}

func TestNewNotifierLoadsP8(t *testing.T) {
	for _, tc := range []struct {
		name    string
		curve   elliptic.Curve
		enabled bool
	}{
		{"P-256", elliptic.P256(), true},
		{"P-384", elliptic.P384(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := ecdsa.GenerateKey(tc.curve, rand.Reader)
			if err != nil {
				t.Fatalf("generate key: %v", err)
			}
			der, err := x509.MarshalPKCS8PrivateKey(key)
			if err != nil {
				t.Fatalf("marshal pkcs8: %v", err)
			}
			pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
			path := filepath.Join(t.TempDir(), "AuthKey.p8")
			if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
				t.Fatalf("write p8: %v", err)
			}

			cfg := Config{
				APNsKeyPath:  path,
				APNsKeyID:    "KEYID",
				APNsTeamID:   "TEAMID",
				APNsBundleID: "systems.edmundlim.UsageWidget",
				APNsEnv:      "production",
			}
			n, err := NewNotifier(cfg)
			if !tc.enabled {
				if err == nil || n != nil {
					t.Fatal("unsupported curve must fail notifier initialization")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewNotifier: %v", err)
			}
			client, ok := n.(*apnsClient)
			if !ok {
				t.Fatalf("expected apnsClient, got %T", n)
			}
			if client.host != "api.push.apple.com" {
				t.Fatalf("host=%s, want production host", client.host)
			}
			if !client.Enabled() {
				t.Fatal("real APNs client must report enabled")
			}
			if _, err := client.providerToken(); err != nil {
				t.Fatalf("providerToken from loaded key: %v", err)
			}
		})
	}
}

func decodeSegment(t *testing.T, seg string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		t.Fatalf("decode segment: %v", err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal segment: %v", err)
	}
}

func TestStoredInvalidDeviceTokenRejectedAtDeliveryWithoutDisclosure(t *testing.T) {
	const invalid = "not-a-token"
	client := &apnsClient{}
	for _, err := range []error{
		client.SendAlert(context.Background(), invalid, Event{}),
		client.SendWidgetRefresh(context.Background(), invalid),
	} {
		if err == nil || err.Error() != "invalid device token" {
			t.Fatal("expected fixed invalid device token error")
		}
	}
	store := openTestStore(t)
	if err := store.UpsertDevice("phone", invalid, invalid); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	result := NewPoller(store, nil, client, nil).dispatch(context.Background(), true)
	if result.Delivery.WidgetRefresh.Failed != 1 {
		t.Fatal("expected stored invalid widget token to fail delivery")
	}
	if !strings.Contains(logs.String(), "invalid device token") || strings.Contains(logs.String(), invalid) {
		t.Fatal("expected fixed category without token disclosure in logs")
	}
	device, found, err := store.GetDevice("phone")
	if err != nil || !found || device.APNsToken != invalid || device.WidgetToken != invalid {
		t.Fatal("stored device tokens were changed")
	}
}

func TestAPNSErrorOversizedResponse(t *testing.T) {
	const limit = 4096
	body := strings.NewReader(`{"reason":"Unregistered"}` + strings.Repeat(" ", limit*2))
	client := &apnsClient{
		key: testKey(t), host: "apns.test",
		http: &http.Client{Transport: apnsRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 410, Body: io.NopCloser(body)}, nil
		})},
	}
	initial := body.Len()
	err := client.SendWidgetRefresh(context.Background(), "abcd")
	if got := initial - body.Len(); got > limit+1 {
		t.Errorf("read %d bytes, want at most %d", got, limit+1)
	}
	var apnsErr *APNSError
	if !errors.As(err, &apnsErr) || apnsErr.Status != 410 || apnsErr.Reason != "unexpected HTTP status" || apnsErr.TerminalDeviceToken() {
		t.Fatal("oversized response must use the safe status category")
	}
}

func TestAPNSErrorMalformedAndUnknownResponsesStayOutOfLogs(t *testing.T) {
	const marker = "synthetic-upstream-text"
	for _, tc := range []struct {
		name, body string
	}{
		{"unknown reason", `{"reason":"` + marker + `"}`},
		{"non-JSON", marker},
		{"malformed JSON", `{"reason":"` + marker},
		{"wrong reason type", `{"reason":123,"detail":"` + marker + `"}`},
		{"partially decoded reason", `{"reason":123,"reason":"Unregistered","detail":"` + marker + `"}`},
		{"trailing garbage", `{"reason":"Unregistered"}` + marker},
		{"oversized", `{"reason":"` + marker + strings.Repeat("x", 8192) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client := &apnsClient{
				key: testKey(t), host: "apns.test",
				http: &http.Client{Transport: apnsRoundTripFunc(func(*http.Request) (*http.Response, error) {
					requests++
					return &http.Response{StatusCode: 410, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})},
			}
			store := openTestStore(t)
			if err := store.UpsertDevice("phone", "", "abcd"); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			result := NewPoller(store, nil, client, nil).dispatch(context.Background(), true)
			if result.Delivery.WidgetRefresh.Failed != 1 || requests != 1 {
				t.Fatal("expected one failed delivery without provider-token retry")
			}
			if !strings.Contains(logs.String(), "apns: status 410: unexpected HTTP status") || strings.Contains(logs.String(), marker) {
				t.Fatal("expected safe status category without upstream text in logs")
			}
			device, found, err := store.GetDevice("phone")
			if err != nil || !found || device.WidgetToken != "abcd" {
				t.Fatal("unrecognized response must retain widget token")
			}
		})
	}
}

func TestAPNSErrorRecognizedReasonsDriveWidgetCleanup(t *testing.T) {
	for _, reason := range []string{"BadDeviceToken", "Unregistered", "DeviceTokenNotForTopic", "TooManyRequests", "ServiceUnavailable"} {
		t.Run(reason, func(t *testing.T) {
			client := &apnsClient{
				key: testKey(t), host: "apns.test",
				http: &http.Client{Transport: apnsRoundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"reason":"` + reason + `","detail":"synthetic-upstream-text"}`))}, nil
				})},
			}
			store := openTestStore(t)
			if err := store.UpsertDevice("phone", "1234", "abcd"); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			result := NewPoller(store, nil, client, nil).dispatch(context.Background(), true)
			if result.Delivery.WidgetRefresh.Failed != 1 {
				t.Fatal("expected failed widget delivery")
			}
			want := ""
			if reason == "TooManyRequests" || reason == "ServiceUnavailable" {
				want = "abcd"
			}
			device, found, err := store.GetDevice("phone")
			if err != nil || !found || device.WidgetToken != want || device.APNsToken != "1234" {
				t.Fatal("unexpected token cleanup")
			}
			if !strings.Contains(logs.String(), "apns: status 400: "+reason) || strings.Contains(logs.String(), "synthetic-upstream-text") {
				t.Fatal("expected recognized reason without extra upstream text")
			}
		})
	}
}
