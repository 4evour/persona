package recordingwire

import (
	"context"
	"strings"
	"time"
)

// EventMeetingLive is the extension events topic carrying provider-neutral live meeting
// transcript lines, interim captions, and session state updates.
const EventMeetingLive = "meeting.live"

// MeetingLiveKind classifies a meeting.live event payload.
type MeetingLiveKind string

const (
	MeetingLiveLine    MeetingLiveKind = "line"
	MeetingLiveInterim MeetingLiveKind = "interim"
	MeetingLiveState   MeetingLiveKind = "state"
)

// Valid reports whether k is one of the known meeting.live event kinds.
func (k MeetingLiveKind) Valid() bool {
	return k == MeetingLiveLine || k == MeetingLiveInterim || k == MeetingLiveState
}

// MeetingLivePhase classifies a live meeting's lifecycle phase in state events.
type MeetingLivePhase string

const (
	MeetingLivePhaseStarted MeetingLivePhase = "started"
	MeetingLivePhaseEnded   MeetingLivePhase = "ended"
)

// Valid reports whether p is one of the known meeting.live lifecycle phases.
func (p MeetingLivePhase) Valid() bool {
	return p == MeetingLivePhaseStarted || p == MeetingLivePhaseEnded
}

// Speaker identifies who spoke a live meeting utterance.
// Owner is true only when the capture provider verified the speaker's account identity as the owner;
// Core never infers Owner from display names or aliases.
type Speaker struct {
	Label string `json:"label,omitempty"`
	Owner bool   `json:"owner"`
}

