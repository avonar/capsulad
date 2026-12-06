package daemon

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/presentations"
)

type routingWatchStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *frameworkv1.RoutingState
	gate chan struct{}
}

func (s *routingWatchStream) Context() context.Context { return s.ctx }
func (s *routingWatchStream) Send(state *frameworkv1.RoutingState) error {
	if s.gate != nil {
		<-s.gate
	}
	s.sent <- state
	return nil
}

// WatchRouting follows the router's change notifications instead of polling:
// the current state first, one message per actual change promptly, nothing
// while nothing changes, and a slow stream converges on the latest revision
// instead of replaying every intermediate one.
func TestWatchRoutingFollowsChangesWithoutPolling(t *testing.T) {
	d, _, _ := pacingDaemon(t, ids.NewClock())
	d.router.Recompute(pacingRing, "test start")
	ctx, cancel := context.WithCancel(context.Background())
	stream := &routingWatchStream{ctx: ctx, sent: make(chan *frameworkv1.RoutingState, 64)}
	done := make(chan error, 1)
	go func() {
		done <- (&routingService{d: d}).WatchRouting(&frameworkv1.WatchRoutingRequest{ResourceId: pacingRing}, stream)
	}()
	next := func(within time.Duration) *frameworkv1.RoutingState {
		t.Helper()
		select {
		case state := <-stream.sent:
			return state
		case <-time.After(within):
			t.Fatalf("no routing update within %v", within)
			return nil
		}
	}
	quiet := func() {
		t.Helper()
		select {
		case state := <-stream.sent:
			t.Fatalf("unexpected routing update %+v", state)
		case <-time.After(300 * time.Millisecond):
		}
	}
	initial := next(time.Second)
	if initial.Revision != d.router.Current(pacingRing).Revision || initial.SelectedPresentationId != "" {
		t.Fatalf("initial state = %+v", initial)
	}
	quiet()

	// A recompute of another resource does not wake this stream.
	d.router.Recompute(pacingSegment, "unrelated")
	quiet()

	// A capture arrives well inside the old 250 ms poll period. Opening the
	// presentation and acquiring it are two recomputes (two revisions); a
	// stream may see both or only the latest, always in order.
	p := captureWith(t, d, pacingRing, presentations.Ring, presentations.RingFrame([]backend.RGB{{R: 1}}))
	previous := initial.Revision
	for {
		got := next(100 * time.Millisecond)
		if got.Revision <= previous {
			t.Fatalf("revision %d after %d", got.Revision, previous)
		}
		previous = got.Revision
		if got.SelectedPresentationId == p.ID {
			if got.Revision != d.router.Current(pacingRing).Revision {
				t.Fatalf("captured state = %+v", got)
			}
			break
		}
	}
	quiet()

	// A slow consumer: hold the next Send while many changes happen. The
	// stream then delivers the state it was sending and converges on the
	// latest revision with one more message, not one per change.
	stream.gate = make(chan struct{})
	d.router.Recompute(pacingRing, "burst 0")
	time.Sleep(50 * time.Millisecond) // the handler is now blocked in Send
	for range 20 {
		d.router.Recompute(pacingRing, "burst")
	}
	latest := d.router.Current(pacingRing).Revision
	close(stream.gate)
	first := next(time.Second)
	if first.Revision == latest {
		t.Fatalf("blocked send already carried the latest revision %d", latest)
	}
	if last := next(time.Second); last.Revision != latest {
		t.Fatalf("converged on revision %d, want %d", last.Revision, latest)
	}
	quiet()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("WatchRouting did not end with its stream")
	}
}
