package cardpolicy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestDelegateBlockedInteractionWebPublishAndP0Allowlists(t *testing.T) {
	baseAsk := func(q string) proto.Interaction {
		return proto.Interaction{
			ID: "ix_p0", MachineID: "box", SessionID: "ag-1", Kind: proto.IxQuestion,
			ToolName: "ask_user", ToolInput: json.RawMessage(`{"why_owner":"priority"}`),
			Questions: []proto.Question{{
				Question: q,
				Options:  []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}},
			}},
		}
	}

	// web_publish confirmation cards are ALWAYS blocked from agent.delegate, regardless of flags/copy.
	webPub := proto.Interaction{
		ID: "ix_web_pub", MachineID: "box", SessionID: "ag-1", Kind: proto.IxQuestion,
		ToolName: assistantwire.ArtifactToolName,
		Questions: []proto.Question{{
			Question: "Review and publish page?",
			Options:  []proto.QuestionOption{{Label: "Publish"}, {Label: "Don't publish"}},
		}},
	}
	if !DelegateBlockedInteraction(webPub) {
		t.Fatal("web_publish confirmation card MUST be hard-blocked from agent.delegate")
	}

	// public-read page state write/delete confirmation cards are ALSO hard-blocked (both by ToolName and OutwardWrite).
	stateWrite := proto.Interaction{
		ID: "artstate_1", MachineID: "box", SessionID: "ag-1", Kind: proto.IxQuestion,
		ToolName:     assistantwire.ArtifactToolName,
		ToolInput:    json.RawMessage(`{"kind":"state_write","pending_id":"st_1","artifact_id":"art_1","op":"set","scope":"public-read","key":"status"}`),
		OutwardWrite: true,
		Questions: []proto.Question{{
			Header:   "Update public page data",
			Question: "Confirm updating public data?",
			Options:  []proto.QuestionOption{{Label: "Update public data"}, {Label: "Don't change"}},
		}},
	}
	if !DelegateBlockedInteraction(stateWrite) {
		t.Fatal("public-read state write confirmation card MUST be hard-blocked from agent.delegate")
	}
	// Even without web_publish ToolName, OutwardWrite alone hard-blocks delegation.
	stateWriteOtherTool := stateWrite
	stateWriteOtherTool.ToolName = "other_tool"
	if !DelegateBlockedInteraction(stateWriteOtherTool) {
		t.Fatal("OutwardWrite confirmation card MUST be hard-blocked from agent.delegate")
	}

	// Fail-closed allowlists for DecisionClass and ask_user metadata.
	for _, tc := range []struct {
		name string
		ix   proto.Interaction
	}{
		{"empty ask_user ToolInput", func() proto.Interaction { ix := baseAsk("Which shard?"); ix.ToolInput = nil; return ix }()},
		{"empty JSON object ToolInput", func() proto.Interaction {
			ix := baseAsk("Which shard?")
			ix.ToolInput = json.RawMessage(`{}`)
			return ix
		}()},
		{"unknown why_owner", func() proto.Interaction {
			ix := baseAsk("Which shard?")
			ix.ToolInput = json.RawMessage(`{"why_owner":"future_sensitive"}`)
			return ix
		}()},
		{"unknown decision_scope", func() proto.Interaction {
			ix := baseAsk("Which shard?")
			ix.ToolInput = json.RawMessage(`{"decision_scope":"external"}`)
			return ix
		}()},
		{"internal scope with why_owner", func() proto.Interaction {
			ix := baseAsk("Which shard?")
			ix.ToolInput = json.RawMessage(`{"decision_scope":"internal","why_owner":"priority"}`)
			return ix
		}()},
		{"unknown DecisionClass", func() proto.Interaction {
			ix := baseAsk("Which shard?")
			ix.DecisionClass = proto.DecisionClass("future_class")
			return ix
		}()},
	} {
		if !DelegateBlockedInteraction(tc.ix) {
			t.Errorf("%s must be hard-blocked fail-closed", tc.name)
		}
	}

	// Routine git checkout question must not be over-blocked by payment checkout guard.
	gitQ := proto.Interaction{
		ID: "ix_git_checkout", MachineID: "box", SessionID: "ag-1", Kind: proto.IxQuestion,
		ToolName: "ask_user", ToolInput: json.RawMessage(`{"decision_scope":"internal"}`),
		Questions: []proto.Question{{
			Question: "Which branch should git checkout switch to?",
			Options:  []proto.QuestionOption{{Label: "feat/a"}, {Label: "feat/b"}},
		}},
	}
	if DelegateBlockedInteraction(gitQ) {
		t.Fatal("routine git checkout question must not be hard-blocked")
	}
}

// The picks a red line leaves to the owner are recommended in one line, in question order, joined by the separator the
// caller gives: the hub's answer separator in the owner's language, never a fixed full-width one (#25351).
func TestAnswerLineJoinsPicksWithTheOwnersSeparator(t *testing.T) {
	ix := proto.Interaction{Questions: []proto.Question{{Question: "Deploy now?"}, {Question: "Roll back?"}, {Question: "Skipped?"}}}
	answers := map[string]string{"Roll back?": "Roll back", "Deploy now?": "Deploy"}
	for lang, want := range map[i18n.Lang]string{i18n.En: "Deploy; Roll back", i18n.ZhHans: "Deploy\uff1bRoll back", i18n.Ja: "Deploy\uff1bRoll back"} {
		if got := AnswerLine(ix, answers, i18n.T(lang, "assistant-answered.answer_sep"), nil); got != want {
			t.Errorf("%s: %q, want %q", lang, got, want)
		}
	}
	clip := func(s string, n int) string { return strings.ToUpper(s[:min(len(s), n)]) }
	if got := AnswerLine(ix, answers, " / ", clip); got != "DEPLOY / ROLL BACK" {
		t.Errorf("clipped: %q", got)
	}
}
