package assistant

import (
	"context"
	"log"
	"testing"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
)

func TestAnnouncementConsentRequiresCurrentOptInAndLink(t *testing.T) {
	connected := config.Default()
	if announcementEnabled(connected, connected) {
		t.Fatal("default settings authorized remote microphone")
	}
	current := connected
	current.FollowUp = false
	current.AnnouncementReplies = true
	if !announcementEnabled(current, connected) {
		t.Fatal("explicit opt-in depends on local follow-up")
	}
	current.Token = "replacement"
	if announcementEnabled(current, connected) {
		t.Fatal("new server credential authorized the old link")
	}
}

func TestAnnouncementRoleRequiresConfiguredAndSelectedApp(t *testing.T) {
	const app = "dev.opencapsula"
	for _, tt := range []struct {
		name, configured, selected string
		captures                   []struct{}
		want                       bool
	}{
		{name: "selected baseline", configured: app, selected: app, want: true},
		{name: "configured role without presentation", configured: app, want: true},
		{name: "overridden", configured: app, selected: "other"},
		{name: "self selected", configured: "other", selected: app},
		{name: "captured", configured: app, selected: app, captures: []struct{}{{}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := announcementRoutingState{ResourceID: announceRole, ConfiguredDefaultID: tt.configured,
				SelectedAppID: tt.selected, Captures: tt.captures, Revision: 42}
			if got := selectedForAnnouncement(state, app); got != tt.want {
				t.Fatalf("eligible = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestAnnouncementOptOutCancelsActiveAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := Assistant{cfg: config.Default(), log: log.Default(), settingsReady: make(chan struct{}), cancelAnnouncement: cancel}
	a.cfg.AnnouncementReplies = true
	a.onSettings(&capsulad.SettingsChanged{Values: []capsulad.SettingValue{{Key: config.KeyFollowUp, ValueJSON: `false`}}})
	if ctx.Err() != nil {
		t.Fatal("local follow-up change canceled announcement answer")
	}
	a.onSettings(&capsulad.SettingsChanged{Values: []capsulad.SettingValue{{Key: config.KeyAnnouncementReplies, ValueJSON: `false`}}})
	if ctx.Err() == nil {
		t.Fatal("opt-out left announcement microphone live")
	}
}

func TestAnnouncementAnswerRequiresFinishedIntactPlayback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &turn{ctx: ctx, completed: true}
	if tr.announcementPlayed() {
		t.Fatal("empty announcement could prompt a reply")
	}
	tr.replied = true
	if !tr.announcementPlayed() {
		t.Fatal("finished playback did not qualify")
	}
	tr.playbackDropped = true
	if tr.announcementPlayed() {
		t.Fatal("truncated playback could prompt a reply")
	}
	tr.playbackDropped = false
	cancel()
	if tr.announcementPlayed() {
		t.Fatal("dismissed announcement could prompt a reply")
	}
}

func TestAnnouncementInterruptionInvalidatesCompletedQuestion(t *testing.T) {
	for _, id := range []string{"question", "answer"} {
		ctx, cancel := context.WithCancel(context.Background())
		tr := &turn{ctx: ctx, cancel: cancel, id: id, replyTo: "question", remote: true,
			askListen: true, completed: true, replied: true, controls: make(chan control, 1)}
		tr.PushControl(control{kind: controlInterrupted, turnID: "unrelated"})
		if ctx.Err() != nil || len(tr.controls) != 0 {
			t.Fatal("unrelated interruption canceled the question")
		}
		tr.PushControl(control{kind: controlInterrupted, turnID: "question"})
		if ctx.Err() == nil || tr.announcementPlayed() {
			t.Fatalf("completed question remained eligible with current turn %q", id)
		}
		cancel()
	}
}

func TestAnnouncementQueuedControlsStayWithQuestion(t *testing.T) {
	for _, kind := range []controlKind{controlListenEnd, controlComplete, controlError} {
		tr := &turn{id: "question", controls: make(chan control, 2)}
		tr.PushControl(control{kind: kind, turnID: "question"})
		tr.id = "answer"
		tr.PushControl(control{kind: kind, turnID: "answer"})
		if stale := <-tr.controls; stale.belongsTo(tr.ID()) {
			t.Fatalf("question control %d applied to answer", kind)
		}
		if current := <-tr.controls; !current.belongsTo(tr.ID()) {
			t.Fatalf("answer control %d rejected", kind)
		}
	}
}

func TestAnnouncementCaptureDropsQueuedPCMOnRevocationOrCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	revoked := make(chan struct{})
	if !captureStillActive(ctx, revoked) {
		t.Fatal("live stream rejected")
	}
	close(revoked)
	if captureStillActive(ctx, revoked) {
		t.Fatal("revoked stream could forward queued PCM")
	}
	cancel()
	if captureStillActive(ctx, nil) {
		t.Fatal("canceled turn could forward queued PCM")
	}
}

func TestAnnouncementAnswerDoesNotGrantDeviceCommands(t *testing.T) {
	tr := &turn{remote: true, id: "question"}
	if err := tr.admitCommand("question", commands.ActionVolumeGet); err != nil {
		t.Fatalf("existing plain remote playback command behavior changed: %v", err)
	}
	tr.askListen = true
	if tr.admitCommand("question", commands.ActionVolumeGet) == nil {
		t.Fatal("announcement requesting an answer authorized device commands before consent")
	}
	tr.id = "answer"
	if tr.admitCommand("", commands.ActionVolumeGet) == nil {
		t.Fatal("untagged device control authorized by answer")
	}
	if err := tr.admitCommand("answer", commands.ActionConversationEnd); err != nil {
		t.Fatalf("answer cannot end the conversation: %v", err)
	}
}

func TestAnnouncementReplyAndDeclineCorrelation(t *testing.T) {
	for _, completed := range []bool{false, true} {
		declined := &turn{remote: true, id: "announcement", replyTo: "announcement", started: true, completed: completed}
		if got := declined.takeCancel(); got == nil || got.TurnID != "" || got.ReplyTo != "announcement" {
			t.Fatalf("decline (playback completed = %t) = %+v", completed, got)
		}
		if declined.takeCancel() != nil {
			t.Fatal("duplicate decline")
		}
	}
	answer := &turn{remote: true, id: "answer", replyTo: "announcement", started: true}
	if start := answer.turnMessage(protocol.TypeTurnStart); start.TurnID != "answer" || start.ReplyTo != "announcement" {
		t.Fatalf("answer start = %+v", start)
	}
	if end := answer.turnMessage(protocol.TypeTurnEnd); end.TurnID != "answer" || end.ReplyTo != "" {
		t.Fatalf("answer end = %+v", end)
	}
	answer.completed = true
	if answer.takeCancel() != nil {
		t.Fatal("completed answer sent a decline")
	}
}
