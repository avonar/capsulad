package assistant

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/ring"
	"capsulad/sdk/capsulad"
)

const (
	alarmLate       = 2 * time.Minute
	alarmDuration   = 10 * time.Minute
	maxRecentAlarms = 1024
)

type scheduledAlarm struct {
	ring protocol.AlarmRing
	at   time.Time
}

// alarmClock belongs to the app, never to a websocket. Its mutex covers the
// pending snapshot, timer generation and ownership through output cleanup.
type alarmClock struct {
	mu      sync.Mutex
	ctx     context.Context
	play    func(context.Context, protocol.AlarmRing, alarmSource)
	pending []scheduledAlarm
	source  alarmSource
	fired   map[string]time.Time
	timer   *time.Timer
	epoch   uint64
	cancel  context.CancelFunc
	done    chan struct{}
}

func (c *alarmClock) start(ctx context.Context, play func(context.Context, protocol.AlarmRing, alarmSource)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctx, c.play = ctx, play
	c.fired = make(map[string]time.Time)
}

func (c *alarmClock) close() {
	c.mu.Lock()
	c.ctx, c.pending = nil, nil
	c.armLocked()
	done := c.done
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (c *alarmClock) active() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancel != nil
}

// dismiss is safe on the SDK event thread: the ring goroutine owns cleanup.
func (c *alarmClock) dismiss() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel == nil {
		return false
	}
	c.cancel()
	return true
}

// replace accepts a protocol-validated, complete snapshot. A snapshot changes
// what is upcoming, not an occurrence that has already started.
func (c *alarmClock) replace(now time.Time, rings []protocol.AlarmRing, source alarmSource) {
	pending := make([]scheduledAlarm, len(rings))
	for i, r := range rings {
		pending[i] = scheduledAlarm{ring: r, at: now.Add(time.Duration(r.InMS) * time.Millisecond)}
	}
	slices.SortStableFunc(pending, func(a, b scheduledAlarm) int { return a.at.Compare(b.at) })
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx == nil || c.ctx.Err() != nil {
		return
	}
	c.pending, c.source = pending, source
	c.armLocked()
}

func (c *alarmClock) armLocked() {
	c.epoch++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if c.ctx == nil || c.ctx.Err() != nil || c.cancel != nil || len(c.pending) == 0 {
		return
	}
	epoch := c.epoch
	c.timer = time.AfterFunc(time.Until(c.pending[0].at), func() { c.fire(epoch, time.Now()) })
}

func (c *alarmClock) fire(epoch uint64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.epoch || c.ctx == nil || c.ctx.Err() != nil || c.cancel != nil {
		return
	}
	for id, at := range c.fired {
		if now.Sub(at) >= 2*alarmLate {
			delete(c.fired, id)
		}
	}
	for len(c.pending) > 0 && !c.pending[0].at.After(now) {
		next := c.pending[0]
		c.pending[0] = scheduledAlarm{}
		c.pending = c.pending[1:]
		last, seen := c.fired[next.ring.AlarmID]
		if now.Sub(next.at) >= alarmLate || (seen && next.at.Sub(last) < alarmLate) ||
			(!seen && len(c.fired) >= maxRecentAlarms) {
			continue
		}
		c.fired[next.ring.AlarmID] = next.at
		ctx, cancel := context.WithTimeout(c.ctx, alarmDuration)
		done := make(chan struct{})
		c.cancel, c.done = cancel, done
		source := c.source
		go func() {
			c.play(ctx, next.ring, source)
			cancel()
			c.mu.Lock()
			c.cancel, c.done = nil, nil
			c.armLocked()
			close(done)
			c.mu.Unlock()
		}()
		break
	}
	c.armLocked()
}

func (a *Assistant) playAlarm(ctx context.Context, alarm protocol.AlarmRing, source alarmSource) {
	a.mu.Lock()
	s := a.alarmSession
	a.mu.Unlock()
	if s != nil {
		if active := s.cancelForAlarm(); active != nil {
			select {
			case <-active.stopped:
			case <-ctx.Done():
				return
			}
		}
	}
	if ctx.Err() != nil {
		return
	}

	// A separate lease ensures that session shutdown or reconnect does not
	// release the alarm, and the router restores the prior baseline on close.
	a.alarmRingMu.Lock()
	pres, err := a.client.OpenCapturePresentation(ctx, ring.ResourceID)
	if err == nil {
		defer pres.Close()
		var pixels [12]capsulad.RGB
		for i := range pixels {
			pixels[i] = capsulad.RGB{R: 190, G: 80}
		}
		if err = pres.Ring(pixels[:]); err == nil {
			var capture *capsulad.Capture
			capture, err = a.client.OpenQuietCapture(ctx, ring.ResourceID, pres.ID())
			if err == nil {
				defer capture.Close()
			}
		}
	}
	a.alarmRingMu.Unlock()
	if err != nil && ctx.Err() == nil {
		a.log.Printf("opencapsula: alarm ring unavailable: %v", err)
	}

	a.playAlarmMusic(ctx, source, alarm.Music, alarm.Volume)
	if ctx.Err() != nil {
		return
	}
	// The fallback is self-contained and respects the normal output controls.
	pcm := alarmChime(alarm.Volume)
	for ctx.Err() == nil {
		start := time.Now()
		format := capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1}
		playback, err := a.client.OpenPlayback(ctx, "audio.output.speaker", format, "")
		if err == nil {
			if err = playback.Write(pcm); err == nil {
				err = playback.Close()
			}
			if err != nil {
				_ = playback.Abort()
			}
		}
		if err != nil && ctx.Err() == nil {
			a.log.Printf("opencapsula: alarm chime: %v", err)
		}
		timer := time.NewTimer(time.Until(start.Add(1400 * time.Millisecond)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func alarmChime(volume int) []byte {
	const rate, tone, gap = 16000, 1760, 1440 // 110 ms tone, 90 ms gap
	gain := 0.65
	if volume > 0 {
		gain = min(gain, float64(volume)/100)
	}
	pcm := make([]byte, 2*(3*(tone+gap)+tone))
	for i := range tone {
		fade := min(1, float64(min(i, tone-1-i))/80)
		value := int16(32767 * gain * fade * math.Sin(2*math.Pi*988*float64(i)/rate))
		for beat := range 4 {
			binary.LittleEndian.PutUint16(pcm[2*(beat*(tone+gap)+i):], uint16(value))
		}
	}
	return pcm
}
