package recording

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

const (
	toolMeetingLiveState = "meeting_live_state"
	toolMeetingRelay     = "meeting_relay"
)

var (
	meetingLiveStateSchema = json.RawMessage(`{"type":"object","properties":{"recording_id":{"type":"string"}}}`)
	meetingRelaySchema     = json.RawMessage(`{"type":"object","properties":{"recording_id":{"type":"string"},"text":{"type":"string"}},"required":["text"]}`)
)

// AssistantTools returns the owner-facing meeting MCP tools exposed to the assistant's main conversation.
// Never exposed inside a public meeting room.
func (s *Recordings) AssistantTools() []proto.Tool {
	return []proto.Tool{
		{
			Name:        toolMeetingLiveState,
			Description: "Read active meetings' topic, highlights, and recent owner mentions. Answer in 2-3 short sentences.",
			InputSchema: meetingLiveStateSchema,
		},
		{
			Name:        toolMeetingRelay,
			Description: "Relay one short owner message in an active meeting (<=10s in a silence gap, else meeting chat).",
			InputSchema: meetingRelaySchema,
		},
	}
}

// AssistantToolCall runs an owner-facing meeting MCP tool; ok is false when name is not owned by recording.
func (s *Recordings) AssistantToolCall(ctx context.Context, name string, args json.RawMessage) (proto.ToolResult, bool) {
	switch name {
	case toolMeetingLiveState:
		return s.runMeetingLiveStateTool(ctx, args), true
	case toolMeetingRelay:
		return s.runMeetingRelayTool(ctx, args), true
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

func (s *Recordings) runMeetingLiveStateTool(ctx context.Context, raw json.RawMessage) proto.ToolResult {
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
	w := writersOf(e)
	for _, id := range ids {
		l, rec, err := w.LiveRead(id)
		if err != nil {
			continue
		}
		sum := liveMeetingSummary{
			ID:             string(rec.ID),
			Title:          liveMeetingTitle(rec),
			StartedAt:      rec.StartedAt,
			ElapsedMinutes: int(math.Max(0, math.Round(now.Sub(rec.StartedAt).Minutes()))),
			Attendance:     rec.AttendanceRole(),
			Topics:         l.Topics,
		}
		if run := s.hubRunOf(string(rec.ID)); run != nil {
			sum.CanSpeak, _ = run.speakState()
		}
		for _, t := range l.Topics {
			if t.State == recordingwire.TopicCurrent {
				sum.CurrentTopic = t.Title
				break
			}
		}
		for _, h := range l.Highlights {
			if txt := strings.TrimSpace(h.Text); txt != "" {
				sum.Highlights = append(sum.Highlights, txt)
			}
		}
		mentions, _ := s.MentionsSnapshot(string(rec.ID))
		if len(mentions) > 5 {
			mentions = mentions[len(mentions)-5:]
		}
		sum.Mentions = mentions
		if n := len(l.Segments); n > 0 {
			start := max(0, n-6)
			for _, seg := range l.Segments[start:] {
				if txt := strings.TrimSpace(seg.Text); txt != "" {
					sum.RecentLines = append(sum.RecentLines, txt)
				}
			}
		}
		summaries = append(summaries, sum)
	}
	b, _ := json.Marshal(map[string]any{"meetings": summaries})
	return proto.TextResult(string(b), false)
}

func (s *Recordings) runMeetingRelayTool(ctx context.Context, raw json.RawMessage) proto.ToolResult {
	var in struct {
		RecordingID string `json:"recording_id"`
		Text        string `json:"text"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return proto.TextResult("invalid arguments: "+err.Error(), true)
	}
	recID := strings.TrimSpace(in.RecordingID)
	if recID == "" {
		e, err := s.kbGet(ctx)
		if err != nil {
			return proto.TextResult("recordings unavailable", true)
		}
		live := s.recordingsNow(writersOf(e), s.hostNow())
		if len(live) == 0 {
			return proto.TextResult("no active meeting found", true)
		}
		recID = live[0].ID
	}
	res, err := s.RelayToMeeting(ctx, recID, "", in.Text)
	if err != nil {
		return proto.TextResult(err.Error(), true)
	}
	b, _ := json.Marshal(res)
	return proto.TextResult(string(b), res.Delivery == recordingwire.RelayDeliveryFailed)
}
