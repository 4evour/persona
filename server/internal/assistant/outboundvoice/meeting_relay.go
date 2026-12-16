package outboundvoice

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// PrepareMeetingRelayCard builds the phone approval Interaction for a model-initiated meeting_relay call,
// running the outbound voice style linter on rawText and putting the target meeting title and final framed
// wording in Summary.
func PrepareMeetingRelayCard(
	mode proto.OutboundVoiceGateMode,
	id, machine, session, summary, rawText, sourceFacts string,
	now time.Time,
	initialWait time.Duration,
) (proto.Interaction, *proto.VoiceLintReport) {
	wireLint, rawLint, draftSHA := LintMessageSend(mode, rawText, sourceFacts, string(connectorwire.OutboundIdentityBot), nil, nil)
	ix := proto.Interaction{
		ID:            id,
		MachineID:     machine,
		SessionID:     session,
		Kind:          proto.IxPermission,
		ToolName:      "meeting_relay",
		SessionTitle:  "Persona",
		OutwardWrite:  true,
		DecisionClass: proto.DecisionOutward,
		Summary:       summary,
		EditableText:  rawText,
		LintReport:    wireLint,
		DraftSHA256:   draftSHA,
		CreatedAt:     now,
		ExpiresAt:     now.Add(initialWait),
	}
	return ix, rawLint
}

// EffectiveMeetingRelayText resolves the text approved by the owner (applying EditedText when non-empty)
// and validates voice-gate requirements (hard-block ack, draft hash, edit reason).
func EffectiveMeetingRelayText(ix proto.Interaction, res proto.Resolution, sourceFacts string) (string, string, error) {
	if err := ValidateVoiceGateResolution(ix, res, sourceFacts); err != nil {
		return "", "", err
	}
	edited := strings.TrimSpace(res.EditedText)
	if edited != "" && edited != strings.TrimSpace(ix.EditableText) {
		return edited, ix.EditableText, nil
	}
	return strings.TrimSpace(ix.EditableText), "", nil
}

// BuildMeetingRelayAuditRow constructs an audited SentAsUser row for an approved meeting_relay send.
func BuildMeetingRelayAuditRow(
	cardID, machine, session, recordingID, meetingTitle, sentText, rawDraft, editedFrom string,
	originKind connectorwire.SentOriginKind,
	lintReport *proto.VoiceLintReport,
	editReason proto.VoiceLintEditReason,
	toneCard proto.ToneCardRef,
	now time.Time,
) connectorwire.SentAsUser {
	through, _ := json.Marshal(AuditThrough("approval", cardID, "app", "meeting_relay", "bot", editedFrom, "approved", ""))
	target, _ := json.Marshal(AuditTarget("meeting", recordingID, string(connectorwire.OutboundIdentityBot), meetingTitle, recordingID, "bot", "", false))
	row := connectorwire.SentAsUser{
		At:         now.UTC(),
		Connector:  "meeting",
		Action:     "meeting_relay",
		Target:     target,
		Text:       sentText,
		LetThrough: through,
	}
	StampSentVoiceMeta(&row, string(connectorwire.OutboundIdentityBot), originKind, machine, "", lintReport, editReason)
	StampSentAuthorship(&row, string(connectorwire.OutboundIdentityBot), "approval", "app", sentText, toneCard, rawDraft, editedFrom)
	return row
}
