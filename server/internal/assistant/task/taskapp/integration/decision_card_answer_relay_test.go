package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/db"
)

func TestDecisionCardAnswerRelayIncludesContextAndAuthorizationBoundary(t *testing.T) {
	const (
		cardQuestion = "Should we roll out the metrics flag to 10% first?"
		recLabel     = "Roll out to 10% first"
		recLeadsTo   = "Enables metrics flag for 10% of read traffic only"
		altLabel     = "Keep flag disabled"
		altLeadsTo   = "Leaves all environments unchanged"
	)

	t.Run("recommended non-granting option carries question, leads_to, and non-granting boundary", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, decisionSeed{
			whyOwner:  "priority",
			headline:  cardQuestion,
			reason:    cardQuestion,
			recommend: recLabel,
			options: []map[string]any{
				{"label": recLabel, "leads_to": recLeadsTo},
				{"label": altLabel, "leads_to": altLeadsTo},
			},
		})
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		agentSends := e.hub.sentTo("box", "agent01")
		if len(agentSends) != 1 {
			t.Fatalf("worker agent sends = %d (%q), want 1", len(agentSends), agentSends)
		}
		msg := agentSends[0]
		for _, want := range []string{cardQuestion, recLabel, recLeadsTo, "does not authorize new external write operations"} {
			if !strings.Contains(msg, want) {
				t.Errorf("agent relay missing %q:\n%s", want, msg)
			}
		}
		if strings.Contains(msg, "Go on with it.") {
			t.Errorf("agent relay still contains bare misleading instruction:\n%s", msg)
		}
		rows := e.decisions()
		if len(rows) != 1 {
			t.Fatalf("decisions = %+v, want 1", rows)
		}
		if !strings.Contains(rows[0].Reason, recLeadsTo) || !strings.Contains(rows[0].Reason, "does not authorize new external write operations") {
			t.Errorf("decision row Reason missing leads_to or boundary: %+v", rows[0])
		}
	})

	t.Run("non-recommended non-granting option carries question, leads_to, and non-granting boundary", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, decisionSeed{
			whyOwner:  "priority",
			headline:  cardQuestion,
			reason:    cardQuestion,
			recommend: recLabel,
			options: []map[string]any{
				{"label": recLabel, "leads_to": recLeadsTo},
				{"label": altLabel, "leads_to": altLeadsTo},
			},
		})
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID, "opt": altLabel}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		agentSends := e.hub.sentTo("box", "agent01")
		if len(agentSends) != 1 {
			t.Fatalf("worker agent sends = %d (%q), want 1", len(agentSends), agentSends)
		}
		msg := agentSends[0]
		for _, want := range []string{cardQuestion, altLabel, altLeadsTo, "does not authorize new external write operations"} {
			if !strings.Contains(msg, want) {
				t.Errorf("agent relay missing %q:\n%s", want, msg)
			}
		}
		if strings.Contains(msg, "Go on with it.") {
			t.Errorf("agent relay still contains bare misleading instruction:\n%s", msg)
		}
	})

	t.Run("verified grants_execute option states scoped execution authorization", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, decisionSeed{
			whyOwner:  "priority",
			headline:  "Authorize writable server rollout?",
			reason:    "Authorize writable server rollout?",
			recommend: grantWritableChoice,
		})
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		agentSends := e.hub.sentTo("box", "agent01")
		if len(agentSends) != 1 {
			t.Fatalf("worker agent sends = %d (%q), want 1", len(agentSends), agentSends)
		}
		msg := agentSends[0]
		for _, want := range []string{"Authorize writable server rollout?", grantWritableChoice, "Apply writable fix on server", "grants execution authorization"} {
			if !strings.Contains(msg, want) {
				t.Errorf("grants_execute agent relay missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("Feishu text reply carries card question and non-granting boundary", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, decisionSeed{
			whyOwner:  "priority",
			headline:  cardQuestion,
			reason:    cardQuestion,
			recommend: recLabel,
			options: []map[string]any{
				{"label": recLabel, "leads_to": recLeadsTo},
				{"label": altLabel, "leads_to": altLeadsTo},
			},
		})
		var ev botcard.MessageEvent
		ev.Sender.SenderID.OpenID = "ou_owner"
		ev.Sender.SenderType = "user"
		ev.Message.MessageID = "om_reply_free"
		ev.Message.ParentID = cardID
		ev.Message.RootID = cardID
		ev.Message.ChatID = "oc_p2p"
		ev.Message.ChatType = "p2p"
		ev.Message.MessageType = "text"
		ev.Message.Content = `{"text":"Keep flag disabled"}`
		raw, _ := json.Marshal(ev)
		if err := e.svc.FeishuMessage(t.Context(), assistant.FeishuMessage{Event: raw}); err != nil {
			t.Fatalf("FeishuMessage: %v", err)
		}
		waitUntil(t, "reply relay sent to worker", func() bool {
			return len(e.hub.sentTo("box", "agent01")) > 0
		})
		msg := e.hub.sentTo("box", "agent01")[0]
		for _, want := range []string{cardQuestion, altLabel, "does not authorize new external write operations"} {
			if !strings.Contains(msg, want) {
				t.Errorf("reply agent relay missing %q:\n%s", want, msg)
			}
		}
		if strings.Contains(msg, "Go on with it.") {
			t.Errorf("reply agent relay still contains bare misleading instruction:\n%s", msg)
		}
	})
}

