package autonomy

import (
	"testing"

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
