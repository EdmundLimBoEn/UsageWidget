package main

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"usagewidget/server"
)

func TestCollectorHTTPAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "127.42.1.2:8080", "[::1]:8080", "localhost:8080"} {
		t.Run(address, func(t *testing.T) {
			resolved, err := collectorHTTPAddress(address, "")
			if err != nil {
				t.Fatal(err)
			}
			host, _, err := net.SplitHostPort(resolved)
			if err != nil || !net.ParseIP(host).IsLoopback() {
				t.Fatalf("not pinned to loopback: %q", resolved)
			}
		})
	}
	for _, address := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "192.168.1.2:8080", "203.0.113.1:8080", "[2001:db8::1]:8080"} {
		t.Run(address, func(t *testing.T) {
			for _, optIn := range []string{"", "0", "true", " 1"} {
				if _, err := collectorHTTPAddress(address, optIn); err == nil || !strings.Contains(err.Error(), "COLLECTOR_ALLOW_REMOTE=1") {
					t.Fatal("remote bind must require explicit opt-in and explain how")
				}
			}
			if _, err := collectorHTTPAddress(address, "1"); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, optIn := range []string{"", "1"} {
		if _, err := collectorHTTPAddress("127.0.0.1:invalid-port", optIn); err == nil {
			t.Fatal("invalid address accepted")
		}
	}
}

func TestCollectorSocketPreservesRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collector.sock")
	const contents = "keep this file"
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	if listener, err := listenCollectorSocket(path); err == nil {
		listener.Close()
		t.Fatal("expected regular file to be refused")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != contents {
		t.Fatalf("regular file was not preserved: %q, %v", got, err)
	}
}

func TestCollectorSocketPreservesActiveListener(t *testing.T) {
	path := collectorSocketTestPath(t)
	first, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	if second, err := listenCollectorSocket(path); err == nil {
		second.Close()
		t.Fatal("expected active socket to be refused")
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatalf("original listener no longer reachable: %v", err)
	}
	defer conn.Close()
}

func TestCollectorSocketReclaimsStaleSocket(t *testing.T) {
	path := collectorSocketTestPath(t)
	first, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	first.SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected stale socket: %v", err)
	}

	listener, err := listenCollectorSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatalf("replacement listener is not reachable: %v", err)
	}
	defer conn.Close()
}

func collectorSocketTestPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix filesystem socket semantics")
	}
	return filepath.Join(t.TempDir(), "collector.sock")
}

func TestCollectorShutdownJoinsBothListeners(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	unix, err := net.Listen("unix", collectorSocketTestPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()

	marker := filepath.Join(t.TempDir(), "started")
	binary := filepath.Join(t.TempDir(), "blocked-collector")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ntouch \"$1\"\nexec sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	collection := server.NewCollectorWithArgs(binary, []string{marker}).Handler()
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	finish := make(chan struct{}, 2)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		collection.ServeHTTP(w, r)
		if r.Context().Err() == context.Canceled {
			canceled <- struct{}{}
		}
		// Simulate collection cleanup after cancellation.
		<-release
		finish <- struct{}{}
	})
	servers := []*http.Server{newCollectorHTTPServer(ctx, handler), newCollectorHTTPServer(ctx, handler)}
	done := make(chan error, 1)
	go func() {
		done <- serveCollector(ctx, stop, servers, []net.Listener{unix, tcp})
	}()

	var conns []net.Conn
	for _, listener := range []net.Listener{unix, tcp} {
		conn, err := net.Dial(listener.Addr().Network(), listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conns = append(conns, conn)
		if _, err := conn.Write([]byte("GET /usage HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("collection did not start")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("collection command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	stop()
	for range 2 {
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("collector lifetime did not cancel request")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("collector returned while collection cleanup was blocked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Release both handlers without disconnecting the clients.
	release <- struct{}{}
	select {
	case err := <-done:
		t.Fatalf("collector returned while second collection cleanup was blocked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not return after both collections finished")
	}
	for _, conn := range conns {
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("expected canceled collection to return 504, got %d", resp.StatusCode)
		}
	}
	if len(finish) != 2 {
		t.Fatal("collector returned before both collections finished")
	}
}
