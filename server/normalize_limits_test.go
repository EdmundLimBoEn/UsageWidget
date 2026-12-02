package server

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func TestNormalizeLimitsV1CursorAndFiltersNoise(t *testing.T) {
	fetchedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	body := `{
		"schema": "crossusage.limits.v1",
		"generatedAt": "2026-09-01T12:00:00Z",
		"providers": {
			"cursor": {
				"displayName": "Cursor",
				"plan": "Pro",
				"stale": false,
				"resources": {
					"api-usage": {"unit":"percent","utilization":0.8,"used":80,"limit":100,"remaining":20,"resetsAt":"2026-10-01T00:00:00Z","windowSeconds":2592000,"label":"API usage"},
					"auto-usage": {"unit":"percent","utilization":0.125,"used":12.5,"limit":100,"remaining":87.5,"resetsAt":"2026-10-01T00:00:00Z","windowSeconds":2592000,"label":"Auto usage"},
					"total-usage": {"unit":"percent","utilization":0.45,"used":45,"limit":100,"remaining":55,"resetsAt":"2026-10-01T00:00:00Z","windowSeconds":2592000,"label":"Total usage"},
					"grokBot": {"unit":"percent","utilization":0.01,"used":1,"limit":100,"remaining":99,"windowSeconds":2592000,"label":"Grok bot"},
					"credits": {"kind":"balance","unit":"usd","available":10}
				}
			},
			"codex": {
				"displayName": "Codex",
				"resources": {
					"session": {"unit":"percent","utilization":0.2,"used":20,"limit":100,"remaining":80,"resetsAt":"2026-09-01T17:00:00Z","windowSeconds":18000,"label":"Session"},
					"weekly": {"unit":"percent","utilization":0.4,"used":40,"limit":100,"remaining":60,"resetsAt":"2026-09-08T00:00:00Z","windowSeconds":604800,"label":"Weekly"},
					"credits": {"kind":"balance","unit":"credits","available":7}
				}
			}
		},
		"errors": [{"providerId":"claude","message":"Not logged in"}]
	}`
	snap, err := Normalize([]byte(body), 5, fetchedAt)
	if err != nil {
		t.Fatal(err)
	}
	if snap.SourceKind != "crossusage" {
		t.Fatalf("source=%q", snap.SourceKind)
	}
	byID := map[string]Provider{}
	for _, p := range snap.Providers {
		byID[p.ID] = p
	}
	cursor, ok := byID["cursor"]
	if !ok {
		t.Fatalf("missing cursor: %+v", snap.Providers)
	}
	if len(cursor.Windows) != 2 {
		t.Fatalf("cursor windows: %+v", cursor.Windows)
	}
	if cursor.Windows[0].Title != "Plan" || math.Abs(cursor.Windows[0].UsedPercent-45) > 0.01 {
		t.Fatalf("plan: %+v", cursor.Windows[0])
	}
	if cursor.Windows[1].Title != "Auto" || math.Abs(cursor.Windows[1].UsedPercent-12.5) > 0.01 {
		t.Fatalf("auto: %+v", cursor.Windows[1])
	}
	for _, w := range cursor.Windows {
		if strings.Contains(strings.ToLower(w.Key), "api") || w.Key == "grokBot" || w.Title == "API" {
			t.Fatalf("noise leaked: %+v", w)
		}
	}
	codex, ok := byID["codex"]
	if !ok {
		t.Fatalf("missing codex")
	}
	if len(codex.Windows) != 2 || codex.Windows[0].Title != "5h" || math.Abs(codex.Windows[0].UsedPercent-20) > 0.01 {
		t.Fatalf("codex windows: %+v", codex.Windows)
	}
	if codex.Credits == nil || codex.Credits.AvailableCount != 7 {
		t.Fatalf("codex credits: %+v", codex.Credits)
	}
	claude, ok := byID["claude_code"]
	if !ok || claude.Error != "authentication required" {
		t.Fatalf("claude: %+v ok=%v", claude, ok)
	}
}