// Clone returns a defensive copy of s, or nil when s is nil.
func (s *Speaker) Clone() *Speaker {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

// MeetingLiveStatePayload describes the live session state in a meeting.live "state" event.
type MeetingLiveStatePayload struct {
	Phase      MeetingLivePhase `json:"phase,omitempty"`
	Attendance string           `json:"attendance,omitempty"`
	CanSpeak   bool             `json:"can_speak"`
}

// MeetingLiveEvent is the provider-neutral payload emitted on event.meeting.live and returned
// as transcript lines by GET /api/v1/meetings/live/{id}/context.
// For kind "line", Seq is the 1-based live-log position (stable across restarts) and SubSeq is 0.
// For kind "interim" and "state", Seq is the latest line Seq and SubSeq orders transient events
// without consuming line sequence numbers.
type MeetingLiveEvent struct {
	RecordingID ID                       `json:"recording_id"`
	Provider    string                   `json:"provider"`
	Kind        MeetingLiveKind          `json:"kind"`
	Seq         int64                    `json:"seq"`
	SubSeq      int64                    `json:"sub_seq,omitempty"`
	Start       *float64                 `json:"start,omitempty"`
	End         *float64                 `json:"end,omitempty"`
	Text        string                   `json:"text,omitempty"`
	Speaker     *Speaker                 `json:"speaker,omitempty"`
	State       *MeetingLiveStatePayload `json:"state,omitempty"`
}

// LiveMeetingSummary describes one in-progress meeting returned by GET /api/v1/meetings/live.
type LiveMeetingSummary struct {
	ID         ID        `json:"id"`
	Provider   string    `json:"provider"`
	Title      string    `json:"title,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Attendance string    `json:"attendance,omitempty"`
	CanSpeak   bool      `json:"can_speak"`
	BotNames   []string  `json:"bot_names,omitempty"`
}

// LiveMeetingsResponse is the JSON payload returned by GET /api/v1/meetings/live.
type LiveMeetingsResponse struct {
	Meetings []LiveMeetingSummary `json:"meetings"`
}

// LiveMeetingContext is the JSON payload returned by GET /api/v1/meetings/live/{id}/context.
type LiveMeetingContext struct {
	ID         ID                 `json:"id"`
	Provider   string             `json:"provider"`
	Title      string             `json:"title,omitempty"`
	StartedAt  time.Time          `json:"started_at"`
	Attendance string             `json:"attendance,omitempty"`
	CanSpeak   bool               `json:"can_speak"`
	BotNames   []string           `json:"bot_names,omitempty"`
	LatestSeq  int64              `json:"latest_seq"`
	Lines      []MeetingLiveEvent `json:"lines"`
}

// RelayMode selects how an approved relay message should be delivered into a live meeting.
type RelayMode string

const (
	RelayModeSpeak RelayMode = "speak"
	RelayModePost  RelayMode = "post"
)

// Valid reports whether m is one of the known relay delivery modes.
func (m RelayMode) Valid() bool {
	return m == RelayModeSpeak || m == RelayModePost
}

// RelayDelivery reports how an owner-approved relay message was delivered to the meeting.
type RelayDelivery string

const (
	RelayDeliverySpoken RelayDelivery = "spoken"
	RelayDeliveryChat   RelayDelivery = "chat"
	RelayDeliveryFailed RelayDelivery = "failed"
)

// Valid reports whether d is one of the known relay delivery outcomes.
func (d RelayDelivery) Valid() bool {
	return d == RelayDeliverySpoken || d == RelayDeliveryChat || d == RelayDeliveryFailed
}

// RelayReason explains why a relay fell back to chat or failed.
type RelayReason string

const (
	RelayReasonNone              RelayReason = ""
	RelayReasonNoAudioPermission RelayReason = "no_audio_permission"
	RelayReasonNoSilenceGap      RelayReason = "no_silence_gap"
	RelayReasonTTSUnavailable    RelayReason = "tts_unavailable"
	RelayReasonTooLongForVoice   RelayReason = "too_long_for_voice"
	RelayReasonPartialSpeech     RelayReason = "partial_speech"
	RelayReasonChatUnavailable   RelayReason = "chat_unavailable"
	RelayReasonSessionNotFound   RelayReason = "session_not_found"
)

// Valid reports whether r is one of the known relay reasons.
func (r RelayReason) Valid() bool {
	switch r {
	case RelayReasonNone, RelayReasonNoAudioPermission, RelayReasonNoSilenceGap,
		RelayReasonTTSUnavailable, RelayReasonTooLongForVoice, RelayReasonPartialSpeech,
		RelayReasonChatUnavailable, RelayReasonSessionNotFound:
		return true
	}
	return false
}

// RelayID identifies one owner relay request execution.
type RelayID string

// String returns the ID as sent on the wire.
func (v RelayID) String() string { return string(v) }

// RelayRequestID identifies the approved mcp_tools.do execution that authorized a relay request.
type RelayRequestID string

// String returns the request ID as sent on the wire.
func (v RelayRequestID) String() string { return string(v) }

// CaptureRelayRequest is a provider-neutral request to speak or post an approved message into a live meeting.
type CaptureRelayRequest struct {
	RecordingID ID             `json:"recording_id"`
	RelayID     RelayID        `json:"relay_id"`
	RequestID   RelayRequestID `json:"request_id,omitempty"`
	Delivery    RelayMode      `json:"delivery"`
	Text        string         `json:"text"`
}

// CaptureRelayResult is the authoritative outcome of delivering a relay request in a live meeting.
type CaptureRelayResult struct {
	RelayID    RelayID       `json:"relay_id"`
	Delivery   RelayDelivery `json:"delivery"`
	Reason     RelayReason   `json:"reason,omitempty"`
	FramedText string        `json:"framed_text,omitempty"`
	WaitedMS   int64         `json:"waited_ms,omitempty"`
}

// CaptureRelayHandler executes an approved relay in an active server-captured meeting.
// ok is false when recording id is not held by this capture provider.
type CaptureRelayHandler func(ctx context.Context, req CaptureRelayRequest) (res CaptureRelayResult, ok bool, err error)

// CaptureRelayRegistrar is an optional extension of Capture implemented by recordinghost's Capture wrapper
// so capture providers can register provider-neutral relay handlers and bot display names without modifying
// modules/recording.
type CaptureRelayRegistrar interface {
	RegisterRelayHandler(kind CaptureKind, fn CaptureRelayHandler)
	SetBotDisplayNames(recID string, names []string)
}

// NormalizeBotNames trims, strips control characters, bounds length, and deduplicates bot display names
// case-insensitively (at most 16 names, each at most 64 runes).
func NormalizeBotNames(raw []string) []string {
	const (
		maxNames = 16
		maxRunes = 64
	)
	out := make([]string, 0, min(len(raw), maxNames))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		var b strings.Builder
		for _, r := range item {
			if r == '\n' || r == '\r' || r == '\t' {
				b.WriteByte(' ')
				continue
			}
			if r < 0x20 || r == 0x7f {
				continue
			}
			b.WriteRune(r)
		}
		clean := strings.Join(strings.Fields(b.String()), " ")
		if clean == "" {
			continue
		}
		if runes := []rune(clean); len(runes) > maxRunes {
			clean = string(runes[:maxRunes])
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
		if len(out) >= maxNames {
			break
		}
	}
	return out
}
