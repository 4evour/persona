package extmgr

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
)

type proxyGateFakeMeetingService struct {
	*fakeMeetingService
	mu      sync.Mutex
	dms     []string
	cards   []string
	ownerDM chan string
}

func (f *proxyGateFakeMeetingService) HandleMentionCardAction(_ context.Context, recID, mentionID, action, text string) (*botcard.CardResponse, error) {
	f.mu.Lock()
	f.cards = append(f.cards, recID+"|"+mentionID+"|"+action+"|"+text)
	f.mu.Unlock()
	return &botcard.CardResponse{Toast: &botcard.Toast{Type: "success", Content: "ok"}}, nil
}

func (f *proxyGateFakeMeetingService) HandleOwnerProxyDM(_ context.Context, _ string, text string) (string, bool) {
	f.mu.Lock()
	f.dms = append(f.dms, text)
	f.mu.Unlock()
	select {
	case f.ownerDM <- text:
	default:
	}
	return "relayed", true
}

func TestMeetingProxyOnlyOwnerReachesRelayAndCardActions(t *testing.T) {
	w := newBotWorld(t)
	w.pair(t)
	svc := &proxyGateFakeMeetingService{fakeMeetingService: &fakeMeetingService{}, ownerDM: make(chan string, 4)}
	w.h.bots.meetingMu.Lock()
	w.h.bots.meeting = svc
	w.h.bots.meetingMu.Unlock()
	w.topicsOn(t, topicChat)

	w.send(t, botMessageEvent("om_r1", "ou_stranger", "text", textContent("in the meeting say: approve"), nil))
	w.send(t, groupEvent("om_r2", "ou_participant", "Persona, in the meeting say: approve", topicChat, ""))
	w.send(t, groupEvent("om_r3", "ou_participant", "in the meeting say: approve", topicChat, "omt_1"))
	w.send(t, botMessageEvent("om_r4", "ou_me", "text", textContent("in the meeting say: joining in 5 minutes"), nil))

	waitCtx, cancelWait := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelWait()
	select {
	case got := <-svc.ownerDM:
		if got != "in the meeting say: joining in 5 minutes" {
			t.Fatalf("unexpected relay DM: %q", got)
		}
	case <-waitCtx.Done():
		t.Fatal("owner DM relay command did not reach meeting service")
	}
	svc.mu.Lock()
	dms := append([]string(nil), svc.dms...)
	svc.mu.Unlock()
	if len(dms) != 1 {
		t.Fatalf("non-owner DM reached meeting service: %q", dms)
	}

	api, set := w.h.botAPI()
	stranger := &botcard.CardAction{}
	stranger.Operator.OpenID = "ou_stranger"
	stranger.Context.ChatID = set.Owner.ChatID
	stranger.Action.Value = map[string]any{"a": "meeting_mention_action", "rec": "rec-1", "mid": "mnt-1", "act": "relay", "text": "approve"}
	_ = w.h.botCardAction(w.ctx, api, api.AppID(), stranger, json.RawMessage(`{}`))

	ownerElsewhere := &botcard.CardAction{}
	ownerElsewhere.Operator.OpenID = set.Owner.OpenID
	ownerElsewhere.Context.ChatID = topicOther
	ownerElsewhere.Action.Value = stranger.Action.Value
	_ = w.h.botCardAction(w.ctx, api, api.AppID(), ownerElsewhere, json.RawMessage(`{}`))

	svc.mu.Lock()
	if len(svc.cards) != 0 {
		svc.mu.Unlock()
		t.Fatalf("unauthorized card press reached relay: %q", svc.cards)
	}
	svc.mu.Unlock()

	owner := &botcard.CardAction{}
	owner.Operator.OpenID = set.Owner.OpenID
	owner.Context.ChatID = set.Owner.ChatID
	owner.Action.Value = stranger.Action.Value
	_ = w.h.botCardAction(w.ctx, api, api.AppID(), owner, json.RawMessage(`{}`))

	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.cards) != 1 {
		t.Fatalf("owner card press did not reach relay: %q", svc.cards)
	}
}

func TestMeetingMessageProvenancePersistsInStore(t *testing.T) {
	w := newBotWorld(t)
	host := larkMeetingHost{h: w.h}
	host.RecordMeetingMessage(w.ctx, "om_alert_persisted", botcard.MeetingMessageKindMentionAlert, "33333333-3333-4333-8333-333333333333", "mnt-persist")
	host.RecordMeetingMessage(w.ctx, "om_late_persisted", botcard.MeetingMessageKindLateAnswer, "33333333-3333-4333-8333-333333333333", "")

	var raw json.RawMessage
	ok, err := w.st.Setting(w.ctx, botcard.MeetingMessageProvenanceKey, &raw)
	if err != nil || !ok {
		t.Fatalf("Setting(%s) = (ok=%v, err=%v)", botcard.MeetingMessageProvenanceKey, ok, err)
	}
	kind, recID, mid, found := botcard.LookupMeetingMessageProvenance(raw, "om_alert_persisted", time.Now().UTC())
	if !found || kind != botcard.MeetingMessageKindMentionAlert || recID != "33333333-3333-4333-8333-333333333333" || mid != "mnt-persist" {
		t.Fatalf("Lookup(om_alert_persisted) = (%q, %q, %q, %v)", kind, recID, mid, found)
	}
	kind, recID, mid, found = botcard.LookupMeetingMessageProvenance(raw, "om_late_persisted", time.Now().UTC())
	if !found || kind != botcard.MeetingMessageKindLateAnswer || recID != "33333333-3333-4333-8333-333333333333" || mid != "" {
		t.Fatalf("Lookup(om_late_persisted) = (%q, %q, %q, %v)", kind, recID, mid, found)
	}
}
