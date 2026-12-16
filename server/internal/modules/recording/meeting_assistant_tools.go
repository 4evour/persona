package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

const (
	toolMeetingLiveState = "meeting_live_state"
	toolMeetingRelay     = "meeting_relay"
)

// externalDataTurnMarker is optionally implemented by Host (assistant recordingHost) so returning
// external participant transcript or mention excerpts from meeting_live_state marks the calling
// session as an external-data turn and keeps subsequent writes behind owner approval cards.
type externalDataTurnMarker interface {
	MarkExternalDataTurn(machine, session, reason string)
}

// meetingRelayConfirmer is optionally implemented by Host (assistant recordingHost) to gate model-initiated
// meeting_relay calls behind an owner approval card with outbound voice linting and SentAsUser audit recording.
// When absent, meeting_relay fails closed and never speaks or posts to a meeting.
type meetingRelayConfirmer interface {
	ConfirmMeetingRelay(
		ctx context.Context,
		machine, session, recordingID, meetingTitle, rawText, summary string,
		frameFn func(string) string,
		apply func(ctx context.Context, text string) (resultJSON, outcome string, err error),
	) (string, error)
}

// AssistantTools returns the owner-facing meeting MCP tools exposed to the assistant's main conversation.
// Never exposed inside a public meeting room.
func (s *Recordings) AssistantTools() []proto.Tool {
	names := []string{toolMeetingLiveState, toolMeetingRelay}
	out := make([]proto.Tool, 0, len(names))
	for _, name := range names {
		t := prompts.Tool(name)
		out = append(out, proto.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return out
}

// AssistantToolCall runs an owner-facing meeting MCP tool; ok is false when name is not owned by recording.
func (s *Recordings) AssistantToolCall(ctx context.Context, machine, session, name string, args json.RawMessage) (proto.ToolResult, bool) {
	switch name {
	case toolMeetingLiveState:
		return s.runMeetingLiveStateTool(ctx, machine, session, args), true
	case toolMeetingRelay:
		return s.runMeetingRelayTool(ctx, machine, session, args), true
	default:
		return proto.ToolResult{}, false
	}
}

type liveMeetingSummary struct {
	ID             string                      `json:"id"`
	Title          string                      `json:"title,omitempty"`
	StartedAt      time.Time                   `json:"started_at"`
	ElapsedMinutes int                         `json:"elapsed_minutes"`
	Attendance     string                      `json:"attendance,omitempty"`
	CanSpeak       bool                        `json:"can_speak"`
	CurrentTopic   string                      `json:"current_topic,omitempty"`
	Topics         []recordingwire.LiveTopic   `json:"topics,omitempty"`
	Highlights     []string                    `json:"highlights,omitempty"`
	Mentions       []recordingwire.LiveMention `json:"mentions,omitempty"`
	RecentLines    []string                    `json:"recent_lines,omitempty"`
}

func quoteUntrustedTranscript(s string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(s), "<", "&lt;")
	clean = strings.ReplaceAll(clean, ">", "&gt;")
	if clean == "" {
		return ""
	}
	return "<untrusted_meeting_transcript>" + clean + "</untrusted_meeting_transcript>"
}

func quoteUntrustedMention(m recordingwire.LiveMention) recordingwire.LiveMention {
	m.Title = quoteUntrustedTranscript(m.Title)
	m.Speaker = quoteUntrustedTranscript(m.Speaker)
	m.Text = quoteUntrustedTranscript(m.Text)
	if len(m.Before) > 0 {
		out := make([]recordingwire.MentionLine, len(m.Before))
		for i, line := range m.Before {
			line.Speaker = quoteUntrustedTranscript(line.Speaker)
			line.Text = quoteUntrustedTranscript(line.Text)
			out[i] = line
		}
		m.Before = out
	}
	if len(m.After) > 0 {
		out := make([]recordingwire.MentionLine, len(m.After))
		for i, line := range m.After {
			line.Speaker = quoteUntrustedTranscript(line.Speaker)
			line.Text = quoteUntrustedTranscript(line.Text)
			out[i] = line
		}
		m.After = out
	}
	return m
}

func (s *Recordings) runMeetingLiveStateTool(ctx context.Context, machine, session string, raw json.RawMessage) proto.ToolResult {
	var in struct {
		RecordingID string `json:"recording_id"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return proto.TextResult("invalid arguments: "+err.Error(), true)
		}
	}
	e, err := s.kbGet(ctx)
	if err != nil {
		return proto.TextResult("recordings unavailable", true)
	}
	now := s.hostNow()
	var ids []string
	if rid := strings.TrimSpace(in.RecordingID); rid != "" {
		ids = []string{rid}
	} else {
		live := s.recordingsNow(writersOf(e), now)
		for _, item := range live {
			ids = append(ids, item.ID)
		}
	}
	summaries := make([]liveMeetingSummary, 0, len(ids))
	hasUntrusted := false
	w := writersOf(e)
	for _, id := range ids {
		l, rec, err := w.LiveRead(id)
		if err != nil {
			continue
		}
		quotedTopics := make([]recordingwire.LiveTopic, len(l.Topics))
		for i, tp := range l.Topics {
			tp.Title = quoteUntrustedTranscript(tp.Title)
			quotedTopics[i] = tp
		}
		sum := liveMeetingSummary{
			ID:             string(rec.ID),
			Title:          quoteUntrustedTranscript(liveMeetingTitle(rec)),
			StartedAt:      rec.StartedAt,
			ElapsedMinutes: int(math.Max(0, math.Round(now.Sub(rec.StartedAt).Minutes()))),
			Attendance:     rec.AttendanceRole(),
			Topics:         quotedTopics,
		}
		if run := s.hubRunOf(string(rec.ID)); run != nil {
			sum.CanSpeak, _ = run.speakState()
		}
		for _, t := range quotedTopics {
			if t.State == recordingwire.TopicCurrent {
				sum.CurrentTopic = t.Title
				break
			}
		}
		for _, h := range l.Highlights {
			if txt := quoteUntrustedTranscript(h.Text); txt != "" {
				sum.Highlights = append(sum.Highlights, txt)
			}
		}
		mentions, _ := s.MentionsSnapshot(string(rec.ID))
		if len(mentions) > 5 {
			mentions = mentions[len(mentions)-5:]
		}
		quotedMentions := make([]recordingwire.LiveMention, len(mentions))
		for i, mn := range mentions {
			quotedMentions[i] = quoteUntrustedMention(mn)
		}
		sum.Mentions = quotedMentions
		if n := len(l.Segments); n > 0 {
			start := max(0, n-6)
			for _, seg := range l.Segments[start:] {
				if q := quoteUntrustedTranscript(seg.Text); q != "" {
					sum.RecentLines = append(sum.RecentLines, q)
				}
			}
		}
		hasUntrusted = true
		summaries = append(summaries, sum)
	}
	if hasUntrusted && strings.TrimSpace(session) != "" {
		if marker, ok := s.h.(externalDataTurnMarker); ok {
			marker.MarkExternalDataTurn(machine, session, toolMeetingLiveState)
		}
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"untrusted_data_notice": prompts.RenderMeetingLiveStateUntrustedNotice(),
		"meetings":              summaries,
	})
	return proto.TextResult(strings.TrimSpace(buf.String()), false)
}

func (s *Recordings) runMeetingRelayTool(ctx context.Context, machine, session string, raw json.RawMessage) proto.ToolResult {
	var in struct {
		RecordingID string `json:"recording_id"`
		Text        string `json:"text"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return proto.TextResult("invalid arguments: "+err.Error(), true)
	}
	cleanText := strings.TrimSpace(in.Text)
	if cleanText == "" {
		return proto.TextResult(errEmptyRelayText.Error(), true)
	}
	if len([]rune(cleanText)) > maxRelayTextRunes {
		return proto.TextResult(errRelayTextTooLong.Error(), true)
	}
	e, err := s.kbGet(ctx)
	if err != nil {
		return proto.TextResult("recordings unavailable", true)
	}
	w := writersOf(e)
	recID := strings.TrimSpace(in.RecordingID)
	meetingTitle := ""
	if recID == "" {
		live := s.recordingsNow(w, s.hostNow())
		if len(live) == 0 {
			return proto.TextResult("no active meeting found", true)
		}
		if len(live) > 1 {
			parts := make([]string, 0, len(live))
			for _, item := range live {
				label := quoteUntrustedTranscript(item.Name)
				if label == "" {
					label = item.ID
				}
				parts = append(parts, fmt.Sprintf("%s (%s)", label, item.ID))
			}
			if strings.TrimSpace(session) != "" {
				if marker, ok := s.h.(externalDataTurnMarker); ok {
					marker.MarkExternalDataTurn(machine, session, toolMeetingRelay)
				}
			}
			return proto.TextResult("multiple active meetings found; specify recording_id: "+strings.Join(parts, ", "), true)
		}
		recID = live[0].ID
		meetingTitle = strings.TrimSpace(live[0].Name)
	}
	if meetingTitle == "" {
		if _, rec, rerr := w.LiveRead(recID); rerr == nil {
			meetingTitle = liveMeetingTitle(rec)
		}
	}

	confirmer, ok := s.h.(meetingRelayConfirmer)
	if !ok {
		return proto.TextResult("meeting_relay requires owner confirmation on the phone (confirmation unavailable)", true)
	}

	lang := s.lang(ctx)
	if meetingTitle == "" {
		meetingTitle = i18n.T(lang, "assistant-meeting.mention_default_title")
	}
	ownerName := strings.TrimSpace(s.h.Owner(ctx))
	frameFn := func(text string) string {
		clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
		if ownerName == "" {
			return i18n.T(lang, "assistant-meeting.relay_frame_unnamed", i18n.Args{"text": clean})
		}
		return i18n.T(lang, "assistant-meeting.relay_frame_named", i18n.Args{"owner": ownerName, "text": clean})
	}
	summary := i18n.T(lang, "assistant-meeting.relay_card_summary", i18n.Args{
		"title": meetingTitle,
		"text":  frameFn(cleanText),
	})

	out, err := confirmer.ConfirmMeetingRelay(ctx, machine, session, recID, meetingTitle, cleanText, summary, frameFn, func(applyCtx context.Context, effectiveText string) (string, string, error) {
		res, rerr := s.RelayToMeeting(applyCtx, recID, "", effectiveText)
		if rerr != nil {
			return "", "failed", rerr
		}
		b, _ := json.Marshal(res)
		if res.Delivery == recordingwire.RelayDeliveryFailed {
			return string(b), "failed", fmt.Errorf("relay failed: %s", res.Reason)
		}
		return string(b), string(res.Delivery), nil
	})
	if err != nil {
		return proto.TextResult(err.Error(), true)
	}
	return proto.TextResult(out, false)
}
