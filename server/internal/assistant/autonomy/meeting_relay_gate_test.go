package autonomy

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestMeetingRelayRequiresOwnerConfirmationUnderAutonomousPolicy(t *testing.T) {
	caller := EvaluateCallerTrust(
		NewCallerContext(settings.OrchestrationAutonomous, "srv", "main-1").
			WithRoles(true, false, false, false),
	)
	if !caller.Allowed() {
		t.Fatalf("expected trusted main caller under autonomous policy, got reason=%q", caller.Reason())
	}

	for _, toolName := range []string{"meeting_relay", "MEETING_RELAY", "persona.meeting_relay", "mcp__persona__meeting_relay", "mcp__jarvis__meeting_relay"} {
		ix := proto.Interaction{
			ID:            "ix-relay-1",
			MachineID:     "srv",
			SessionID:     "main-1",
			Kind:          proto.IxPermission,
			ToolName:      toolName,
			OutwardWrite:  true,
			DecisionClass: proto.DecisionOutward,
			Summary:       "Relay in “Design review”: Alice asked me to share: Approve budget.",
		}
		if got := EvaluatePreparedCard(caller, ix, func() bool { return false }, nil); got.Allowed() || got.Reason() != "meeting_relay_owner_only" {
			t.Fatalf("EvaluatePreparedCard(%s) = allowed:%v reason:%q, want denied meeting_relay_owner_only", toolName, got.Allowed(), got.Reason())
		}
		if got := EvaluateHubCard(caller, ix, false, func() bool { return false }); got.Allowed() || got.Reason() != "meeting_relay_owner_only" {
			t.Fatalf("EvaluateHubCard(%s) = allowed:%v reason:%q, want denied meeting_relay_owner_only", toolName, got.Allowed(), got.Reason())
		}
		if got := EvaluateAgentCard(caller, ix, false, func() bool { return false }); got.Allowed() || got.Reason() != "meeting_relay_owner_only" {
			t.Fatalf("EvaluateAgentCard(%s) = allowed:%v reason:%q, want denied meeting_relay_owner_only", toolName, got.Allowed(), got.Reason())
		}
	}
}

func TestExternalDataTurnForMessageSurvivesMatchingUserSpokeAndIndirectCtx(t *testing.T) {
	eng := NewEngine()
	now := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)

	// Mark tied to client_msg_id survives a delayed clear for the same message ID.
	eng.MarkExternalDataTurnForMessage("srv", "c-main", "voice-msg-1", "external_share_via", now)
	eng.ClearExternalDataTurnForMessage(context.Background(), "srv", "c-main", "voice-msg-1")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(time.Second)) {
		t.Fatal("mark was cleared by delayed user_spoke carrying the same via client_msg_id")
	}

	// Mark also survives an indirect user_spoke even when client_msg_id is empty.
	eng.ClearExternalDataTurnForMessage(MarkIndirectCtx(context.Background(), true), "srv", "c-main", "")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(2*time.Second)) {
		t.Fatal("mark was cleared by indirect user_spoke context")
	}

	// A genuine subsequent owner message with a different client_msg_id clears the mark normally.
	eng.ClearExternalDataTurnForMessage(context.Background(), "srv", "c-main", "owner-msg-2")
	if eng.HasExternalDataTurn("srv", "c-main", now.Add(3*time.Second)) {
		t.Fatal("subsequent genuine owner message did not clear external-data mark")
	}
}
