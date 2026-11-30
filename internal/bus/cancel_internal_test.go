package bus

import (
	"context"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestInternalCancelledCallDoesNotInvokeHandler(t *testing.T) {
	b := newTestBus(t)
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
	invoked := false
	if err := b.RegisterInternal("app", "run", func(context.Context, string, string, []byte, func([]byte) error) error {
		invoked = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream := &fakeCallStream{ctx: ctx, requests: []*frameworkv1.RoutedCallRequest{
		routedStart("app", "run"),
		{Message: &frameworkv1.RoutedCallRequest_HalfClose{HalfClose: &frameworkv1.CallHalfClose{}}},
	}}
	if err := b.Call(stream); status.Code(err) != codes.Canceled {
		t.Fatalf("call error = %v, want canceled", err)
	}
	if invoked {
		t.Fatal("handler invoked after cancellation")
	}
}

func TestInternalCallContextCauseAfterHandler(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
	}{
		{"deadline", codes.DeadlineExceeded},
		{"canceled", codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
			entered := make(chan struct{})
			if err := b.RegisterInternal("app", "run", func(ctx context.Context, _, _ string, _ []byte, _ func([]byte) error) error {
				close(entered)
				<-ctx.Done()
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := routedStart("app", "run")
			if tc.code == codes.DeadlineExceeded {
				start.GetRunStart().TimeoutMs = 20
			}
			stream := &fakeCallStream{ctx: ctx, requests: []*frameworkv1.RoutedCallRequest{start}}
			done := make(chan error, 1)
			go func() { done <- b.Call(stream) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("handler did not start")
			}
			if tc.code == codes.Canceled {
				cancel()
			}
			select {
			case err := <-done:
				if status.Code(err) != tc.code {
					t.Fatalf("call error = %v, want %v", err, tc.code)
				}
			case <-time.After(time.Second):
				t.Fatal("call did not end")
			}
		})
	}
}

func TestInternalDeadlineBeforeDispatch(t *testing.T) {
	b := newTestBus(t)
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
	invoked := make(chan struct{}, 1)
	if err := b.RegisterInternal("app", "run", func(context.Context, string, string, []byte, func([]byte) error) error {
		invoked <- struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := routedStart("app", "run")
	start.GetRunStart().TimeoutMs = 20
	stream := &gatedCallStream{
		fakeCallStream: &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{start}},
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	defer close(stream.release)
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()
	select {
	case err := <-done:
		if status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("call error = %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not time out")
	}
	select {
	case <-invoked:
		t.Fatal("handler invoked after deadline")
	default:
	}
}

func TestInternalUnregisterDoesNotWaitForTerminalWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"handler error", status.Error(codes.Internal, "failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
			if err := b.RegisterInternal("app", "run", func(context.Context, string, string, []byte, func([]byte) error) error {
				return tc.err
			}); err != nil {
				t.Fatal(err)
			}
			stream := &blockedSendStream{
				fakeCallStream: &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "run")}},
				entered: make(chan struct{}), release: make(chan struct{}),
			}
			defer close(stream.release)
			done := make(chan error, 1)
			go func() { done <- b.Call(stream) }()
			select {
			case <-stream.entered:
			case <-time.After(time.Second):
				t.Fatal("terminal write did not start")
			}
			stopped := make(chan struct{})
			go func() { b.UnregisterInternal("app"); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("unregister blocked on terminal write")
			}
		})
	}
}
