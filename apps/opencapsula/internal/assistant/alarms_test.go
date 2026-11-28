package assistant

import (
	"context"
	"encoding/binary"
	"io"
	"log"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/websocket"
)

func TestAlarmSnapshotSurvivesSessionAndGestureDismisses(t *testing.T) {
	a := New(context.Background(), capsulad.Env{}, nil, log.New(io.Discard, "", 0))
	ctx, disconnect := context.WithCancel(a.ctx)
	defer disconnect()
	s := newSession(a, nil, config.Default())
	s.ctx = ctx
	ringing := make(chan string, 1)
	released := make(chan struct{})
	a.alarms.start(a.ctx, func(ctx context.Context, alarm protocol.AlarmRing, source alarmSource) {
		if source != alarmSourceFor(s.dialConfig) {
			ringing <- "unexpected snapshot source"
			return
		}
		ringing <- alarm.AlarmID
		<-ctx.Done()
		close(released)
	})
	defer a.alarms.close()
	input := []inboundFrame{
		{op: websocket.OpText, payload: []byte(`{"type":"alarms","alarms":{"rings":[{"alarm_id":"timer","in_ms":60000}]}}`)},
		{op: websocket.OpText, payload: []byte(`{"type":"alarms","alarms":{"rings":[{"alarm_id":"bad","in_ms":9223372036854775807}]}}`)},
		{err: io.EOF},
	}
	queue := make(chan inboundFrame, len(input))
	readInbound(s.ctx, func(context.Context) (websocket.Opcode, []byte, error) {
		next := input[0]
		input = input[1:]
		return next.op, next.payload, next.err
	}, queue)
	if len(queue) != 3 {
		t.Fatalf("got %d inbound events, want two frames and EOF", len(queue))
	}
	for range 2 {
		frame := <-queue
		if frame.err != nil {
			t.Fatalf("terminal read overtook buffered frame: %v", frame.err)
		}
		s.dispatch(frame)
	}
	if frame := <-queue; frame.err != io.EOF {
		t.Fatalf("expected terminal EOF after the snapshots, got %v", frame)
	}
	disconnect()
	fireAlarmAt(t, &a.alarms, "timer")
	select {
	case id := <-ringing:
		if id != "timer" {
			t.Fatalf("unexpected alarm %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduled alarm did not ring while offline")
	}
	generation := a.ring.Generation()
	a.showDisconnected()
	if a.ring.Generation() != generation {
		t.Fatal("transient disconnect feedback competed with the ringing alarm")
	}
	a.onActivation(&capsulad.Activation{ID: "touch", Origin: capsulad.ActivationOriginTouch, HoldToTalk: true})
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("touch did not stop the alarm")
	}
	if len(a.activations) != 0 || len(a.releases) != 0 {
		t.Fatal("dismissal press leaked into a new turn")
	}
}

func TestAlarmReplacementOrderingAndDeduplication(t *testing.T) {
	var c alarmClock
	ringing := make(chan string, 2)
	c.start(context.Background(), func(ctx context.Context, alarm protocol.AlarmRing, _ alarmSource) {
		ringing <- alarm.AlarmID
		<-ctx.Done()
	})
	defer c.close()
	now := time.Now().Add(time.Hour)
	c.replace(now, []protocol.AlarmRing{{AlarmID: "removed"}}, alarmSource{})
	old := c.epoch
	c.replace(now, []protocol.AlarmRing{{AlarmID: "second", InMS: 1000}, {AlarmID: "first"}}, alarmSource{})
	c.fire(old, now)
	if c.active() {
		t.Fatal("replaced timer callback started a ring")
	}
	fireAlarmAt(t, &c, "first")
	// Replace during the active alarm, retaining the replayed occurrence and
	// the second distinct due ID. Nothing else may start until cleanup.
	c.replace(now, []protocol.AlarmRing{{AlarmID: "first"}, {AlarmID: "second", InMS: 1000}}, alarmSource{})
	c.fire(c.epoch, now.Add(time.Second))
	assertAlarm(t, ringing, "first")
	select {
	case id := <-ringing:
		t.Fatalf("concurrent ring %q", id)
	default:
	}
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	if !c.dismiss() {
		t.Fatal("no alarm to dismiss")
	}
	<-done
	c.mu.Lock()
	epoch := c.epoch
	c.mu.Unlock()
	c.fire(epoch, now.Add(time.Second))
	assertAlarm(t, ringing, "second")
	c.replace(now, nil, alarmSource{})
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) != 0 || c.cancel == nil {
		t.Fatal("empty snapshot should clear upcoming alarms but keep the active ring")
	}
}

func fireAlarmAt(t *testing.T, c *alarmClock, id string) {
	t.Helper()
	c.mu.Lock()
	if len(c.pending) == 0 || c.pending[0].ring.AlarmID != id {
		c.mu.Unlock()
		t.Fatalf("expected %q at head of schedule", id)
	}
	epoch, at := c.epoch, c.pending[0].at
	c.mu.Unlock()
	c.fire(epoch, at)
}

func assertAlarm(t *testing.T, ringing <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ringing:
		if got != want {
			t.Fatalf("ring = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("no ring for %q", want)
	}
}

func TestAlarmChimeIsAudibleAndGainBounded(t *testing.T) {
	for volume, maxAmplitude := range map[int]int{0: 21299, 1: 328, 100: 21299} {
		peak := 0
		pcm := alarmChime(volume)
		for i := 0; i < len(pcm); i += 2 {
			value := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
			peak = max(peak, value, -value)
		}
		if peak < maxAmplitude/2 || peak > maxAmplitude {
			t.Errorf("volume %d: peak = %d, expected audible PCM capped at %d", volume, peak, maxAmplitude)
		}
	}
}

func TestStaleAlarmDoesNotRing(t *testing.T) {
	var c alarmClock
	c.start(context.Background(), func(context.Context, protocol.AlarmRing, alarmSource) {})
	defer c.close()
	now := time.Now().Add(time.Hour)
	c.replace(now, []protocol.AlarmRing{{AlarmID: "stale"}}, alarmSource{})
	c.fire(c.epoch, now.Add(alarmLate))
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) != 0 || len(c.fired) != 0 || c.cancel != nil {
		t.Fatal("stale occurrence was not silently discarded")
	}
}
