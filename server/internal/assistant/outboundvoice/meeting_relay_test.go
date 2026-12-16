package outboundvoice

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestPrepareMeetingRelayCardAndAuditRow(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	summary := "Relay in \"Weekly Review\":\nAlice asked me to share: Agree with plan B."
	ix, rawLint := PrepareMeetingRelayCard(
		proto.OutboundVoiceGateModeStrict,
		"ix-relay-1", "server", "c-main",
		summary, "Agree with plan B.", "Weekly Review",
		now, 2*time.Second,
	)
	if ix.Kind != proto.IxPermission || ix.ToolName != "meeting_relay" || !ix.OutwardWrite || ix.DecisionClass != proto.DecisionOutward {
		t.Fatalf("unexpected meeting_relay card metadata: %+v", ix)
	}
	if ix.EditableText != "Agree with plan B." || !strings.Contains(ix.Summary, "Weekly Review") || ix.DraftSHA256 == "" {
		t.Fatalf("card missing title, editable text, or draft hash: %+v", ix)
	}

	edited, editedFrom, err := EffectiveMeetingRelayText(ix, proto.Resolution{
		EditedText: "Agree with plan B, ETA Friday.",
	}, "Weekly Review")
	if err != nil {
		t.Fatalf("EffectiveMeetingRelayText: %v", err)
	}
	if edited != "Agree with plan B, ETA Friday." || editedFrom != "Agree with plan B." {
		t.Fatalf("unexpected edit resolution: edited=%q from=%q", edited, editedFrom)
	}

	row := BuildMeetingRelayAuditRow(
		ix.ID, "server", "c-main", "rec-1", "Weekly Review",
		"Alice asked me to share: "+edited, ix.EditableText, editedFrom,
		connectorwire.SentOriginMain, rawLint, "", proto.ToneCardRef{}, now,
	)
	if row.Connector != "meeting" || row.Action != "meeting_relay" || !strings.Contains(row.Text, "Agree with plan B, ETA Friday.") {
		t.Fatalf("unexpected SentAsUser audit row: %+v", row)
	}
}
