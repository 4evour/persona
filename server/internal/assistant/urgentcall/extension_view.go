package urgentcall

import (
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
)

// extensionCallVisibility holds the root Service's space and conversation visibility predicates,
// wired by urgentcall_wire.go without widening urgentcall.Host.
type extensionCallVisibility struct {
	spaceHidden       func(ctx context.Context, space string) bool
	notedSpaces       func(ctx context.Context, ids []string) map[string]string
	conversationSpace func(ctx context.Context, id string) (string, bool)
	hideConversation  func(ctx context.Context, sess proto.Session) bool
}

// extensionCallPacket holds only the outbound context packet fields that outbound_call.go uses for spoken call
// opening and prompt framing (never rule_id, rule_text, source_ref, or internal routing metadata).
type extensionCallPacket struct {
	CallID      assistantwire.UrgentCallID        `json:"call_id,omitempty"`
	Purpose     assistantwire.OutboundCallPurpose `json:"purpose,omitempty"`
	Title       string                            `json:"title,omitempty"`
	OpeningLine string                            `json:"opening_line,omitempty"`
	Reason      string                            `json:"reason,omitempty"`
	Body        string                            `json:"body,omitempty"`
	Severity    connectorwire.OncallSeverity      `json:"severity,omitempty"`
}

// extensionCallView is the narrow read-only view returned by GET /api/v1/assistant/calls/{id} to extension tokens:
// only the fields modules/voice/outbound_call.go reads to verify an answered outbound call and build its opener
// (never transcript, owner_quote, rule/rule_text, outcome, feedback, or phone timing metadata).
type extensionCallView struct {
	Title         string               `json:"title,omitempty"`
	Happening     string               `json:"happening,omitempty"`
	Body          string               `json:"body,omitempty"`
	State         string               `json:"state"`
	Conversation  string               `json:"conversation_id,omitempty"`
	AnsweredAt    *time.Time           `json:"answered_at,omitempty"`
	ContextPacket *extensionCallPacket `json:"context_packet,omitempty"`
}

func (s *Component) extensionSpaceHidden(ctx context.Context, space string) bool {
	space = strings.TrimSpace(space)
	if space == "" {
		return false
	}
	if space == identity.SpaceHealth {
		return true
	}
	if s.extVis.spaceHidden == nil {
		return true
	}
	return s.extVis.spaceHidden(ctx, space)
}

func (s *Component) extensionHidesCall(ctx context.Context, c db.UrgentCall) bool {
	conv := strings.TrimSpace(c.Conversation)
	if conv == "" {
		return false
	}
	if s.extVis.notedSpaces != nil {
		if sp, ok := s.extVis.notedSpaces(ctx, []string{conv})[conv]; ok && s.extensionSpaceHidden(ctx, sp) {
			return true
		}
	}
	if c.MachineID != "" {
		if sess, ok := s.host.Session(ctx, c.MachineID, conv); ok {
			if s.extensionSpaceHidden(ctx, sess.Space) || s.extensionSpaceHidden(ctx, identity.SpaceAt(sess.Cwd)) {
				return true
			}
			if s.extVis.hideConversation != nil && s.extVis.hideConversation(ctx, sess) {
				return true
			}
			return false
		}
	}
	if _, mainConv := s.host.MainConversation(ctx); mainConv != "" && conv == mainConv {
		return false
	}
	if s.extVis.conversationSpace == nil {
		return true
	}
	sp, known := s.extVis.conversationSpace(ctx, conv)
	return !known || s.extensionSpaceHidden(ctx, sp)
}

func (s *Component) buildExtensionCallView(ctx context.Context, c db.UrgentCall, rt urgentRuntime) extensionCallView {
	v := extensionCallView{
		Title:        c.Title,
		Happening:    c.Happening,
		Body:         c.Body,
		State:        c.State,
		Conversation: c.Conversation,
		AnsweredAt:   c.AnsweredAt,
	}
	var src *assistantwire.OutboundCallContextPacket
	if p, ok := rt.Packets[c.ID]; ok {
		src = &p
	} else if c.Why != WhyReview && c.Why != WhyAppointment {
		p := s.buildPacketForCall(ctx, c, assistantwire.OutboundPurposeUrgent, "", "")
		src = &p
	}
	if src != nil {
		v.ContextPacket = &extensionCallPacket{
			CallID:      src.CallID,
			Purpose:     src.Purpose,
			Title:       src.Title,
			OpeningLine: src.OpeningLine,
			Reason:      src.Reason,
			Body:        src.Body,
			Severity:    src.Severity,
		}
	}
	return v
}
