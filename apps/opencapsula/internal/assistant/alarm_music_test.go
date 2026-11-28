package assistant

import (
	"context"
	"encoding/binary"
	"io"
	"log"
	"testing"

	"capsulad/apps/opencapsula/internal/config"
	"capsulad/sdk/capsulad"
)

func TestAlarmMusicOnlyUsesMatchingLiveSource(t *testing.T) {
	a := New(context.Background(), capsulad.Env{}, nil, log.New(io.Discard, "", 0))
	a.cfg.Token = "original-token"
	a.cfg.DeviceID = "original-device"
	original := a.cfg
	source := alarmSourceFor(original)
	allowed := func(source alarmSource) bool {
		_, finish := a.beginAlarmMusic(a.ctx, source)
		if finish == nil {
			return false
		}
		finish()
		return true
	}
	if allowed(source) {
		t.Fatal("offline alarm tried to use server music")
	}
	ctx, disconnect := context.WithCancel(a.ctx)
	defer disconnect()
	s := newSession(a, nil, original)
	s.ctx = ctx
	a.alarmSession = s
	if !allowed(source) {
		t.Fatal("matching live connection rejected")
	}
	for _, change := range []struct {
		key   string
		value string
	}{
		{config.KeyServerURL, `"wss://another.example/v1/stream"`},
		{config.KeyToken, `"another-token"`},
		{config.KeyDeviceID, `"another-device"`},
	} {
		t.Run(change.key, func(t *testing.T) {
			music, finish := a.beginAlarmMusic(a.ctx, source)
			if finish == nil {
				t.Fatal("matching connection did not start a music scope")
			}
			a.onSettings(&capsulad.SettingsChanged{Values: []capsulad.SettingValue{{Key: config.KeyFollowUp, ValueJSON: `false`}}})
			if music.Err() != nil {
				t.Fatal("unrelated setting canceled alarm music")
			}
			a.onSettings(&capsulad.SettingsChanged{Values: []capsulad.SettingValue{{Key: change.key, ValueJSON: change.value}}})
			if music.Err() != context.Canceled {
				t.Fatal("profile change did not cancel in-flight alarm music")
			}
			finish()
			updated := alarmSourceFor(a.cfg)
			if allowed(source) || allowed(updated) {
				t.Fatal("music permitted with mismatched emitting and current settings")
			}
			s.dialConfig = a.cfg
			if allowed(source) || !allowed(updated) {
				t.Fatal("replacement connection did not enforce the emitting profile")
			}
			a.cfg, s.dialConfig = original, original
		})
	}
	disconnect()
	if allowed(source) {
		t.Fatal("closed connection allowed a stale music request")
	}
}

func TestAlarmMusicAttenuation(t *testing.T) {
	for _, tc := range []struct {
		volume int
		want   []int16
	}{
		{0, []int16{-32768, 0, 32767}},
		{25, []int16{-8192, 0, 8191}},
		{100, []int16{-32768, 0, 32767}},
	} {
		pcm := []byte{0, 128, 0, 0, 255, 127}
		attenuateAlarmPCM(pcm, tc.volume)
		for i, want := range tc.want {
			if got := int16(binary.LittleEndian.Uint16(pcm[2*i:])); got != want {
				t.Errorf("volume %d sample %d = %d, want %d", tc.volume, i, got, want)
			}
		}
	}
}
