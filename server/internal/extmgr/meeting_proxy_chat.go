package extmgr

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/botport"
	"github.com/nwverse/persona/server/internal/i18n"
)

// meetingProxyService is an optional extension of botport.MeetingService implemented by meetingbot.Service
// for owner mention-card callbacks and Feishu DM relay replies.
type meetingProxyService interface {
	HandleMentionCardAction(ctx context.Context, recID, mentionID, action, text string) (*botcard.CardResponse, error)
	HandleOwnerProxyDM(ctx context.Context, parentMessageID, text string) (reply string, handled bool)
}

func (h *Manager) handleMeetingMentionCardAction(ctx context.Context, set FeishuBotSettings, chat string, a *botcard.CardAction) any {
	proxy, ok := h.larkMeeting().(meetingProxyService)
	if !ok {
		return toast("error", i18n.T(h.userLang(), "botcard-meeting.toast_unavailable"))
	}
	act := strings.TrimSpace(a.Str("act"))
	text := strings.TrimSpace(a.Form("text"))
	if text == "" {
		text = strings.TrimSpace(a.Str("text"))
	}
	resp, err := proxy.HandleMentionCardAction(ctx, a.Str("rec"), a.Str("mid"), act, text)
	if err != nil {
		return toast("error", clip(oneLine(err.Error()), 80))
	}
	if resp == nil {
		return toast("error", i18n.T(h.userLang(), "botcard-meeting.toast_unavailable"))
	}
	rawResp, err := json.Marshal(resp)
	if err != nil {
		return resp
	}
	return h.decorateFeishuDMCardResponse(ctx, set, chat, rawResp)
}

// handleMeetingProxyDM intercepts owner Feishu DMs that reply to a live mention alert card or explicitly
// instruct the bot to relay a message into an active meeting ("in the meeting say: ...", "answer for me: ...").
func (h *Manager) handleMeetingProxyDM(api botport.Client, chatID, messageID, parentID, text string) bool {
	proxy, ok := h.larkMeeting().(meetingProxyService)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	reply, handled := proxy.HandleOwnerProxyDM(ctx, parentID, text)
	if !handled {
		return false
	}
	if strings.TrimSpace(reply) != "" {
		h.botNoteIn(ctx, api, chatID, messageID, reply, false)
	}
	return true
}