func TestAcceptanceCardWithoutGrantsExecuteRoutesToSupervisorWithoutWakingAgent(t *testing.T) {
	const (
		cardQuestion = "Approve staging verification and close the release task?"
		approveLabel = "Approve and close"
		approveLeads = "Records owner acceptance so the supervisor can close out the task"
		reworkLabel  = "Request edits"
		reworkLeads  = "Sends the task back to the supervisor for follow-up"
	)

	acceptanceSeed := func() decisionSeed {
		return decisionSeed{
			whyOwner:  "acceptance",
			headline:  cardQuestion,
			reason:    cardQuestion,
			recommend: approveLabel,
			options: []map[string]any{
				{"label": approveLabel, "leads_to": approveLeads},
				{"label": reworkLabel, "leads_to": reworkLeads},
			},
		}
	}

	assertSupervisorOnly := func(t *testing.T, e *larkGrantEnv, wantChoice, wantLeads, wantSource string) {
		t.Helper()
		if got := e.hub.sentTo("box", "agent01"); len(got) != 0 {
			t.Fatalf("acceptance card answer woke worker agent: %q", got)
		}
		rows := e.decisions()
		if len(rows) != 1 {
			t.Fatalf("decisions = %+v, want 1", rows)
		}
		row := rows[0]
		if row.Choice != wantChoice || row.Question != cardQuestion || row.GrantsExecute || row.Source != wantSource {
			t.Fatalf("unexpected decision row: %+v", row)
		}
		if wantLeads != "" && !strings.Contains(row.Reason, wantLeads) {
			t.Errorf("decision row Reason missing leads_to %q: %+v", wantLeads, row)
		}
		if !strings.Contains(row.Reason, "does not authorize new external write operations") {
			t.Errorf("decision row Reason missing non-granting boundary: %+v", row)
		}
		waitUntil(t, "supervisor notified of acceptance decision", func() bool {
			return len(e.hub.sentTo("server", "m1")) > 0
		})
		sup := e.hub.sentTo("server", "m1")[0]
		for _, want := range []string{cardQuestion, wantChoice, "does not authorize new external write operations"} {
			if !strings.Contains(sup, want) {
				t.Errorf("supervisor notice missing %q:\n%s", want, sup)
			}
		}
		if wantLeads != "" && !strings.Contains(sup, wantLeads) {
			t.Errorf("supervisor notice missing leads_to %q:\n%s", wantLeads, sup)
		}
		if got := e.hub.sentTo("box", "agent01"); len(got) != 0 {
			t.Fatalf("worker agent was woken after supervisor signal: %q", got)
		}
	}

	t.Run("Feishu recommended button does not wake worker agent", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, acceptanceSeed())
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		assertSupervisorOnly(t, e, approveLabel, approveLeads, db.DecisionCard)
	})

	t.Run("Feishu non-recommended button does not wake worker agent", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, acceptanceSeed())
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID, "opt": reworkLabel}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		assertSupervisorOnly(t, e, reworkLabel, reworkLeads, db.DecisionCard)
	})

	t.Run("HTTP accept route returns delivered=none and does not wake worker agent", func(t *testing.T) {
		e, _, askedAt := newLarkGrantEnv(t, acceptanceSeed())
		body, _ := json.Marshal(map[string]string{"asked_at": askedAt})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/todos/"+e.todoID+"/accept", bytes.NewReader(body))
		req.Header.Set(assistant.RoleHeader, "full")
		req.Header.Set(w.PersonHeader, "1")
		rec := httptest.NewRecorder()
		e.svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /accept = %d %s", rec.Code, rec.Body.String())
		}
		var reply struct {
			OK        bool   `json:"ok"`
			Delivered string `json:"delivered"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || !reply.OK || reply.Delivered != "none" {
			t.Fatalf("unexpected /accept body: %s", rec.Body.String())
		}
		assertSupervisorOnly(t, e, approveLabel, approveLeads, db.DecisionCard)
	})

	t.Run("HTTP asks free-text reply to acceptance card does not wake worker agent", func(t *testing.T) {
		e, _, askedAt := newLarkGrantEnv(t, acceptanceSeed())
		body, _ := json.Marshal(map[string]string{"text": "Approved after manual check"})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/todos/"+e.todoID+"/asks/todo:decision@"+askedAt+"/answer", bytes.NewReader(body))
		req.Header.Set(assistant.RoleHeader, "full")
		req.Header.Set(w.PersonHeader, "1")
		rec := httptest.NewRecorder()
		e.svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /asks = %d %s", rec.Code, rec.Body.String())
		}
		var reply struct {
			Delivered string `json:"delivered"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || reply.Delivered != "none" {
			t.Fatalf("unexpected /asks body: %s", rec.Body.String())
		}
		assertSupervisorOnly(t, e, "Approved after manual check", "", db.DecisionManual)
	})

	t.Run("Feishu OK reply to acceptance card does not wake worker agent", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, acceptanceSeed())
		var ev botcard.MessageEvent
		ev.Sender.SenderID.OpenID = "ou_owner"
		ev.Sender.SenderType = "user"
		ev.Message.MessageID = "om_accept_ok"
		ev.Message.ParentID = cardID
		ev.Message.RootID = cardID
		ev.Message.ChatID = "oc_p2p"
		ev.Message.ChatType = "p2p"
		ev.Message.MessageType = "text"
		ev.Message.Content = `{"text":"OK"}`
		raw, _ := json.Marshal(ev)
		if err := e.svc.FeishuMessage(t.Context(), assistant.FeishuMessage{Event: raw}); err != nil {
			t.Fatalf("FeishuMessage: %v", err)
		}
		waitUntil(t, "acceptance OK reply recorded", func() bool {
			return len(e.decisions()) > 0
		})
		assertSupervisorOnly(t, e, approveLabel, approveLeads, db.DecisionManual)
	})

	t.Run("Feishu text option reply to acceptance card does not wake worker agent", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, acceptanceSeed())
		var ev botcard.MessageEvent
		ev.Sender.SenderID.OpenID = "ou_owner"
		ev.Sender.SenderType = "user"
		ev.Message.MessageID = "om_accept_opt"
		ev.Message.ParentID = cardID
		ev.Message.RootID = cardID
		ev.Message.ChatID = "oc_p2p"
		ev.Message.ChatType = "p2p"
		ev.Message.MessageType = "text"
		ev.Message.Content = `{"text":"Request edits"}`
		raw, _ := json.Marshal(ev)
		if err := e.svc.FeishuMessage(t.Context(), assistant.FeishuMessage{Event: raw}); err != nil {
			t.Fatalf("FeishuMessage: %v", err)
		}
		waitUntil(t, "acceptance reply recorded", func() bool {
			return len(e.decisions()) > 0
		})
		assertSupervisorOnly(t, e, reworkLabel, reworkLeads, db.DecisionManual)
	})

	t.Run("acceptance card option with verified grants_execute still relays to worker agent", func(t *testing.T) {
		e, cardID, _ := newLarkGrantEnv(t, decisionSeed{
			whyOwner:  "acceptance",
			headline:  "Approve and deploy hotfix to server?",
			reason:    "Approve and deploy hotfix to server?",
			recommend: grantWritableChoice,
			options: []map[string]any{
				{"label": grantWritableChoice, "leads_to": "Applies hotfix on server", "grants_execute": true},
				{"label": approveLabel, "leads_to": approveLeads},
			},
		})
		resp, err := e.pressFeishuCard(map[string]any{"a": "accept", "id": e.todoID}, "", cardID, true)
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
			t.Fatalf("pressFeishuCard = (%+v, %v), want success", resp, err)
		}
		agentSends := e.hub.sentTo("box", "agent01")
		if len(agentSends) != 1 {
			t.Fatalf("grants_execute acceptance option should wake worker agent, got %d sends", len(agentSends))
		}
		if !strings.Contains(agentSends[0], "grants execution authorization") {
			t.Errorf("missing execution grant wording:\n%s", agentSends[0])
		}
	})
}
