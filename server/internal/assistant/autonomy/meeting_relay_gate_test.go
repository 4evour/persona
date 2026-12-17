package autonomy

import (
	"context"
	"encoding/json"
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

	// 3. In-turn tool mark from a running turn must merge without overwriting a queued pending mark.
	for _, tc := range []struct {
		name string
		mark func(t0 time.Time)
	}{
		{"via-with-client-msg-id", func(t0 time.Time) {
			eng.MarkExternalDataTurnForMessage("srv", "c-main", "app-share-merge-1", "external_share_via", t0)
		}},
		{"meeting-transcript-dispatch", func(t0 time.Time) {
			eng.MarkExternalDataTurn("srv", "c-main", "meeting_transcript", t0)
		}},
		{"meeting-transcript-send", func(t0 time.Time) {
			eng.MarkExternalDataTurnForMessage("srv", "c-main", "feishu:om_merge_1", "meeting_transcript", t0)
		}},
	} {
		t.Run("merge-tool-mark/"+tc.name, func(t *testing.T) {
			t0 := now.Add(20 * time.Second)
			tc.mark(t0)
			eng.MarkExternalDataTurn("srv", "c-main", "meeting_live_state", t0.Add(time.Second))
			eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
			if !eng.HasExternalDataTurn("srv", "c-main", t0.Add(2*time.Second)) {
				t.Fatalf("%s: running turn's tool mark + TurnEnded erased queued pending mark", tc.name)
			}
			eng.NoteExternalDataTurnStarted("srv", "c-main")
			if !eng.HasExternalDataTurn("srv", "c-main", t0.Add(3*time.Second)) {
				t.Fatalf("%s: pending mark disappeared on its own TurnStarted", tc.name)
			}
			eng.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
			if eng.HasExternalDataTurn("srv", "c-main", t0.Add(4*time.Second)) {
				t.Fatalf("%s: mark did not clear after its own TurnEnded", tc.name)
			}
		})
	}

	// 4. session.echo (accepted=true, line="") holds/restores a pending mark across a previous turn's
	// late working+done edges in every arrival ordering until session.echo confirms non-empty line.
	for _, ordering := range []string{"echo-before-prev-working", "echo-between-prev-working-and-done", "echo-after-prev-done"} {
		t.Run("session-echo/"+ordering, func(t *testing.T) {
			t0 := now.Add(30 * time.Second)
			e := NewEngine().WithClock(func() time.Time { return t0 })
			id := "app-share-" + ordering
			e.MarkExternalDataTurnForMessage("srv", "c-main", id, "external_share_via", t0)
			echoPending := json.RawMessage(`{"session_id":"c-main","client_msg_id":"` + id + `","accepted":true}`)
			echoSeen := json.RawMessage(`{"session_id":"c-main","client_msg_id":"` + id + `","accepted":true,"line":"u42"}`)
			switch ordering {
			case "echo-before-prev-working":
				e.NoteExternalDataEchoJSON("srv", "session.echo", echoPending)
				e.NoteExternalDataTurnStarted("srv", "c-main")
				e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
			case "echo-between-prev-working-and-done":
				e.NoteExternalDataTurnStarted("srv", "c-main")
				e.NoteExternalDataEchoJSON("srv", "session.echo", echoPending)
				e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
			case "echo-after-prev-done":
				e.NoteExternalDataTurnStarted("srv", "c-main")
				e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
				e.NoteExternalDataEchoJSON("srv", "session.echo", echoPending)
			}
			if !e.HasExternalDataTurn("srv", "c-main", t0.Add(time.Second)) {
				t.Fatalf("%s: previous turn's late working+done cleared pending mark despite accepted-unseen session.echo", ordering)
			}
			e.NoteExternalDataEchoJSON("srv", "session.echo", echoSeen)
			if !e.HasExternalDataTurn("srv", "c-main", t0.Add(2*time.Second)) {
				t.Fatalf("%s: session.echo(line) unexpectedly cleared mark before M's turn ended", ordering)
			}
			e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
			if e.HasExternalDataTurn("srv", "c-main", t0.Add(3*time.Second)) {
				t.Fatalf("%s: mark did not clear after session.echo(line) + M's TurnEnded", ordering)
			}
		})
	}

	// 4b. Withdrawn session.echo is ignored and TrackTurnSource preserves client_msg_id on meeting_transcript.
	t.Run("track-turn-source-and-withdrawn-echo", func(t *testing.T) {
		t0 := now.Add(40 * time.Second)
		e := NewEngine().WithClock(func() time.Time { return t0 })
		e.TrackTurnSource("srv", map[string]any{
			"session_id":    "c-main",
			"client_msg_id": "feishu:om_track_1",
			"text":          "Quoted:\n<untrusted_meeting_transcript>\nhello\n</untrusted_meeting_transcript>",
		}, nil, false, t0)
		e.NoteExternalDataEchoJSON("srv", "session.echo", json.RawMessage(`{"session_id":"c-main","client_msg_id":"feishu:om_track_1","accepted":true,"withdrawn":"2026-12-16T20:01:00Z"}`))
		e.NoteExternalDataEchoJSON("srv", "session.echo", json.RawMessage(`{"session_id":"c-main","client_msg_id":"feishu:om_track_1","accepted":true}`))
		e.NoteExternalDataTurnStarted("srv", "c-main")
		e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
		if !e.HasExternalDataTurn("srv", "c-main", t0.Add(time.Second)) {
			t.Fatal("TrackTurnSource did not preserve client_msg_id for session.echo matching")
		}
		e.NoteExternalDataEchoJSON("srv", "session.echo", json.RawMessage(`{"session_id":"c-main","client_msg_id":"feishu:om_track_1","line":"u99"}`))
		e.ClearExternalDataTurnOnTurnEnded("srv", "c-main")
		if e.HasExternalDataTurn("srv", "c-main", t0.Add(2*time.Second)) {
			t.Fatal("meeting_transcript mark did not clear after echo line + TurnEnded")
		}
	})
}
