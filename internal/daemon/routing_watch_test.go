package daemon

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
)

const (
	watchRing    = "light.ring.main"
	watchSegment = "display.segment.front"
)

// routingWatchDaemon is just enough daemon for applyRouting and
// WatchRouting: a router over a presentation manager, without an output loop.
func routingWatchDaemon(t *testing.T) *Daemon {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 1000, "")
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		clock: clock, logs: logs, lastSel: map[string]string{},
		resources: map[string]*frameworkv1.ResourceInfo{
			watchRing:    {ResourceId: watchRing, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
			watchSegment: {ResourceId: watchSegment, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY},
		},
	}
	d.pres = presentations.NewManager(clock, logs, func(resourceID string) {
		d.router.Recompute(resourceID, "presentation changed")
	})
	d.router = routing.New(clock, logs, d.pres)
	d.router.SetOnChange(d.applyRouting)
	d.router.SetResourceClass(watchRing, "ring")
	d.router.SetResourceClass(watchSegment, "display")
	return d
}

type routingWatchStream struct {
	grpc.ServerStream
	ctx     context.Context
	sent    chan *frameworkv1.RoutingState
	gate    chan struct{}
	blocked chan struct{}
}

func (s *routingWatchStream) Context() context.Context { return s.ctx }
func (s *routingWatchStream) Send(state *frameworkv1.RoutingState) error {
	if s.gate != nil {
		if s.blocked != nil {
			select {
			case s.blocked <- struct{}{}:
			default:
			}
		}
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
	d := routingWatchDaemon(t)
	d.router.Recompute(watchRing, "test start")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &routingWatchStream{ctx: ctx, sent: make(chan *frameworkv1.RoutingState, 64)}
	done := make(chan error, 1)
	go func() {
		done <- (&routingService{d: d}).WatchRouting(&frameworkv1.WatchRoutingRequest{ResourceId: watchRing}, stream)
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
	if initial.Revision != d.router.Current(watchRing).Revision || initial.SelectedPresentationId != "" {
		t.Fatalf("initial state = %+v", initial)
	}
	quiet()

	// A recompute of another resource does not wake this stream.
	d.router.Recompute(watchSegment, "unrelated")
	quiet()

	// A capture arrives well inside the old 250 ms poll period. Opening the
	// presentation and acquiring it are two recomputes (two revisions); a
	// stream may see both or only the latest, always in order.
	p := d.pres.Open(watchRing, "test.watch", "watch-run", presentations.Ring)
	if err := d.pres.Update(p, presentations.RingFrame([]backend.RGB{{R: 1}})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Acquire(watchRing, p.AppID, p.RunID, p.ID, routing.TouchNone); err != nil {
		t.Fatal(err)
	}
	previous := initial.Revision
	for {
		got := next(100 * time.Millisecond)
		if got.Revision <= previous {
			t.Fatalf("revision %d after %d", got.Revision, previous)
		}
		previous = got.Revision
		if got.SelectedPresentationId == p.ID {
			if got.Revision != d.router.Current(watchRing).Revision {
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
	stream.blocked = make(chan struct{}, 1)
	d.router.Recompute(watchRing, "burst 0")
	select {
	case <-stream.blocked:
	case <-time.After(time.Second):
		t.Fatal("the watch handler did not reach Send")
	}
	for range 20 {
		d.router.Recompute(watchRing, "burst")
	}
	latest := d.router.Current(watchRing).Revision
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
