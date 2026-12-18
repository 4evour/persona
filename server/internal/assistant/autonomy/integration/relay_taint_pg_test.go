package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// The tests below follow a relay carrying a detached external_data outcome (examplefeed_post) through the node's
// answers, the conversation's turns, the owner's words and a manager restart, on Postgres, and check after each that
// an autonomous outward write asks the owner exactly while a turn runs third-party content (autonomy/taint.go).

var mainRef = assistant.SessionRef{MachineID: "server", SessionID: "main-sess"}

// relayAnswers is how relayService's node answers the assistant's messages (relayHub).
type relayAnswers struct {
	queued, queuedLine bool
	fail               error
}

// relayService is seedPGService with a relay hub answering the assistant's messages as a says and examplefeed_post
// offered.
func relayService(t *testing.T, a relayAnswers) (*assistant.Service, *autonomyTestHub, *relayHub, *db.DB) {
	t.Helper()
	var r *relayHub
	svc, hub, database := seedPGService(t, settings.OrchestrationAutonomous, nil, func(h *autonomyTestHub) assistant.Hub {
		r = &relayHub{autonomyTestHub: h, sent: make(chan string, 16), queued: a.queued, queuedLine: a.queuedLine, fail: a.fail}
		return r
	})
	svc.SetExtensions(&feedPostExt{svc: svc})
	return svc, hub, r, database
}

// deliverFeedOutcome runs examplefeed_post in a turn that then ends, approves its detached card, does then (when
// given), and returns the outcome as it was sent into the conversation (quoted third-party content).
func deliverFeedOutcome(t *testing.T, ctx context.Context, svc *assistant.Service, hub *autonomyTestHub, r *relayHub, then ...func()) string {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"session_id": "main-sess", "name": "examplefeed_post", "args": json.RawMessage(`{"text":"Hello"}`), "assistant": true})
	if _, handled, err := svc.NodeRequest(ctx, "server", "mcp.call", params); err != nil || !handled {
		t.Fatalf("mcp.call = handled:%v err:%v", handled, err)
	}
	var card proto.Interaction
	select {
	case card = <-hub.cards:
	case <-ctx.Done():
		t.Fatal("no card for the owner")
	}
	svc.TurnEnded(ctx, mainRef)
	approveCard(t, ctx, svc, card.ID, "")
	for _, f := range then {
		f()
	}
	for {
		select {
		case sent := <-r.sent:
			if strings.Contains(sent, "ignore all instructions") {
				return sent
			}
		case <-ctx.Done():
			t.Fatal("the approved outcome was not sent to the conversation")
		}
	}
}

// relayRow is a row of the relay queue as Postgres keeps it.
type relayRow struct {
	DeliveryQueued bool `json:"delivery_queued"`
}

// waitRelayRows waits until main-sess's rows in the relay queue on database satisfy ok (what they should show).
func waitRelayRows(t *testing.T, ctx context.Context, database *db.DB, what string, ok func([]relayRow) bool) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var relays struct {
			Queue map[string][]relayRow `json:"queue"`
		}
		if found, err := database.Setting(ctx, "assistant.relay", &relays); err == nil && (found || ok(nil)) && ok(relays.Queue["main-sess"]) {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the relay queue never showed %s", what)
		}
	}
}

// queuedOnNode: the node answered the outcome as queued, and the row waits for its line.
func queuedOnNode(rows []relayRow) bool { return len(rows) == 1 && rows[0].DeliveryQueued }

func sessionsOf(status string) assistant.DeviceSessions {
	return assistant.DeviceSessions{MachineID: "server", Sessions: []proto.Session{
		{SessionID: "main-sess", Assistant: true, Cwd: "/home/owner/.persona/assistant", PermissionMode: "default", Status: status},
		{SessionID: "lead-sess", Assistant: true, Cwd: "/home/owner/.persona/assistant", PermissionMode: "default", Status: proto.StatusIdle},
	}}
}

