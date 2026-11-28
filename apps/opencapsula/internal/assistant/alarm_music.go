package assistant

import (
	"context"
	"encoding/binary"
	"io"
	"time"

	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/servermedia"
	"capsulad/sdk/capsulad"
)

type alarmSource struct {
	serverURL string
	token     string
	deviceID  string
}

func alarmSourceFor(cfg config.Config) alarmSource {
	return alarmSource{serverURL: cfg.ServerURL, token: cfg.Token, deviceID: cfg.DeviceID}
}

// Alarm requests are tied to the connection profile that emitted the schedule.
// A replacement link for the same profile may serve the music; an outage or a
// change of origin, identity or credentials leaves only the local chime.
func (a *Assistant) beginAlarmMusic(parent context.Context, source alarmSource) (context.Context, func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.alarmSession
	if source.serverURL == "" || s == nil || s.ctx.Err() != nil || a.cancelAlarmMusic != nil ||
		source != alarmSourceFor(s.dialConfig) || source != alarmSourceFor(a.cfg) {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(parent)
	stopLinkWatch := context.AfterFunc(s.ctx, cancel)
	a.cancelAlarmMusic = cancel
	return ctx, func() {
		stopLinkWatch()
		cancel()
		a.mu.Lock()
		a.cancelAlarmMusic = nil
		a.mu.Unlock()
	}
}

func (a *Assistant) playAlarmMusic(parent context.Context, source alarmSource, query string, volume int) {
	if query == "" {
		return
	}
	ctx, finish := a.beginAlarmMusic(parent, source)
	if finish == nil {
		return
	}
	defer finish()
	// Native DNS/TLS takes a real deadline. The independent startup watchdog
	// covers request I/O and first audio without limiting track playback.
	const startupBudget = 5 * time.Second
	deadline := time.Now().Add(startupBudget)
	startupCtx, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	startup := time.AfterFunc(time.Until(deadline), cancelStartup)
	defer startup.Stop()
	track, err := servermedia.OpenWithDialDeadline(startupCtx, a.env, source.serverURL, source.token, "q", query, deadline)
	if err != nil {
		return
	}
	defer track.Close()

	buf := make([]byte, 1920) // 20 ms, mono S16LE at 48 kHz
	n, readErr := io.ReadFull(track, buf)
	if n == 0 || n%2 != 0 || !startup.Stop() || startupCtx.Err() != nil {
		return
	}
	playback, err := a.client.OpenPlayback(ctx, "audio.output.speaker", capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 1,
	}, "")
	if err != nil {
		return
	}
	defer playback.Abort()
	for {
		if n%2 != 0 || ctx.Err() != nil {
			return
		}
		if n > 0 {
			attenuateAlarmPCM(buf[:n], volume)
			if err := playback.Write(buf[:n]); err != nil {
				return
			}
		}
		if readErr != nil {
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				_ = playback.Close()
			}
			return
		}
		// Read ahead one chunk at most and do not outrun the normal mixer.
		next := time.Now().Add(20 * time.Millisecond)
		n, readErr = io.ReadFull(track, buf)
		if wait := time.Until(next); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func attenuateAlarmPCM(pcm []byte, volume int) {
	if volume == 0 || volume == 100 {
		return
	}
	for i := 0; i < len(pcm); i += 2 {
		sample := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(sample*volume/100)))
	}
}
