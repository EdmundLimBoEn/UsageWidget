package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const collectorMaxResponseBytes = 4 << 20

type Collector struct {
	Binary  string
	Args    []string
	Timeout time.Duration

	admissionOnce sync.Once
	admission     chan struct{}
}

func NewCollector(binary string) *Collector {
	return NewCollectorWithArgs(binary, nil)
}

func NewCollectorWithArgs(binary string, args []string) *Collector {
	return &Collector{Binary: binary, Args: args, Timeout: 240 * time.Second}
}

func (c *Collector) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /usage", c.handleUsage)
	return mux
}

func (c *Collector) handleUsage(w http.ResponseWriter, r *http.Request) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 240 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	c.admissionOnce.Do(func() {
		c.admission = make(chan struct{}, 1)
	})
	select {
	case c.admission <- struct{}{}:
		defer func() { <-c.admission }()
	case <-ctx.Done():
		http.Error(w, "collector timeout", http.StatusGatewayTimeout)
		return
	}
	// Admission and cancellation can become ready at the same time.
	if ctx.Err() != nil {
		http.Error(w, "collector timeout", http.StatusGatewayTimeout)
		return
	}

	if len(c.Args) == 0 {
		body, err := CollectCrossUsageLimits(ctx, c.Binary)
		if err != nil {
			if ctx.Err() != nil {
				http.Error(w, "collector timeout", http.StatusGatewayTimeout)
				return
			}
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeCollectedJSON(w, body)
		return
	}

	stdout, stderr, runErr := runCollectorCommand(ctx, c.Binary, c.Args...)
	if runErr != nil {
		if ctx.Err() != nil {
			http.Error(w, "collector timeout", http.StatusGatewayTimeout)
			return
		}
	}
	if stdout.overflow {
		http.Error(w, "collector response too large", http.StatusBadGateway)
		return
	}
	body, ok := extractJSONDocument(stdout.Bytes())
	if !ok {
		if runErr != nil {
			http.Error(w, classifyCollectorFailure(stderr.String()), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "collector returned invalid JSON", http.StatusBadGateway)
		return
	}
	body, err := enrichAndClassifyLimits(ctx, body)
	if err != nil {
		if ctx.Err() != nil {
			http.Error(w, "collector timeout", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeCollectedJSON(w, body)
}

// collectorOutput retains only the prefix and drains the rest so output limits
// do not change command exit status or interfere with cancellation.
type collectorOutput struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *collectorOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := collectorMaxResponseBytes - b.buffer.Len()
	if n > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

func (b *collectorOutput) Bytes() []byte  { return b.buffer.Bytes() }
func (b *collectorOutput) String() string { return b.buffer.String() }

func runCollectorCommand(ctx context.Context, binary string, args ...string) (stdout, stderr collectorOutput, err error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	configureCommandCancellation(cmd)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return
}

func writeCollectedJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-UsageWidget-Collected-At", time.Now().UTC().Format(time.RFC3339))
	_, _ = w.Write(body)
}

func classifyCollectorFailure(stderr string) string {
	lower := strings.ToLower(stderr)
	switch {
	case strings.Contains(lower, "rate limit"), strings.Contains(lower, "overload"), strings.Contains(lower, "too many requests"):
		return "collector rate limited"
	case strings.Contains(lower, "unauthorized"), strings.Contains(lower, "authentication"), strings.Contains(lower, "login"):
		return "collector authentication required"
	default:
		return "collector command failed"
	}
}

func truncateDiagnostic(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

func extractJSONDocument(raw []byte) ([]byte, bool) {
	s := bytes.TrimSpace(raw)
	if len(s) == 0 {
		return nil, false
	}
	if json.Valid(s) {
		return s, true
	}
	iObj := bytes.IndexByte(s, '{')
	iArr := bytes.IndexByte(s, '[')
	start := -1
	switch {
	case iObj >= 0 && (iArr < 0 || iObj < iArr):
		start = iObj
	case iArr >= 0:
		start = iArr
	default:
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(s[start:]))
	var document json.RawMessage
	if err := decoder.Decode(&document); err != nil {
		return nil, false
	}
	return s[start : start+int(decoder.InputOffset())], true
}
