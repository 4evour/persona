package botcard

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	// MeetingMessageProvenanceKey stores Feishu message IDs sent by Persona that carry meeting-derived
	// text (mention alert cards, live meeting cards, late-answer DMs, audio grant cards, caption answers)
	// so quotes and forwards recognize them by ID even across restarts or degraded Feishu read-back.
	MeetingMessageProvenanceKey = "lark.meeting_message_provenance"

	// MeetingMessageProvenanceTTL bounds how long message provenance entries are retained in storage.
	MeetingMessageProvenanceTTL = 7 * 24 * time.Hour

	maxMeetingMessageProvenanceEntries = 512

	MeetingMessageKindMentionAlert  = "mention_alert"
	MeetingMessageKindLiveCard      = "live_card"
	MeetingMessageKindLateAnswer    = "late_answer"
	MeetingMessageKindOwnerGrant    = "owner_grant"
	MeetingMessageKindCaptionAnswer = "caption_answer"
)

type meetingMessageProvenanceEntry struct {
	Kind        string    `json:"kind,omitempty"`
	RecordingID string    `json:"rec,omitempty"`
	MentionID   string    `json:"mid,omitempty"`
	At          time.Time `json:"at"`
}

type meetingMessageProvenanceMap struct {
	Items map[string]meetingMessageProvenanceEntry `json:"items"`
}

// RecordMeetingMessageProvenance updates raw provenance JSON with msgID -> (kind, recordingID, mentionID),
// pruning entries older than MeetingMessageProvenanceTTL and capping total retained entries.
func RecordMeetingMessageProvenance(raw json.RawMessage, msgID, kind, recordingID, mentionID string, now time.Time) (json.RawMessage, error) {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		if len(raw) == 0 {
			return json.RawMessage(`{"items":{}}`), nil
		}
		return raw, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var doc meetingMessageProvenanceMap
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &doc)
	}
	if doc.Items == nil {
		doc.Items = map[string]meetingMessageProvenanceEntry{}
	}
	for id, entry := range doc.Items {
		if entry.At.IsZero() || now.Sub(entry.At) > MeetingMessageProvenanceTTL {
			delete(doc.Items, id)
		}
	}
	recID := ""
	if isSafeCardRefID(strings.TrimSpace(recordingID)) {
		recID = strings.TrimSpace(recordingID)
	}
	mid := ""
	if isSafeCardRefID(strings.TrimSpace(mentionID)) {
		mid = strings.TrimSpace(mentionID)
	}
	doc.Items[msgID] = meetingMessageProvenanceEntry{
		Kind:        strings.TrimSpace(kind),
		RecordingID: recID,
		MentionID:   mid,
		At:          now,
	}
	for len(doc.Items) > maxMeetingMessageProvenanceEntries {
		var oldestID string
		var oldestAt time.Time
		hasOldest := false
		for id, entry := range doc.Items {
			if id == msgID {
				continue
			}
			if !hasOldest || entry.At.Before(oldestAt) || (entry.At.Equal(oldestAt) && id < oldestID) {
				oldestID, oldestAt, hasOldest = id, entry.At, true
			}
		}
		if !hasOldest {
			break
		}
		delete(doc.Items, oldestID)
	}
	return json.Marshal(doc)
}

// LookupMeetingMessageProvenance looks up msgID in raw provenance JSON, returning its sanitized
// (kind, recordingID, mentionID, true) when present and within MeetingMessageProvenanceTTL.
func LookupMeetingMessageProvenance(raw json.RawMessage, msgID string, now time.Time) (kind, recordingID, mentionID string, ok bool) {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" || len(raw) == 0 {
		return "", "", "", false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var doc meetingMessageProvenanceMap
	if json.Unmarshal(raw, &doc) != nil || len(doc.Items) == 0 {
		return "", "", "", false
	}
	entry, exists := doc.Items[msgID]
	if !exists || entry.At.IsZero() || now.Sub(entry.At) > MeetingMessageProvenanceTTL {
		return "", "", "", false
	}
	if isSafeCardRefID(entry.RecordingID) {
		recordingID = entry.RecordingID
	}
	if isSafeCardRefID(entry.MentionID) {
		mentionID = entry.MentionID
	}
	return entry.Kind, recordingID, mentionID, true
}