func TestNormalizeCursorFourteenDayWindow(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	body := `{"schema":"crossusage.limits.v1","providers":{"cursor":{"resources":{"total-usage":{"unit":"percent","used":50,"limit":100,"utilization":0.5,"windowSeconds":1209600,"resetsAt":"2026-09-08T12:00:00Z"}}}}}`
	snap, err := Normalize([]byte(body), 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "cursor" || len(snap.Providers[0].Windows) != 1 {
		t.Fatalf("expected one Cursor window, got %+v", snap.Providers)
	}
	w := snap.Providers[0].Windows[0]
	if w.WindowLabel != "14d" {
		t.Errorf("WindowLabel = %q, want 14d", w.WindowLabel)
	}
	if w.PaceForecast == nil || w.PaceForecast.BasedOnHours != 168 {
		t.Errorf("PaceForecast = %+v, want BasedOnHours = 168", w.PaceForecast)
	}
}

func TestNormalizeCursorLimitsResourceLabelFourteenDayWindow(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	body := `{"schema":"crossusage.limits.v1","providers":{"cursor":{"resources":{"total-usage":{"unit":"percent","used":50,"limit":100,"utilization":0.5,"label":"14d","resetsAt":"2026-09-08T12:00:00Z"}}}}}`
	snap, err := Normalize([]byte(body), 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "cursor" || len(snap.Providers[0].Windows) != 1 {
		t.Fatalf("expected one Cursor window, got %+v", snap.Providers)
	}
	w := snap.Providers[0].Windows[0]
	if w.Title != "Plan" {
		t.Errorf("Title = %q, want Plan", w.Title)
	}
	if w.WindowLabel != "14d" {
		t.Errorf("WindowLabel = %q, want 14d", w.WindowLabel)
	}
	if w.PaceForecast == nil || w.PaceForecast.BasedOnHours != 168 {
		t.Errorf("PaceForecast = %+v, want BasedOnHours = 168", w.PaceForecast)
	}
}

func TestNormalizeCursorTextOnlyFourteenDayWindow(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	body := `[{"providerId":"cursor","lines":[{"type":"progress","label":"14d","used":50,"limit":100,"format":{"kind":"percent"},"resetsAt":"2026-09-08T12:00:00Z"}]}]`
	snap, err := Normalize([]byte(body), 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "cursor" || len(snap.Providers[0].Windows) != 1 {
		t.Fatalf("expected one Cursor window, got %+v", snap.Providers)
	}
	w := snap.Providers[0].Windows[0]
	if w.WindowLabel != "14d" {
		t.Errorf("WindowLabel = %q, want 14d", w.WindowLabel)
	}
	if w.PaceForecast == nil || w.PaceForecast.BasedOnHours != 168 {
		t.Errorf("PaceForecast = %+v, want BasedOnHours = 168", w.PaceForecast)
	}
}

func TestNormalizeLimitsV1ProviderAliasPrecedence(t *testing.T) {
	const twenty = `{"resources":{"session":{"unit":"percent","used":20,"limit":100}}}`
	const eighty = `{"resources":{"session":{"unit":"percent","used":80,"limit":100}}}`
	const stale = `{"stale":true,"resources":{}}`
	const staleTwenty = `{"stale":true,"resources":{"session":{"unit":"percent","used":20,"limit":100}}}`
	const staleEighty = `{"stale":true,"resources":{"session":{"unit":"percent","used":80,"limit":100}}}`
	fetchedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, id, first, second string
		want                    float64
		wantStale               bool
	}{
		{"canonical", "codex", `"codex":` + twenty, `"codex_cli":` + eighty, 20, false},
		{"canonical without windows", "codex", `"codex":` + stale, `"codex_cli":` + eighty, 80, false},
		{"alias without windows", "codex", `"codex":` + twenty, `"codex_cli":` + stale, 20, false},
		{"stale canonical with windows", "codex", `"codex":` + staleTwenty, `"codex_cli":` + eighty, 80, false},
		{"stale alias with windows", "codex", `"codex":` + twenty, `"codex_cli":` + staleEighty, 20, false},
		{"both stale with windows", "codex", `"codex":` + staleTwenty, `"codex_cli":` + staleEighty, 20, true},
		{"aliases only", "cursor", `"cursor_ai":` + twenty, `"cursor_ide":` + eighty, 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, entries := range []string{tc.first + "," + tc.second, tc.second + "," + tc.first} {
				body := `{"schema":"crossusage.limits.v1","providers":{` + entries + `}}`
				for i := 0; i < 100; i++ {
					snap, err := Normalize([]byte(body), 5, fetchedAt)
					if err != nil {
						t.Fatal(err)
					}
					if len(snap.Providers) != 1 {
						t.Fatalf("expected exactly one provider, got %+v", snap.Providers)
					}
					p := snap.Providers[0]
					if p.ID != tc.id || p.Stale != tc.wantStale || len(p.Windows) != 1 || p.Windows[0].UsedPercent != tc.want {
						t.Fatalf("pass %d: expected %s at %g%% (stale=%t), got %+v", i, tc.id, tc.want, tc.wantStale, p)
					}
				}
			}
		})
	}
}

func TestNormalizeDropsProvidersWithoutWindows(t *testing.T) {
	body := `{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","used":10,"limit":100,"utilization":0.1,"label":"Session"}}},"noise":{"resources":{}}}}`
	snap, err := Normalize([]byte(body), 5, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "codex" {
		t.Fatalf("got %+v", snap.Providers)
	}
}

func TestNormalizeKeepsCursorPlanDropsAPI(t *testing.T) {
	body := `{
		"schema": "crossusage.limits.v1",
		"providers": {
			"cursor": {
				"resources": {
					"total-usage": {"unit":"percent","used":41,"limit":100,"utilization":0.41,"windowSeconds":2592000,"label":"Total usage","resetsAt":"2026-09-10T00:00:00Z"},
					"auto-usage": {"unit":"percent","used":12,"limit":100,"utilization":0.12,"windowSeconds":2592000,"label":"Auto usage","resetsAt":"2026-09-10T00:00:00Z"},
					"api-usage": {"unit":"percent","used":7,"limit":100,"utilization":0.07,"windowSeconds":2592000,"label":"API usage"}
				}
			},
			"openai": {
				"resources": {
					"session": {"unit":"percent","used":88,"limit":100,"utilization":0.88,"label":"API"}
				}
			}
		}
	}`
	snap, err := Normalize([]byte(body), 5, time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 {
		t.Fatalf("expected cursor only, got %+v", snap.Providers)
	}
	p := snap.Providers[0]
	if p.ID != "cursor" || p.Name != "Cursor" {
		t.Fatalf("cursor: %+v", p)
	}
	if len(p.Windows) != 2 {
		t.Fatalf("expected Plan+Auto, got %+v", p.Windows)
	}
	if p.Windows[0].Title != "Plan" || p.Windows[0].UsedPercent != 41 {
		t.Fatalf("plan: %+v", p.Windows[0])
	}
	if p.Windows[1].Title != "Auto" || p.Windows[1].UsedPercent != 12 {
		t.Fatalf("auto: %+v", p.Windows[1])
	}
}

func TestPaceProjectionOvershootsWindow(t *testing.T) {
	now := time.Date(2026, 8, 27, 17, 18, 0, 0, time.UTC)
	reset := time.Date(2026, 8, 27, 21, 0, 0, 0, time.UTC)
	f := paceProjection(22, reset, "5h", now)
	if f == nil {
		t.Fatal("expected forecast")
	}
	if f.ExhaustsBeforeReset {
		t.Fatalf("should not exhaust before reset: %+v", f)
	}
	if f.ProjectedPercentAtReset == nil || math.Abs(*f.ProjectedPercentAtReset-85) > 1.5 {
		t.Fatalf("projected at reset=%v annotation=%q", f.ProjectedPercentAtReset, f.Annotation)
	}
	if !strings.Contains(f.Annotation, "~85% by reset") {
		t.Fatalf("annotation=%q", f.Annotation)
	}
}

func TestPaceProjectionFitsInWindow(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	reset := now.Add(4 * time.Hour)
	f := paceProjection(50, reset, "5h", now)
	if f == nil || !f.ExhaustsBeforeReset {
		t.Fatalf("expected exhaustion before reset: %+v", f)
	}
	if !strings.Contains(f.Annotation, "100% in") {
		t.Fatalf("annotation=%q", f.Annotation)
	}
}

func TestCollectCrossUsageLimitsMergesExtras(t *testing.T) {
	t.Setenv(devinServiceKeyEnv, "")
	dir := t.TempDir()
	path := dir + "/crossusage-cli"
	script := `#!/bin/sh
if [ "$1" != "limits" ]; then
  echo 'crossusage: expected limits' >&2
  exit 2
fi
if [ $# -gt 2 ]; then
  echo 'Unknown plugin id: gemini' >&2
  exit 1
fi
case "$2" in
  cursor)
    printf '%s' '{"schema":"crossusage.limits.v1","providers":{"cursor":{"displayName":"Cursor","resources":{"total-usage":{"unit":"percent","utilization":0.1,"windowSeconds":2592000,"label":"Total usage"}}}},"errors":[]}'
    ;;
  codex)
    printf '%s' '{"schema":"crossusage.limits.v1","providers":{"codex":CANONICAL,"codex_cli":{"resources":{"session":{"unit":"percent","used":80,"limit":100}}}},"errors":[]}'
    ;;
  copilot)
    printf '%s' '{"schema":"crossusage.limits.v1","providers":{"copilot":{"displayName":"Copilot","resources":{"premium-credits":{"unit":"percent","utilization":0.3,"windowSeconds":2592000,"label":"Premium"}}}},"errors":[]}'
    ;;
  claude)
    printf '%s' '{"schema":"crossusage.limits.v1","providers":{},"errors":[{"providerId":"claude","message":"Not logged in"}]}'
    exit 4
    ;;
  *)
    echo "Unknown plugin id: $2" >&2
    exit 2
    ;;
esac
`
	for _, tc := range []struct {
		name, canonical string
		want            float64
	}{
		{"canonical", `{"resources":{"session":{"unit":"percent","used":20,"limit":100}}}`, 20},
		{"canonical without windows", `{"stale":true,"resources":{}}`, 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(script, "CANONICAL", tc.canonical)), 0700); err != nil {
				t.Fatal(err)
			}
			body, err := CollectCrossUsageLimits(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := Normalize(body, 5, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]string, 0, len(snap.Providers))
			for _, p := range snap.Providers {
				ids = append(ids, p.ID)
			}
			joined := strings.Join(ids, ",")
			if !strings.Contains(joined, "cursor") || !strings.Contains(joined, "copilot") || !strings.Contains(joined, "claude_code") {
				t.Fatalf("merged ids=%v body=%s", ids, body)
			}
			var codexCount int
			for _, p := range snap.Providers {
				if p.ID != "codex" {
					continue
				}
				codexCount++
				if len(p.Windows) != 1 || p.Windows[0].UsedPercent != tc.want {
					t.Fatalf("expected one Codex window at %g%%, got %+v", tc.want, p)
				}
			}
			if codexCount != 1 {
				t.Fatalf("expected exactly one Codex provider, got %d", codexCount)
			}
			if !strings.Contains(string(body), `"codex":`) || !strings.Contains(string(body), `"codex_cli":`) {
				t.Fatal("fallback must preserve both raw Codex provider IDs")
			}
		})
	}
}

