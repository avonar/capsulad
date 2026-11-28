package daemon

import (
	"context"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/settings"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type speakerConversationStream struct {
	grpc.ServerStream
	ctx     context.Context
	started chan string
}

func (s *speakerConversationStream) Context() context.Context { return s.ctx }
func (s *speakerConversationStream) Send(event *frameworkv1.ConversationEvent) error {
	if event.GetStarted() != nil {
		s.started <- event.GetStarted().ConversationId
	}
	return nil
}

func TestAssistantSpeakerControlAuthorizationAndVolume(t *testing.T) {
	d := airPlayVolumeDaemon(t)
	runID, _, _, err := d.Launch(airPlayReceiverAppID, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, d, airPlayReceiverAppID, 10*time.Second)
	run, ok := d.sup.Get(runID)
	if !ok {
		t.Fatal("missing ready run")
	}
	patch := settings.UserSettings{Wakewords: []settings.WakewordBinding{{ModelID: "speaker-test", AppID: airPlayReceiverAppID, Enabled: true}}}
	if _, err := d.user.Update(0, patch, []string{"wakewords"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(airPlayVolumeContext(runID, run.PID, true))
	defer cancel()
	svc := &assistantService{d: d}
	stream := &speakerConversationStream{ctx: ctx, started: make(chan string, 1)}
	if err := svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "forged", SpeakerControl: true}, stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forged activation: %v", err)
	}
	d.recordActivationGrant("activation", airPlayReceiverAppID, runID, "speaker-test", true, d.clock.NowNS()+uint64(time.Minute))
	done := make(chan error, 1)
	go func() {
		done <- svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "activation", SpeakerControl: true}, stream)
	}()
	conversation := <-stream.started
	set := func(id string, v float32) (*frameworkv1.AudioState, error) {
		return svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: id, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: v}})
	}
	if _, err := svc.ControlSpeaker(airPlayVolumeContext(runID, run.PID, false), &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing peer credentials: %v", err)
	}
	if _, err := set("wrong", .2); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong conversation: %v", err)
	}
	wrongPeer := airPlayVolumeContext(runID, run.PID+1, true)
	if _, err := svc.ControlSpeaker(wrongPeer, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong peer: %v", err)
	}
	otherID, _, _, err := d.Launch("test.probe", map[string]string{"mode": "serve"})
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, d, "test.probe", 10*time.Second)
	other, ok := d.sup.Get(otherID)
	if !ok {
		t.Fatal("missing other run")
	}
	if _, err := svc.ControlSpeaker(airPlayVolumeContext(otherID, other.PID, true), &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong run: %v", err)
	}
	if state, err := svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_AdjustVolume{AdjustVolume: 1}}); err != nil || state.GetMasterVolume() != 1 {
		t.Fatalf("clamped adjustment: %v %v", state, err)
	}
	if _, err := set(conversation, .4); err != nil {
		t.Fatal(err)
	}
	if err := svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "activation", SpeakerControl: true}, stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reused activation: %v", err)
	}
	if _, err := set(conversation, .4); err != nil {
		t.Fatalf("set: %v", err)
	}
	mute := func(value bool) (*frameworkv1.AudioState, error) {
		return svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_Muted{Muted: value}})
	}
	if state, err := mute(true); err != nil || state.GetMasterVolume() != 0 {
		t.Fatalf("mute: %v %v", state, err)
	}
	if _, err := d.user.Update(0, settings.UserSettings{StartupSoundEnabled: true}, []string{"startup_sound_enabled"}); err != nil {
		t.Fatal(err)
	}
	if state, err := mute(false); err != nil || state.GetMasterVolume() != .4 {
		t.Fatalf("unmute: %v %v", state, err)
	}
	if _, err := mute(true); err != nil {
		t.Fatal(err)
	}
	if err := d.applyMasterVolume(.7); err != nil {
		t.Fatal(err)
	}
	if state, err := mute(false); err != nil || state.GetMasterVolume() != .7 {
		t.Fatalf("override: %v %v", state, err)
	}
	if _, err := d.user.Update(0, settings.UserSettings{Wakewords: []settings.WakewordBinding{}}, []string{"wakewords"}); err != nil {
		t.Fatal(err)
	}
	if _, err := set(conversation, .3); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("changed binding: %v", err)
	}
	cancel()
	<-done
	if _, err := set(conversation, .3); status.Code(err) != codes.Canceled {
		t.Fatalf("canceled: %v", err)
	}
}
