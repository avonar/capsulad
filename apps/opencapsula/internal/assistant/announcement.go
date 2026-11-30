package assistant

import (
	"context"
	"fmt"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/ring"
)

const announceRole = "role.voice_assistant"
const announceRoutingService = "capsulad.framework.v1.RoutingService"

type announcementRoutingState struct {
	ResourceID          string     `json:"resourceId"`
	ConfiguredDefaultID string     `json:"configuredDefaultAppId"`
	SelectedAppID       string     `json:"selectedAppId"`
	Captures            []struct{} `json:"captures"`
	Revision            uint64     `json:"revision"`
}

func announcementEnabled(current, connected config.Config) bool {
	return current.AnnouncementReplies && current.ServerURL == connected.ServerURL &&
		current.Token == connected.Token && current.DeviceID == connected.DeviceID
}

func selectedForAnnouncement(state announcementRoutingState, appID string) bool {
	return appID != "" && state.ResourceID == announceRole && state.Revision > 0 &&
		state.ConfiguredDefaultID == appID && (state.SelectedAppID == "" || state.SelectedAppID == appID) &&
		len(state.Captures) == 0
}

func captureStillActive(ctx context.Context, revoked <-chan struct{}) bool {
	select {
	case <-revoked:
		return false
	default:
		return ctx.Err() == nil
	}
}

func (t *turn) prepareAnnouncementReply() bool {
	a := t.session.a
	a.mu.Lock()
	if !announcementEnabled(a.cfg, t.session.dialConfig) || t.ctx.Err() != nil {
		a.mu.Unlock()
		return false
	}
	a.cancelAnnouncement = t.cancel
	a.mu.Unlock()
	prepared := false
	defer func() {
		if !prepared {
			t.clearAnnouncementConsent()
		}
	}()

	// A playback presentation can still show a speaking frame. The public
	// microphone service must qualify a fresh listening indication instead.
	a.ring.Release()
	if err := a.ring.Show(t.ctx, ring.StateListening); err != nil {
		return false
	}
	if !t.waitForAnnouncementIndication() || !t.watchAnnouncementRole() {
		return false
	}
	prepared = t.ctx.Err() == nil
	return prepared
}

func (t *turn) clearAnnouncementConsent() {
	a := t.session.a
	a.mu.Lock()
	a.cancelAnnouncement = nil
	a.mu.Unlock()
}

func (t *turn) waitForAnnouncementIndication() bool {
	ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !t.session.a.ring.Visible() {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
	return ctx.Err() == nil
}

func (t *turn) admitCommand(turnID, action string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if turnID != "" && turnID != t.id {
		return fmt.Errorf("command does not belong to an active turn")
	}
	if t.remote && t.askListen && action != commands.ActionConversationEnd {
		return fmt.Errorf("announcement answers do not authorize device commands")
	}
	return nil
}

// pluginContext binds a plugin command to its started local wire turn.
func (t *turn) pluginContext(turnID string) (context.Context, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.remote || t.wireStopped || turnID == "" || turnID != t.id || !t.started || t.completed || t.cancelSent || t.interrupted || t.ctx.Err() != nil {
		return nil, fmt.Errorf("plugin command requires an active local turn")
	}
	if t.wireCtx == nil {
		t.wireCtx, t.wireCancel = context.WithCancel(t.ctx)
	}
	if err := t.wireCtx.Err(); err != nil {
		return nil, fmt.Errorf("plugin turn is no longer active: %w", err)
	}
	return t.wireCtx, nil
}

// fencePluginCommands atomically matches and fences one wire turn.
func (t *turn) fencePluginCommands(turnID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if turnID != "" && turnID != t.id {
		return false
	}
	t.wireStopped = true
	if t.wireCancel != nil {
		t.wireCancel()
	}
	return true
}

func (t *turn) watchAnnouncementRole() bool {
	a := t.session.a
	appID := a.env.AppID
	if appID == "" {
		return false
	}
	setup := time.AfterFunc(2*time.Second, t.cancel)
	defer setup.Stop()
	request := map[string]string{"resourceId": announceRole}
	watch, err := a.client.OpenStream(t.ctx, announceRoutingService, "WatchRouting", request)
	if err != nil {
		return false
	}
	ready := false
	defer func() {
		if !ready {
			_ = watch.Close()
		}
	}()
	var first, current announcementRoutingState
	if err := watch.RecvJSON(&first); err != nil || !selectedForAnnouncement(first, appID) {
		return false
	}
	err = a.client.CallJSON(t.ctx, "", announceRoutingService, "GetRouting", request, &current, 0)
	if err != nil || !selectedForAnnouncement(current, appID) || first.Revision != current.Revision || !setup.Stop() {
		return false
	}
	ready = true
	go func() {
		defer watch.Close()
		for {
			var state announcementRoutingState
			if err := watch.RecvJSON(&state); err != nil || !selectedForAnnouncement(state, appID) || state.Revision != current.Revision {
				t.cancel()
				return
			}
		}
	}()
	return true
}
