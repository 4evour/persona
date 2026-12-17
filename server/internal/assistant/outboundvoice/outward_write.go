package outboundvoice

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/voicelint"
)

// An outward extension write is a contributes.mcp_tools write whose manifest declares audience human_external: its
// text reaches people outside the owner's own space. The extension manager (internal/extmgr) puts its card up with the
// text the owner may edit (EditableText) and the OwnerOnly operation; the helpers below are the card's lint, the text
// the owner approved, and the sent-as-user row an approved write leaves.

// LintOutwardIngress lints an outward extension write card on the extensions' prepared-card bridge, after
// ScrubIngress has dropped whatever lint the card carried in. text is everything the write sends to people (every
// visible text field of the call, not only the one the owner may edit), "" when the tool does not declare sensitivity
// outward. The card gets the lint report the owner's gate mode asks for over all of that text, a hard block's summary
// line, and the draft hash of the text the owner may edit, so a hard block anywhere in the write needs their
// acknowledgement. op's Apply then runs with that card (OutwardCardOf), so the write checks the text it finally sends
// against it (OutwardSentLint).
func LintOutwardIngress(ix *proto.Interaction, op *approval.Operation, mode proto.OutboundVoiceGateMode, lang i18n.Lang, text string) {
	if ix == nil || !ix.OutwardWrite || ix.Kind != proto.IxPermission || strings.TrimSpace(text) == "" {
		return
	}
	ix.LintReport, _, _ = LintMessageSend(mode, text, "", string(connectorwire.OutboundIdentityUser), nil, nil)
	if strings.TrimSpace(ix.EditableText) != "" {
		ix.DraftSHA256 = voicelint.DraftSHA256(ix.EditableText)
	}
	if ix.HasVoiceLintHardBlocks() {
		ix.Summary = PrependHardBlockSummary(lang, ix.Summary, ix.LintReport)
	}
	if op != nil && op.Apply != nil {
		card, apply := outwardCard{ix: *ix, mode: mode}, op.Apply
		op.Apply = func(ctx context.Context, res proto.Resolution) (string, error) {
			return apply(context.WithValue(ctx, outwardCardKey{}, card), res)
		}
	}
}

// outwardCardKey carries an outward write's linted card into its Apply (LintOutwardIngress).
type outwardCardKey struct{}

type outwardCard struct {
	ix   proto.Interaction
	mode proto.OutboundVoiceGateMode
}

// OutwardCardOf is the card of an outward write as the owner saw it, linted by LintOutwardIngress, and the gate mode
// it was linted in, when ctx is that card's Apply's; else ix as given, "" and false.
func OutwardCardOf(ctx context.Context, ix proto.Interaction) (proto.Interaction, proto.OutboundVoiceGateMode, bool) {
	c, ok := ctx.Value(outwardCardKey{}).(outwardCard)
	if !ok || c.ix.ID != ix.ID {
		return ix, "", false
	}
	return c.ix, c.mode, true
}

// OutwardSentLint is the voice gate's last check on an approved outward write, on sent, the whole text it sends after
// the owner's edit, and the lint hits its sent-as-user row keeps. ValidateVoiceGateResolution relints only the edited
// text; a write with several visible text fields sends more than that, so a card that showed a hard block the owner did
// not acknowledge refuses a write whose text still has one anywhere (ErrAckRequired). The hits are sent's lint in the
// card's gate mode, nil when the card was not linted (linted false) or the mode is off.
func OutwardSentLint(card proto.Interaction, mode proto.OutboundVoiceGateMode, linted bool, res proto.Resolution, sent string) (*proto.VoiceLintReport, error) {
	if !linted {
		return nil, nil
	}
	_, hits, _ := LintMessageSend(mode, sent, "", string(connectorwire.OutboundIdentityUser), nil, nil)
	if card.HasVoiceLintHardBlocks() && !res.AckHardBlocks && hits != nil && len(hits.HardBlocks) > 0 {
		return nil, ErrAckRequired
	}
	return hits, nil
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
