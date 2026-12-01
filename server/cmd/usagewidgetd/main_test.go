package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestServeFailureExitsNonzero(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	pollDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(pollDone)
	}()

	if code := serveUntilShutdown(ctx, stop, []*http.Server{{}}, []net.Listener{listener}, pollDone); code == 0 {
		t.Fatal("Serve failure returned a successful process exit code")
	}
}

func TestGracefulShutdownExitsZero(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	ctx, stop := context.WithCancel(context.Background())
	stop()
	pollDone := make(chan struct{})
	close(pollDone)

	if code := serveUntilShutdown(ctx, stop, []*http.Server{{}}, []net.Listener{listener}, pollDone); code != 0 {
		t.Fatalf("graceful shutdown returned exit code %d", code)
	}
}

func TestShutdownBoundsPollJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		stop()
		started := time.Now()
		if code := serveUntilShutdown(ctx, stop, nil, nil, make(chan struct{})); code == 0 {
			t.Fatal("unfinished poll returned a successful process exit code")
		}
		if elapsed := time.Since(started); elapsed != 10*time.Second {
			t.Fatalf("poll join took %v, want 10s", elapsed)
		}
	})
}