func TestAntigravityMapsToGemini(t *testing.T) {
	body := `{"schema":"crossusage.limits.v1","providers":{"antigravity":{"displayName":"Antigravity","resources":{"session":{"unit":"percent","used":15,"limit":100,"utilization":0.15,"label":"Session"}}}}}`
	snap, err := Normalize([]byte(body), 5, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "gemini_cli" || snap.Providers[0].Name != "Gemini" {
		t.Fatalf("got %+v", snap.Providers)
	}
}

func TestNormalizeLimitsV1NegativePercentUsed(t *testing.T) {
	body := `{"schema":"crossusage.limits.v1","providers":{"codex":{"resources":{"session":{"unit":"percent","used":-0.25,"label":"Session"}}}}}`
	snap, err := Normalize([]byte(body), 5, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].ID != "codex" || len(snap.Providers[0].Windows) != 1 {
		t.Fatalf("unexpected providers: %+v", snap.Providers)
	}
	w := snap.Providers[0].Windows[0]
	if w.UsedPercent != 0 || w.RemainingPercent != 100 {
		t.Fatalf("got %g%% used, %g%% remaining; want 0%% used, 100%% remaining", w.UsedPercent, w.RemainingPercent)
	}
}

func TestNormalizeLimitsV1CreditsOnly(t *testing.T) {
	body := `{"schema":"crossusage.limits.v1","providers":{
		"codex":{"resources":{"credits":{"kind":"balance","unit":"credits","available":7}}},
		"claude":{"resources":{"credits":{"kind":"balance","unit":"credits","available":0}}},
		"cursor":{"resources":{"credits":{"kind":"balance","unit":"usd","available":10}}},
		"copilot":{"resources":{"credits":{"kind":"balance","unit":"credits"}}},
		"openai":{"resources":{"credits":{"kind":"balance","unit":"credits","available":5}}}
	}}`
	snap, err := Normalize([]byte(body), 5, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"codex": 7, "claude_code": 0}
	if len(snap.Providers) != len(want) {
		t.Fatalf("expected only catalog providers with valid credit balances, got %+v", snap.Providers)
	}
	for _, p := range snap.Providers {
		count, ok := want[p.ID]
		if !ok || p.Credits == nil || p.Credits.AvailableCount != count || len(p.Windows) != 0 || p.Error != "" || p.Stale {
			t.Fatalf("unexpected credits-only provider: %+v", p)
		}
		delete(want, p.ID)
	}
}
