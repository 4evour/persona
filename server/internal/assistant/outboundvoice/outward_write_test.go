package outboundvoice

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/connectorwire"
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
	LintOutwardIngress(&plain, proto.OutboundVoiceGateModeStrict, false)
	if plain.LintReport != nil || plain.DraftSHA256 != "" {
		t.Fatalf("non-outward sensitivity card was linted: %+v", plain)
	}
	LintOutwardIngress(&ix, proto.OutboundVoiceGateModeStrict, true)
	if ix.Kind != proto.IxPermission || ix.ToolName != "exampleim_send" || !ix.OutwardWrite || ix.DecisionClass != proto.DecisionOutward {
		t.Fatalf("unexpected outward card metadata: %+v", ix)
	}
	if ix.EditableText != "Agree with plan B." || !strings.Contains(ix.Summary, "design channel") || ix.DraftSHA256 == "" {
		t.Fatalf("card missing summary, editable text, or draft hash: %+v", ix)
	}
	// A card that is not an outward write keeps no lint even with text, so a bridge caller cannot ask for one.
	inward := proto.Interaction{Kind: proto.IxPermission, EditableText: "x"}
	LintOutwardIngress(&inward, proto.OutboundVoiceGateModeStrict, true)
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
	var through map[string]string
	if err := json.Unmarshal(row.LetThrough, &through); err != nil || through["interaction_id"] != ix.ID || through["edited_from"] != "Agree with plan B." {
		t.Fatalf("audit row let_through = %s (err %v), want the card and the draft the owner changed", row.LetThrough, err)
	}
}