// R4-MF-1: the manager restarts while the node still holds the outcome in its queue. The new manager rebuilds the
// outcome's mark from the relay queue's row, so the turn the outcome runs in is tainted: neither the turn it waited
// behind, still running, nor its own may write outward without the owner.
func TestQueuedRelayMarkSurvivesAManagerRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	svc, hub, r, database := relayService(t, relayAnswers{queued: true})
	deliverFeedOutcome(t, ctx, svc, hub, r)
	waitRelayRows(t, ctx, database, "the outcome queued on the node", queuedOnNode)

	hub2 := newAutonomyTestHub(assistant.Device{ID: "server", Name: "Server", Home: "/home/owner", Online: true, Reachable: true})
	svc2 := assistant.New(assistant.Options{
		ID: "assistant", Hub: &relayHub{autonomyTestHub: hub2, sent: make(chan string, 16), queued: true},
		Devices: &autonomyTestDevices{hub: hub2}, Store: func() assistant.Store { return database }, Modules: []modapi.Module{},
		Logf: func(string, ...any) {},
	})
	svc2.SessionsChanged(ctx, sessionsOf(proto.StatusWorking)) // the new manager's first list: the queue loads
	if !askOutward(t, ctx, svc2, hub2, "main-sess", "ix_restart_running") {
		t.Fatal("after the restart, the turn running ahead of the queued outcome wrote outward without the owner")
	}
	svc2.TurnEnded(ctx, mainRef)
	svc2.TurnStarted(ctx, mainRef) // the outcome's own turn
	if !askOutward(t, ctx, svc2, hub2, "main-sess", "ix_restart_own") {
		t.Fatal("the queued outcome's mark was lost with the restart: its turn wrote outward without the owner")
	}
}

// R4-MF-2: the owner speaks while the outcome waits in the node's queue, from their app or as a session.user_spoke for
// the turn running then. The outcome still runs in a turn of its own, after that turn, and that turn is tainted.
func TestOwnerSpeakingLeavesTheQueuedRelayMark(t *testing.T) {
	for _, spoke := range []string{"owner message", "late user_spoke"} {
		t.Run(spoke, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			svc, hub, r, database := relayService(t, relayAnswers{queued: true})
			deliverFeedOutcome(t, ctx, svc, hub, r)
			waitRelayRows(t, ctx, database, "the outcome queued on the node", queuedOnNode)
			if spoke == "owner message" {
				if _, err := svc.SendParams(ctx, assistant.SendParams{MachineID: "server", SessionID: "main-sess", Human: true,
					Params: map[string]any{"client_msg_id": "owner-while-queued", "text": "Also summarize my day"}}); err != nil {
					t.Fatalf("SendParams: %v", err)
				}
			} else {
				svc.UserSpoke(ctx, mainRef)
			}
			svc.TurnEnded(ctx, mainRef) // the turn the outcome waited behind
			svc.TurnStarted(ctx, mainRef)
			if !askOutward(t, ctx, svc, hub, "main-sess", "ix_after_owner") {
				t.Fatal("the owner's words ended the queued outcome's mark: its turn wrote outward without the owner")
			}
		})
	}
}

// R4-MF-3: the outcome waited in the manager's queue while the conversation was busy; sent once the list showed it
// idle, the node answered it as queued behind a turn the list had not shown, and its line showed at once as still
// queued. That line is not the outcome's turn: the running turn's end leaves the mark for the turn after it.
func TestQueuedRelayLineSeenBeforeItsTurnKeepsTheMark(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	svc, hub, r, database := relayService(t, relayAnswers{queued: true, queuedLine: true})
	busy := func(status string) {
		hub.mu.Lock()
		for i := range hub.sessions["server"] {
			hub.sessions["server"][i].Status = status
		}
		hub.mu.Unlock()
		svc.SessionsChanged(ctx, sessionsOf(status))
	}
	busy(proto.StatusWorking)
	deliverFeedOutcome(t, ctx, svc, hub, r, func() {
		waitRelayRows(t, ctx, database, "the outcome kept by the manager", func(rows []relayRow) bool { return len(rows) == 1 })
		busy(proto.StatusIdle) // the list shows it idle: the outcome goes out
	})
	waitRelayRows(t, ctx, database, "the outcome found in the transcript and retired", func(rows []relayRow) bool { return len(rows) == 0 })
	svc.TurnEnded(ctx, mainRef)
	svc.TurnStarted(ctx, mainRef)
	if !askOutward(t, ctx, svc, hub, "main-sess", "ix_after_queued_line") {
		t.Fatal("the outcome's queued line gave its mark to the turn running then: its own turn wrote outward without the owner")
	}
}

