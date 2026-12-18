package outboundvoice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestPrepareOutwardWriteCardAndAuditRow(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	ix := proto.Interaction{
		ID:            "ix-outward-1",
		MachineID:     "server",
		SessionID:     "c-main",
		Kind:          proto.IxPermission,
		ToolName:      "exampleim_send",
		OutwardWrite:  true,
		DecisionClass: proto.DecisionOutward,
		Summary:       "Example IM: send to the design channel",
		EditableText:  "Agree with plan B.",
		CreatedAt:     now,
		ExpiresAt:     now.Add(15 * time.Minute),
	}
	// A tool that does not declare sensitivity outward is not linted; one that does gets the lint and draft hash.
	plain := ix
	LintOutwardIngress(&plain, nil, proto.OutboundVoiceGateModeStrict, i18n.En, "")
	if plain.LintReport != nil || plain.DraftSHA256 != "" {
		t.Fatalf("non-outward sensitivity card was linted: %+v", plain)
	}
	LintOutwardIngress(&ix, nil, proto.OutboundVoiceGateModeStrict, i18n.En, ix.EditableText)
	if ix.Kind != proto.IxPermission || ix.ToolName != "exampleim_send" || !ix.OutwardWrite || ix.DecisionClass != proto.DecisionOutward {
		t.Fatalf("unexpected outward card metadata: %+v", ix)
	}
	if ix.EditableText != "Agree with plan B." || !strings.Contains(ix.Summary, "design channel") || ix.DraftSHA256 == "" {
		t.Fatalf("card missing summary, editable text, or draft hash: %+v", ix)
	}
	// A card that is not an outward write keeps no lint even with text, so a bridge caller cannot ask for one.
	inward := proto.Interaction{Kind: proto.IxPermission, EditableText: "x"}
	LintOutwardIngress(&inward, nil, proto.OutboundVoiceGateModeStrict, i18n.En, "x")
	if inward.DraftSHA256 != "" {
		t.Fatalf("card without OutwardWrite was linted: %+v", inward)
	}

	edited, editedFrom, err := EffectiveOutwardWriteText(ix, proto.Resolution{
		EditedText: "Agree with plan B, ETA Friday.",
	}, "")
	if err != nil {
		t.Fatalf("EffectiveOutwardWriteText: %v", err)
	}
	if edited != "Agree with plan B, ETA Friday." || editedFrom != "Agree with plan B." {
		t.Fatalf("unexpected edit resolution: edited=%q from=%q", edited, editedFrom)
	}

	row := BuildOutwardWriteAuditRow(
		ix.ID, "server", "c-main", "example-im", "exampleim_send",
		edited, ix.EditableText, editedFrom,
		connectorwire.SentOriginMain, ix.LintReport, "", proto.ToneCardRef{}, now,
	)
	if row.Connector != "example-im" || row.Action != "exampleim_send" || !strings.Contains(row.Text, "Agree with plan B, ETA Friday.") {
		t.Fatalf("unexpected SentAsUser audit row: %+v", row)
	}
	if row.Authored != proto.SentAuthoredModelEdited || row.OriginKind != connectorwire.SentOriginMain {
		t.Fatalf("audit row authorship/origin = %q/%q, want model_edited/main", row.Authored, row.OriginKind)
	}
	var through struct { // the fields this card sets; the row carries others besides
		InteractionID string `json:"interaction_id"`
		EditedFrom    string `json:"edited_from"`
	}
	if err := json.Unmarshal(row.LetThrough, &through); err != nil || through.InteractionID != ix.ID || through.EditedFrom != "Agree with plan B." {
		t.Fatalf("audit row let_through = %s (err %v), want the card and the draft the owner changed", row.LetThrough, err)
	}
}

// A write with several visible text fields is linted over all of them, and the answer is checked against the whole
// text the write finally sends: editing the field the owner may edit does not clear a hard block in another one.
func TestOutwardWriteLintCoversEveryVisibleField(t *testing.T) {
	body := "I will go ahead and delete your production config"
	ix := proto.Interaction{
		ID: "ix-outward-mail", Kind: proto.IxPermission, ToolName: "examplemail_send", OutwardWrite: true,
		Summary: "Example Mail: send to the team", EditableText: "Quick sync",
	}
	var seen proto.Interaction
	var seenMode proto.OutboundVoiceGateMode
	var linted bool
	op := approval.Operation{Apply: func(ctx context.Context, _ proto.Resolution) (string, error) {
		seen, seenMode, linted = OutwardCardOf(ctx, ix)
		return "sent", nil
	}}
	LintOutwardIngress(&ix, &op, proto.OutboundVoiceGateModeStrict, i18n.En, "Quick sync\n"+body)
	if !ix.HasVoiceLintHardBlocks() {
		t.Fatalf("the hard block in the second visible field was not linted: %+v", ix.LintReport)
	}
	if ix.DraftSHA256 == "" || ix.EditableText != "Quick sync" || !strings.HasPrefix(ix.Summary, HardBlockSummaryLine(i18n.En, ix.LintReport)) {
		t.Fatalf("card lost its draft hash, editable text or hard-block summary: %+v", ix)
	}
	if _, err := op.Apply(t.Context(), proto.Resolution{}); err != nil || !linted || seenMode != proto.OutboundVoiceGateModeStrict || !seen.HasVoiceLintHardBlocks() {
		t.Fatalf("Apply did not get the linted card: linted=%v mode=%q card=%+v err=%v", linted, seenMode, seen, err)
	}
	if _, _, ok := OutwardCardOf(t.Context(), ix); ok {
		t.Fatal("a context that is not the card's Apply's carried its card")
	}

	allow := true
	edited := proto.Resolution{Allow: &allow, EditedText: "Quick sync today"}
	if _, err := OutwardSentLint(seen, seenMode, true, edited, "Quick sync today\n"+body); !errors.Is(err, ErrAckRequired) {
		t.Fatalf("edited first field with the hard block left in the second: err = %v, want ErrAckRequired", err)
	}
	acked := edited
	acked.AckHardBlocks = true
	hits, err := OutwardSentLint(seen, seenMode, true, acked, "Quick sync today\n"+body)
	if err != nil || hits == nil || len(hits.HardBlocks) == 0 {
		t.Fatalf("acknowledged hard block: hits=%+v err=%v, want the sent text's hits", hits, err)
	}
	if hits, err := OutwardSentLint(seen, seenMode, true, edited, "Quick sync today\nSee you at three."); err != nil || hits != nil && len(hits.HardBlocks) > 0 {
		t.Fatalf("text without a hard block left: hits=%+v err=%v", hits, err)
	}
	if hits, err := OutwardSentLint(ix, "", false, edited, body); err != nil || hits != nil {
		t.Fatalf("a card the bridge did not lint got hits=%+v err=%v", hits, err)
	}
	advisory := proto.Interaction{ID: "ix-advisory", Kind: proto.IxPermission, OutwardWrite: true, EditableText: "Quick sync"}
	LintOutwardIngress(&advisory, nil, proto.OutboundVoiceGateModeAdvisory, i18n.En, "Quick sync\n"+body)
	if advisory.HasVoiceLintHardBlocks() {
		t.Fatalf("advisory mode kept a hard block: %+v", advisory.LintReport)
	}
	if _, err := OutwardSentLint(advisory, proto.OutboundVoiceGateModeAdvisory, true, edited, "Quick sync today\n"+body); err != nil {
		t.Fatalf("advisory mode refused the write: %v", err)
	}
}
