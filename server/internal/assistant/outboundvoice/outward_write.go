package outboundvoice

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// An outward extension write is a contributes.mcp_tools write whose manifest declares audience human_external: its
// text reaches people outside the owner's own space. The extension manager (internal/extmgr) puts its card up with the
// text the owner may edit (EditableText) and the OwnerOnly operation; the helpers below are the card's lint, the text
// the owner approved, and the sent-as-user row an approved write leaves.

// LintOutwardIngress lints an outward extension write card on the extensions' prepared-card bridge, after
// ScrubIngress has dropped whatever lint the card carried in: when the tool declares sensitivity outward and the card
// carries text the owner may edit, the card gets the server-computed lint report and draft hash the owner's gate mode
// asks for, so the owner sees them and a hard block needs their acknowledgement before the write runs.
func LintOutwardIngress(ix *proto.Interaction, mode proto.OutboundVoiceGateMode, outward bool) {
	if ix == nil || !outward || !ix.OutwardWrite || ix.Kind != proto.IxPermission || strings.TrimSpace(ix.EditableText) == "" {
		return
	}
	wireLint, _, draftSHA := LintMessageSend(mode, ix.EditableText, "", string(connectorwire.OutboundIdentityUser), nil, nil)
	ix.LintReport, ix.DraftSHA256 = wireLint, draftSHA
}

// EffectiveOutwardWriteText resolves the text the owner approved on an outward write card (EditedText when they
// changed it) after the voice-gate checks (hard-block acknowledgement, draft hash, edit reason). editedFrom is the
// card's text when the owner changed it, else empty.
func EffectiveOutwardWriteText(ix proto.Interaction, res proto.Resolution, sourceFacts string) (text, editedFrom string, err error) {
	if err := ValidateVoiceGateResolution(ix, res, sourceFacts); err != nil {
		return "", "", err
	}
	edited := strings.TrimSpace(res.EditedText)
	if edited != "" && edited != strings.TrimSpace(ix.EditableText) {
		return edited, ix.EditableText, nil
	}
	return strings.TrimSpace(ix.EditableText), "", nil
}

// BuildOutwardWriteAuditRow is the sent-as-user row of an approved outward write: the extension (connector) and tool
// (action) that sent it, the conversation that asked, the card that let it through with the draft the owner changed,
// and the text that went out, stamped with the voice meta and authorship every audited outward write carries.
func BuildOutwardWriteAuditRow(
	cardID, machine, session, extension, action, sentText, rawDraft, editedFrom string,
	originKind connectorwire.SentOriginKind,
	lintReport *proto.VoiceLintReport,
	editReason proto.VoiceLintEditReason,
	toneCard proto.ToneCardRef,
	now time.Time,
) connectorwire.SentAsUser {
	identity := string(connectorwire.OutboundIdentityUser)
	through, _ := json.Marshal(AuditThrough("card", cardID, "app", action, "", editedFrom, "approved", ""))
	target, _ := json.Marshal(AuditTarget(extension, "", identity, "", "", "", "", false))
	origin := map[string]string{}
	if machine != "" {
		origin["machine_id"] = machine
	}
	if session != "" {
		origin["session_id"] = session
	}
	originJSON, _ := json.Marshal(origin)
	row := connectorwire.SentAsUser{
		At:         now.UTC(),
		Connector:  extension,
		Action:     action,
		Target:     target,
		Text:       sentText,
		Origin:     originJSON,
		LetThrough: through,
	}
	StampSentVoiceMeta(&row, identity, originKind, machine, "", lintReport, editReason)
	StampSentAuthorship(&row, identity, "approval", "app", sentText, toneCard, rawDraft, editedFrom)
	return row
}