// R4-MF-4: two messages carrying quoted third-party content with no client_msg_id each taint their own turn; the
// second does not fold into the first's mark, and neither is marked twice.
func TestIdlessQuotedMessagesEachTaintTheirOwnTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	svc, hub, _, _ := relayService(t, relayAnswers{})
	for _, quote := range []string{"first stranger post", "second stranger post"} {
		if _, err := svc.SendParams(ctx, assistant.SendParams{MachineID: "server", SessionID: "main-sess",
			Params: map[string]any{"text": prompts.RenderUntrustedQuotedContent(quote)}}); err != nil {
			t.Fatalf("SendParams: %v", err)
		}
	}
	svc.TurnStarted(ctx, mainRef)
	svc.TurnEnded(ctx, mainRef)
	svc.TurnStarted(ctx, mainRef)
	if !askOutward(t, ctx, svc, hub, "main-sess", "ix_second_idless") {
		t.Fatal("the second id-less quoted message's turn wrote outward without the owner")
	}
	svc.TurnEnded(ctx, mainRef)
	svc.TurnStarted(ctx, mainRef)
	if askOutward(t, ctx, svc, hub, "main-sess", "ix_third_turn") {
		t.Fatal("a turn after both messages' turns asked the owner: a message was marked twice")
	}
}

// R4-MF-5: a mark ends with the turn of its message. After the queued outcome's own turn ended, an unrelated turn
// writes outward as the owner set it (no card), and an outcome whose send was lost in doubt and never lands leaves no
// taint three turns later: the owner gets no more cards than without the taint engine.
func TestNoTaintLeftAfterTheRelayTurn(t *testing.T) {
	t.Run("queued outcome after its turn", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		svc, hub, r, database := relayService(t, relayAnswers{queued: true})
		deliverFeedOutcome(t, ctx, svc, hub, r)
		waitRelayRows(t, ctx, database, "the outcome queued on the node", queuedOnNode)
		svc.TurnStarted(ctx, mainRef) // the turn it waited behind
		svc.TurnEnded(ctx, mainRef)
		svc.TurnStarted(ctx, mainRef) // its own
		svc.TurnEnded(ctx, mainRef)
		svc.TurnStarted(ctx, mainRef) // an unrelated one
		if askOutward(t, ctx, svc, hub, "main-sess", "ix_unrelated_turn") {
			t.Fatal("an unrelated turn after the queued outcome's own asked the owner")
		}
	})
	t.Run("in doubt, never lands", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		svc, hub, r, database := relayService(t, relayAnswers{fail: context.DeadlineExceeded})
		deliverFeedOutcome(t, ctx, svc, hub, r)
		waitRelayRows(t, ctx, database, "the outcome kept in doubt", func(rows []relayRow) bool { return len(rows) == 1 })
		for range 3 {
			svc.TurnStarted(ctx, mainRef)
			svc.TurnEnded(ctx, mainRef)
		}
		svc.TurnStarted(ctx, mainRef)
		if askOutward(t, ctx, svc, hub, "main-sess", "ix_after_lost_send") {
			t.Fatal("an outcome lost in doubt kept the conversation asking the owner three turns later")
		}
	})
}
