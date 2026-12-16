package outboundvoice

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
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
	cardWait time.Duration,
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
		ExpiresAt:     now.Add(cardWait),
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

type sentAuditStore interface {
	RecordSentAsUser(context.Context, connectorwire.SentAsUser) (int64, error)
	SetSentAsUserOutcome(context.Context, int64, string) error
}

// RunMeetingRelayConfirmation runs the phone approval card, voice-gate validation, and SentAsUser audit
// lifecycle for a model-initiated meeting_relay call via caller-supplied effect callbacks.
func RunMeetingRelayConfirmation(
	ctx context.Context,
	cardID, machine, session, recordingID, meetingTitle, rawText, summary string,
	mode proto.OutboundVoiceGateMode,
	originKind connectorwire.SentOriginKind,
	toneCard proto.ToneCardRef,
	now func() time.Time,
	cardWait, initialWait time.Duration,
	waitingText string,
	frameFn func(string) string,
	waitCard func(context.Context, proto.Interaction, approvalops.Operation) (approvalops.Outcome, error),
	auditStore any,
	apply func(context.Context, string) (string, string, error),
) (string, error) {
	var recordAudit func(context.Context, connectorwire.SentAsUser) (int64, error)
	var setOutcome func(context.Context, int64, string) error
	if st, ok := auditStore.(sentAuditStore); ok {
		recordAudit, setOutcome = st.RecordSentAsUser, st.SetSentAsUserOutcome
	}
	ix, rawLint := PrepareMeetingRelayCard(mode, cardID, machine, session, summary, rawText, meetingTitle, now(), cardWait)
	op := approvalops.Operation{
		InitialWait: initialWait,
		Denied:      "The owner declined the meeting relay: nothing was spoken or posted.",
		Unanswered:  "The meeting relay confirmation expired before the owner answered: nothing was spoken or posted.",
		Apply: func(applyCtx context.Context, res proto.Resolution) (string, error) {
			effective, editedFrom, err := EffectiveMeetingRelayText(ix, res, meetingTitle)
			if err != nil {
				return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
			}
			var auditID int64
			if recordAudit != nil {
				row := BuildMeetingRelayAuditRow(cardID, machine, session, recordingID, meetingTitle, frameFn(effective), rawText, editedFrom, originKind, rawLint, AttestedEditReason(rawText, &res), toneCard, now())
				auditID, _ = recordAudit(applyCtx, row)
			}
			outJSON, outcome, err := apply(applyCtx, effective)
			if auditID != 0 && setOutcome != nil {
				_ = setOutcome(context.WithoutCancel(applyCtx), auditID, outcome)
			}
			return outJSON, err
		},
	}
	outcome, err := waitCard(ctx, ix, op)
	if err != nil {
		return "", err
	}
	if outcome.Clarifying {
		return waitingText, nil
	}
	return outcome.Text, nil
}
