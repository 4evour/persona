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

func TestHumanSendProtectsInTurnToolMarkAndPreviousTurnEndedPreservesFreshViaMark(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)
	eng := NewEngine().WithClock(func() time.Time { return now })

	// 1. Owner message o1 accepted by SendParams clears old state and records o1 as handled.
	eng.ClearExternalDataTurnForHumanSend("srv", "c-main", "o1", "What is going on?", now)
	// Model calls meeting_live_state in that turn -> sets in-turn tool mark (no client_msg_id).
	eng.MarkExternalDataTurn("srv", "c-main", "meeting_live_state", now.Add(time.Second))
	// Late session.user_spoke for o1 arrives after the tool mark -> must NOT clear it.
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "o1", "What is going on?")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(2*time.Second)) {
		t.Fatal("late user_spoke for already-handled owner message o1 cleared in-turn tool mark")
	}
	// A genuinely new owner message o2 clears the tool mark normally.
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "o2", "add y")
	if eng.HasExternalDataTurn("srv", "c-main", now.Add(3*time.Second)) {
		t.Fatal("new owner message o2 did not clear in-turn tool mark")
	}

	// 1b. Owner message with no client_msg_id is also protected by text digest against its own late user_spoke.
	eng.ClearExternalDataTurnForHumanSend("srv", "c-main", "", "Check meeting status", now.Add(3*time.Second))
	eng.MarkExternalDataTurn("srv", "c-main", "meeting_live_state", now.Add(4*time.Second))
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "", "Check meeting status")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(5*time.Second)) {
		t.Fatal("late id-less user_spoke for same owner message cleared in-turn tool mark")
	}
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "", "Different owner message")
	if eng.HasExternalDataTurn("srv", "c-main", now.Add(6*time.Second)) {
		t.Fatal("different id-less owner message did not clear tool mark")
	}

	// 1c. Two concurrent identical id-less owner sends keep a count so both late user_spoke events are absorbed.
	eng.ClearExternalDataTurnForHumanSend("srv", "c-main", "", "yes", now.Add(6*time.Second))
	eng.ClearExternalDataTurnForHumanSend("srv", "c-main", "", "yes", now.Add(6*time.Second))
	eng.MarkExternalDataTurn("srv", "c-main", "meeting_live_state", now.Add(7*time.Second))
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "", "yes")
	eng.ClearExternalDataTurnForUserSpoke(context.Background(), "srv", "c-main", "", "yes")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(8*time.Second)) {
		t.Fatal("second late id-less user_spoke for concurrent identical owner sends cleared in-turn tool mark")
	}

	// 2. Fresh pre-delivery via mark (with clientMsgID) and meeting_transcript dispatch mark survive
	// stale previous-turn TurnEnded events before TurnStarted, then clear once their own TurnStarted+TurnEnded runs.
	eng.MarkExternalDataTurnForMessage("srv", "c-main", "voice-via-1", "external_share_via", now.Add(9*time.Second))
	eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(10*time.Second)) {
		t.Fatal("stale TurnEnded before TurnStarted cleared pre-delivery via mark")
	}
	eng.NoteExternalDataTurnStarted("srv", "c-main")
	eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
	if eng.HasExternalDataTurn("srv", "c-main", now.Add(11*time.Second)) {
		t.Fatal("via mark did not clear after its own TurnStarted+TurnEnded")
	}

	eng.MarkExternalDataTurn("srv", "c-main", "meeting_transcript", now.Add(12*time.Second))
	eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
	if !eng.HasExternalDataTurn("srv", "c-main", now.Add(13*time.Second)) {
		t.Fatal("stale TurnEnded before TurnStarted cleared meeting_transcript dispatch mark")
	}
	eng.NoteExternalDataTurnStarted("srv", "c-main")
	eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
	if eng.HasExternalDataTurn("srv", "c-main", now.Add(14*time.Second)) {
		t.Fatal("meeting_transcript mark did not clear after its own TurnStarted+TurnEnded")
	}
}
