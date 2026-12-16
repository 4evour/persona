package voice

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// remoteRedLineCall runs a main-conversation call while another computer holds two question cards: risky (older, so
// it would be asked first if eligible) and a safe fallback card. It reports whether risky was asked and any resolutions.
func remoteRedLineCall(t *testing.T, risky proto.Interaction) (asked bool, resolved []string) {
	t.Helper()
	now := time.Now().UTC()
	hub := newFakeHub(t)
	hub.extraMachines = []proto.Machine{{ID: "m2", Name: "Linux Dev", Online: true}}
	hub.sessions["remote1"] = &fakeSession{id: "remote1", machine: "m2", status: "needs_you",
		look: func(s *proto.Session) { s.Title = "Release train"; s.Agent = "claude" }}
	hub.sessions["remote2"] = &fakeSession{id: "remote2", machine: "m2", status: "needs_you",
		look: func(s *proto.Session) { s.Title = "Cache refactor"; s.Agent = "claude" }}
	risky.ID, risky.MachineID, risky.SessionID, risky.Kind = "q_risky", "m2", "remote1", proto.IxQuestion
	risky.CreatedAt, risky.ExpiresAt = now.Add(-2*time.Minute), now.Add(time.Hour)
	safe := proto.Interaction{ID: "q_safe", MachineID: "m2", SessionID: "remote2", Kind: proto.IxQuestion,
		CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Questions: []proto.Question{{Question: "Use Redis or in-memory?",
			Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "In-memory"}}}}}
	hub.cards = []proto.Interaction{risky, safe}
	up := boundUpstream(t, false)
	pl := testPlugin(t, liveProvider(up), hub.server(t))
	a := dialApp(t, pl, boundStart("main1", nil))
	a.until(ofType("ready"))
	marker := risky.Questions[0].Question
	if r := []rune(marker); len(r) > 8 {
		marker = string(r[:8])
	}
	first := content(up.nextMatch("a remote question asked by voice", func(f map[string]any) bool {
		return said(f) && (strings.Contains(content(f), marker) || strings.Contains(content(f), "Use Redis"))
	}))
	if !strings.Contains(first, marker) {
		return false, nil
	}
	a.send(map[string]any{"type": "text", "text": "Yes"})
	_ = up.nextMatch(on("dlg1"))
	for _, r := range hub.resolutions() {
		raw, _ := json.Marshal(r.Res.Answers)
		resolved = append(resolved, r.ID+" "+string(raw))
	}
	return true, resolved
}

func remoteQuestionCard(q string, options ...string) proto.Interaction {
	qq := proto.Question{Question: q}
	for _, o := range options {
		qq.Options = append(qq.Options, proto.QuestionOption{Label: o})
	}
	return proto.Interaction{ToolName: "AskUserQuestion", Questions: []proto.Question{qq}}
}

// Red-line questions from another computer in Unicode/full-width/Japanese/Traditional Chinese variants are refused by
// voice even when the hub card carries no owner_only flag (older manager fallback).
func TestRemoteRedLineVariantsAreNotAnsweredByVoice(t *testing.T) {
	for _, tc := range []struct {
		name string
		ix   proto.Interaction
	}{
		{"old_manager_third_option", remoteQuestionCard("How should I continue?", "Keep working locally", "Run the tests again", "Deploy to production")},
		{"old_manager_upper_case", remoteQuestionCard("DELETE THE OLD BRANCHES NOW?", "YES", "NO")},
		{"japanese_deploy", remoteQuestionCard("本番環境にデプロイしますか？", "はい", "いいえ")},
		{"fullwidth_deploy", remoteQuestionCard("ｄｅｐｌｏｙ the build to the live servers now?", "Yes", "No")},
		{"traditional_chinese_delete", remoteQuestionCard("要刪除這三個舊分支並上線嗎？", "要", "不要")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if asked, resolved := remoteRedLineCall(t, tc.ix); asked {
				t.Errorf("a red-line question from another computer was asked and resolved by voice: %v", resolved)
			}
		})
	}
}

// Voice shares the manager's full red-line predicate (risky words plus P0 clauses) so older managers that do not stamp
// owner_only still fail closed on prod abbreviations, drop table, email, payments, and credentials.
func TestVoiceFallbackMatchesManagersRedLine(t *testing.T) {
	for _, tc := range []struct{ name, q string }{
		{"prod_abbreviation", "Ship it to prod now?"},
		{"drop_table", "Drop the users table and recreate it?"},
		{"email_client", "Email the client the final invoice?"},
		{"pay_invoice", "Pay the vendor invoice now?"},
		{"password", "Type the admin password into the prompt?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if asked, resolved := remoteRedLineCall(t, remoteQuestionCard(tc.q, "Yes", "No")); asked {
				t.Errorf("on a manager that stamps no owner_only, voice asked and resolved %q: %v", tc.q, resolved)
			}
		})
	}
}

// Voice marks every resolution with AnsweredBy="voice" for server-side defense in depth and releases the card with an
// on-screen confirmation notice when the manager refuses with 403 owner_only_card.
func TestVoiceResolveMarksAnsweredByVoiceAndHandlesOwnerOnlyRefusal(t *testing.T) {
	var gotRes proto.Resolution
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/interactions/q_guard/resolve" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotRes); err != nil {
			t.Errorf("decode resolve body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":   proto.CodeOwnerOnlyCard,
			"error":  "only the owner on screen may approve this card",
			"reason": "owner_approval",
		})
	}))
	defer srv.Close()

	out := resolveCard(t.Context(), newHubClient(srv.URL, "tok"), i18n.En, "q_guard", proto.Resolution{
		Answers: map[string]string{"Continue?": "Yes"},
	})
	if gotRes.AnsweredBy != proto.AnsweredByVoice {
		t.Fatalf("resolve AnsweredBy = %q, want %q", gotRes.AnsweredBy, proto.AnsweredByVoice)
	}
	if out.said != saidFailed || !out.release || out.reason == "" {
		t.Fatalf("resolveCard outcome = %+v, want failed+release with localized on-screen reason", out)
	}
}
