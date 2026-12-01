package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"usagewidget/server"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--migrate-db" {
		store, err := server.OpenStore(os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		if err := store.Close(); err != nil {
			log.Fatal(err)
		}
		return
	}
	os.Exit(run())
}

func run() int {
	cfg, err := server.LoadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	store, err := server.OpenStoreWithDeviceLimit(cfg.DBPath, cfg.MaxDevices)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer store.Close()

	source := server.NewUsageSourceFromConfig(cfg)
	log.Printf("usage source: %s", source.SourceName())

	notifier, err := server.NewNotifier(cfg)
	if err != nil {
		log.Printf("notifier: %v; continuing without push", err)
		notifier, _ = server.NewNotifier(server.Config{})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	api := server.NewAPI(cfg, store, source)
	poller := server.NewPollerWithContext(ctx, store, source, notifier, api)
	api.SetPoller(poller)
	api.SetNotifier(notifier)

	mainServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           server.WithManualPollWriteDeadline(api.Handler()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      95 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	mainListener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.ListenAddr, err)
	}

	servers := []*http.Server{mainServer}
	listeners := []net.Listener{mainListener}

	api.SetPolling(true)
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		poller.Run(ctx)
	}()

	return serveUntilShutdown(ctx, stop, servers, listeners, pollDone)
}

func serveUntilShutdown(ctx context.Context, stop context.CancelFunc, servers []*http.Server, listeners []net.Listener, pollDone <-chan struct{}) int {
	errCh := make(chan error, len(servers))
	var serveWG sync.WaitGroup
	for i := range servers {
		srv, listener := servers[i], listeners[i]
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			log.Printf("listening on %s", srv.Addr)
			if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
	}

	exitCode := 0
	select {
	case <-ctx.Done():
	case err := <-errCh:
		log.Printf("http server: %v", err)
		exitCode = 1
		stop()
	}
	log.Printf("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var shutdownWG sync.WaitGroup
	for _, srv := range servers {
		shutdownWG.Add(1)
		go func() {
			defer shutdownWG.Done()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				log.Printf("shutdown %s: %v", srv.Addr, err)
			}
		}()
	}
	shutdownWG.Wait()
	serveWG.Wait()
	select {
	case <-pollDone:
	case <-shutdownCtx.Done():
		// The HTTP shutdown may have consumed the entire grace period.
		select {
		case <-pollDone:
		default:
			log.Printf("poll shutdown: %v", shutdownCtx.Err())
			exitCode = 1
		}
	}
	// A Serve failure can race with the shutdown signal.
	select {
	case err := <-errCh:
		log.Printf("http server: %v", err)
		exitCode = 1
	default:
	}
	return exitCode
}
