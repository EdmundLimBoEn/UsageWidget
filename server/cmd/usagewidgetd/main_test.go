package main

import (
	"context"
	"net"
	"net/http"
	"testing"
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
