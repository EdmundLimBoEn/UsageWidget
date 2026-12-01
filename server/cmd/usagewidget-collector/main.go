package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"usagewidget/server"
)

func main() {
	binary := firstNonEmpty(strings.TrimSpace(os.Getenv("CROSSUSAGE_BIN")), "crossusage-cli")

	httpAddr := strings.TrimSpace(os.Getenv("COLLECTOR_HTTP_ADDR"))
	if httpAddr != "" {
		var err error
		httpAddr, err = collectorHTTPAddress(httpAddr, os.Getenv("COLLECTOR_ALLOW_REMOTE"))
		if err != nil {
			log.Fatal(err)
		}
	}
	socketPath := server.CanonicalCollectorSocket(os.Getenv("COLLECTOR_SOCKET"))
	if httpAddr == "" && socketPath == "" {
		socketPath = "/run/usagewidget/collector.sock"
	}

	var args []string
	if raw := strings.TrimSpace(os.Getenv("COLLECTOR_ARGS")); raw != "" {
		args = strings.Fields(raw)
	}

	collector := server.NewCollectorWithArgs(binary, args)
	handler := collector.Handler()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	servers := make([]*http.Server, 0, 2)
	listeners := make([]net.Listener, 0, 2)

	if socketPath != "" {
		listener, err := listenCollectorSocket(socketPath)
		if err != nil {
			log.Fatalf("listen %s: %v", socketPath, err)
		}
		defer listener.Close()
		if err := os.Chmod(socketPath, 0660); err != nil {
			log.Fatalf("chmod socket: %v", err)
		}
		srv := newCollectorHTTPServer(ctx, handler)
		servers = append(servers, srv)
		listeners = append(listeners, listener)
		log.Printf("collector listening on %s", socketPath)
	}
	if httpAddr != "" {
		srv := newCollectorHTTPServer(ctx, handler)
		listener, err := net.Listen("tcp", httpAddr)
		if err != nil {
			log.Fatalf("listen %s: %v", httpAddr, err)
		}
		defer listener.Close()
		servers = append(servers, srv)
		listeners = append(listeners, listener)
		log.Printf("collector listening on http://%s", httpAddr)
	}

	if err := serveCollector(ctx, stop, servers, listeners); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

func serveCollector(ctx context.Context, stop context.CancelFunc, servers []*http.Server, listeners []net.Listener) error {
	errCh := make(chan error, len(servers))
	for i, srv := range servers {
		go func() {
			errCh <- srv.Serve(listeners[i])
		}()
	}

	var serveErr error
	remaining := len(servers)
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
		remaining--
	}
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var shutdownWG sync.WaitGroup
	for _, srv := range servers {
		shutdownWG.Go(func() {
			if err := srv.Shutdown(shutdownCtx); err != nil {
				log.Printf("collector shutdown: %v", err)
			}
		})
	}
	shutdownWG.Wait()
	for range remaining {
		if err := <-errCh; err != nil && err != http.ErrServerClosed {
			serveErr = err
		}
	}
	if serveErr == http.ErrServerClosed {
		return nil
	}
	return serveErr
}

func listenCollectorSocket(path string) (net.Listener, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return net.Listen("unix", path)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("refusing to remove non-socket entry at %s", path)
	}

	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socket already has an active listener at %s", path)
	}
	// Only a refused connection establishes that a stream socket has no listener.
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return nil, fmt.Errorf("cannot verify socket is stale: %w", err)
	}

	current, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, current) || current.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("socket path changed during startup: %s", path)
	}
	if err := os.Remove(path); err != nil {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	return net.Listen("unix", path)
}

func newCollectorHTTPServer(ctx context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      250 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Return the resolved address so the listener binds exactly the IP we checked.
func collectorHTTPAddress(address, allowRemote string) (string, error) {
	resolved, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return "", fmt.Errorf("COLLECTOR_HTTP_ADDR: cannot resolve listen address")
	}
	if allowRemote != "1" && !resolved.IP.IsLoopback() {
		return "", fmt.Errorf("COLLECTOR_HTTP_ADDR must resolve to a loopback address; set COLLECTOR_ALLOW_REMOTE=1 to explicitly allow unauthenticated remote access")
	}
	return resolved.String(), nil
}
