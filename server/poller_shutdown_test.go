package server

import (
	"context"
	"testing"
	"testing/synctest"
)

type shutdownBlockingSource struct {
	started chan context.Context
	release chan struct{}
}

func (*shutdownBlockingSource) SourceName() string { return "test" }

func (s *shutdownBlockingSource) Fetch(ctx context.Context) ([]byte, error) {
	s.started <- ctx
	<-s.release
	return nil, ctx.Err()
}

func TestDaemonCancellationJoinsInFlightPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t)
		source := &shutdownBlockingSource{started: make(chan context.Context, 1), release: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		poller := NewPollerWithContext(ctx, store, source, noopNotifier{}, nil)
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			poller.Run(ctx)
		}()
		fetchCtx := <-source.started
		cancel()
		synctest.Wait()
		if fetchCtx.Err() != context.Canceled {
			t.Error("daemon cancellation did not cancel shared collection")
		}
		select {
		case <-pollDone:
			t.Error("poll loop exited before collection finished")
		default:
		}
		if got := poller.PollNow(context.Background()); got.Error != context.Canceled.Error() {
			t.Errorf("poll admitted after daemon cancellation: %+v", got)
		}
		close(source.release)
		<-pollDone
		outcomes, err := store.RecentPollOutcomes(1)
		if err != nil || len(outcomes) != 1 || outcomes[0].Error != context.Canceled.Error() {
			t.Errorf("expected persisted cancellation outcome, got %+v, err=%v", outcomes, err)
		}
	})
}
