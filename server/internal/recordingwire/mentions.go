package recordingwire

import (
	"context"
	"strings"
	"time"
)

// PartMentions is the GET …/live?parts=mentions part name and revs key for live owner/watch-list mentions.
const PartMentions = "mentions"

// WatchListSettingKey is the settings key storing the owner's meeting watch list terms.
const WatchListSettingKey = "recording.watch_list"

// MentionID identifies one detected mention alert in a live meeting.
type MentionID string

// String returns the ID as stored and sent on the wire.
func (v MentionID) String() string { return string(v) }

// MentionKind classifies why a live meeting utterance matched the owner's watch rules.
type MentionKind string

const (
	// MentionOwnerName matched the owner's configured name or alias in passing.
	MentionOwnerName MentionKind = "owner_name"
	// MentionOwnerQuestion matched a direct question addressed to the owner by name or alias.
	MentionOwnerQuestion MentionKind = "owner_question"
	// MentionWatchTerm matched an owner-configured service or topic on the watch list.
	MentionWatchTerm MentionKind = "watch_term"
)

// Valid reports whether k is one of the known mention kinds.
func (k MentionKind) Valid() bool {
	return k == MentionOwnerName || k == MentionOwnerQuestion || k == MentionWatchTerm
}

// MentionStatus tracks the owner's response state for a live mention alert.
type MentionStatus string

const (
	MentionStatusPending       MentionStatus = "pending"
	MentionStatusKeepListening MentionStatus = "keep_listening"
	MentionStatusRelayed       MentionStatus = "relayed"
	MentionStatusJoining       MentionStatus = "joining"
)

// Valid reports whether s is one of the known mention statuses.
func (s MentionStatus) Valid() bool {
	return s == MentionStatusPending || s == MentionStatusKeepListening || s == MentionStatusRelayed || s == MentionStatusJoining
}

// MentionAction is one owner reply action on a mention alert.
type MentionAction string

const (
	MentionActionKeepListening MentionAction = "keep_listening"
	MentionActionRelay         MentionAction = "relay"
	MentionActionJoining       MentionAction = "joining"
)

// Valid reports whether a is one of the known mention actions.
func (a MentionAction) Valid() bool {
	return a == MentionActionKeepListening || a == MentionActionRelay || a == MentionActionJoining
}

// MentionLine is one excerpt line in a mention alert's before/after transcript window.
type MentionLine struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Speaker string  `json:"speaker,omitempty"`
	Text    string  `json:"text"`
}

// LiveMention is one detected mention of the owner or a watch-list term during a live meeting.
type LiveMention struct {
	ID            MentionID     `json:"id"`
	RecordingID   ID            `json:"recording_id"`
	Title         string        `json:"title,omitempty"`
	Kind          MentionKind   `json:"kind"`
	Matched       string        `json:"matched"`
	Speaker       string        `json:"speaker,omitempty"`
	Text          string        `json:"text"`
	At            float64       `json:"at"`
	DetectedAt    time.Time     `json:"detected_at"`
	Before        []MentionLine `json:"before,omitempty"`
	After         []MentionLine `json:"after,omitempty"`
	AfterReady    bool          `json:"after_ready,omitempty"`
	Status        MentionStatus `json:"status"`
	RelayedText   string        `json:"relayed_text,omitempty"`
	RelayDelivery RelayDelivery `json:"relay_delivery,omitempty"`
	UpdatedAt     time.Time     `json:"updated_at,omitzero"`
}

// MeetingWatchList is the owner's persisted watch-list configuration for meeting mention alerts.
type MeetingWatchList struct {
	Terms []string `json:"terms"`
}

// RelayDelivery reports how an owner-directed relay message was delivered to the meeting.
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

// RelayID identifies one owner relay request.
type RelayID string

// String returns the ID as sent on the wire.
func (v RelayID) String() string { return string(v) }

// CaptureRelayRequest is a provider-neutral request to speak or post a message on the owner's behalf.
type CaptureRelayRequest struct {
	RecordingID ID        `json:"recording_id"`
	RelayID     RelayID   `json:"relay_id"`
	MentionID   MentionID `json:"mention_id,omitempty"`
	OwnerName   string    `json:"owner_name,omitempty"`
	Text        string    `json:"text"`
}

// CaptureRelayResult is the authoritative outcome of delivering a relay request in a live meeting.
type CaptureRelayResult struct {
	RelayID    RelayID       `json:"relay_id"`
	Delivery   RelayDelivery `json:"delivery"`
	Reason     RelayReason   `json:"reason,omitempty"`
	FramedText string        `json:"framed_text,omitempty"`
	WaitedMS   int64         `json:"waited_ms,omitempty"`
}

// CaptureRelayHandler executes an owner-directed relay in an active server-captured meeting.
// ok is false when recording id is not held by this capture provider.
type CaptureRelayHandler func(ctx context.Context, req CaptureRelayRequest) (res CaptureRelayResult, ok bool, err error)

// CaptureMentionHandler delivers a finalized live mention alert to a capture provider's owner channel
// (for example, a Feishu DM interactive card).
type CaptureMentionHandler func(ctx context.Context, mention LiveMention)

// CaptureProxyRegistrar is an optional extension of Capture implemented by the recording module so
// capture providers (such as meetingbot) can register provider-neutral relay and mention-delivery handlers
// without breaking older Capture mocks.
type CaptureProxyRegistrar interface {
	RegisterRelayHandler(kind CaptureKind, fn CaptureRelayHandler)
	RegisterMentionHandler(kind CaptureKind, fn CaptureMentionHandler)
}

// NormalizeWatchTerms trims, strips control characters, bounds length, and deduplicates watch-list terms
// case-insensitively (at most 50 terms, each at most 64 runes).
func NormalizeWatchTerms(raw []string) []string {
	const (
		maxTerms = 50
		maxRunes = 64
	)
	out := make([]string, 0, min(len(raw), maxTerms))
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
		if len([]rune(clean)) > maxRunes {
			clean = string([]rune(clean)[:maxRunes])
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
		if len(out) >= maxTerms {
			break
		}
	}
	return out
}
