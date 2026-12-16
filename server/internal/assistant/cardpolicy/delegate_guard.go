package cardpolicy

import (
	"encoding/json"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/cardredline"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// DelegateHardBlock reports whether any field on ix triggers a P0 delegation red line.
func DelegateHardBlock(ix proto.Interaction) bool { return cardredline.HardBlock(ix) }

// DelegateRedLine reports whether any text triggers a P0 delegation red line.
func DelegateRedLine(texts ...string) bool { return cardredline.RedLine(texts...) }

// DelegateBlockedInteraction enforces hard P0 exclusions before any delegation attempt:
// web_publish confirmation cards, IxPermission/IxPlan/IxScreen, structured forms (Fields),
// secrets/private/outward/owner proposals, irreversible/visible_to_others, owner_action,
// send-as-user, and credential prompts.
func DelegateBlockedInteraction(ix proto.Interaction) bool {
	if ix.ToolName == assistantwire.ArtifactToolName {
		return true
	}
	if ix.Kind != proto.IxQuestion || len(ix.Questions) == 0 || len(ix.Fields) > 0 {
		return true
	}
	if ix.Secret || ix.Private || ix.OutwardWrite || ix.OwnerProposal || ix.Elicitation != nil {
		return true
	}
	if ix.Reversible != nil && !*ix.Reversible {
		return true
	}
	if ix.DecisionClass != "" && ix.DecisionClass != proto.DecisionDirection {
		return true
	}
	if ix.ToolName == "ask_user" {
		if len(ix.ToolInput) == 0 {
			return true
		}
		var rights struct {
			DecisionScope string `json:"decision_scope"`
			WhyOwner      string `json:"why_owner"`
			OwnerAction   string `json:"owner_action"`
			Reversible    *bool  `json:"reversible"`
		}
		if json.Unmarshal(ix.ToolInput, &rights) != nil {
			return true
		}
		if rights.OwnerAction != "" || (rights.Reversible != nil && !*rights.Reversible) {
			return true
		}
		switch rights.DecisionScope {
		case "internal":
			if rights.WhyOwner != "" {
				return true
			}
		case "", "owner":
			if rights.WhyOwner != "priority" && rights.WhyOwner != "acceptance" {
				return true
			}
		default:
			return true
		}
		if src := QuestionOwnerSource(ix); src == "secret_form" || src == "plan_money" {
			return true
		}
	}
	return DelegateHardBlock(ix)
}

// OptionDescriptionUnsafe reports whether an option description hides a compound, risky, or P0 action.
func OptionDescriptionUnsafe(desc string, isRisky func(...string) bool) bool {
	return cardredline.OptionDescriptionUnsafe(desc, isRisky)
}

// HoldsOff reports whether label is a short, single-clause deferral ("Don't merge yet", "先不合并", "Not now").
func HoldsOff(label string, isRisky func(...string) bool) bool {
	return cardredline.HoldsOff(label, isRisky)
}

// PicksRisky reports whether any picked option, its description/action, or the question/summary it affirms
// hits a risky step or P0 red line. Pure standalone hold-offs without risky descriptions or option actions pass.
func PicksRisky(ix proto.Interaction, answers map[string]string, isRisky func(...string) bool) bool {
	return cardredline.PicksRisky(ix, answers, isRisky)
}

// HasRiskyOption reports whether answering ix with any listed option (or a plain yes on a free-text question)
// triggers PicksRisky, so outgoing cards carrying a red-line choice are stamped owner-only.
func HasRiskyOption(ix proto.Interaction, isRisky func(...string) bool) bool {
	return cardredline.HasRiskyOption(ix, isRisky)
}

// AnswerLine formats selected answers in question order, joined by sep: the owner's answer separator, as the caller
// words it in their language (assistant-answered.answer_sep).
func AnswerLine(ix proto.Interaction, answers map[string]string, sep string, clipFn func(string, int) string) string {
	var parts []string
	for _, q := range ix.Questions {
		if a := answers[q.Question]; a != "" {
			parts = append(parts, a)
		}
	}
	joined := strings.Join(parts, sep)
	if clipFn != nil {
		return clipFn(joined, 120)
	}
	return joined
}

// DelegateQuestions maps proto interaction questions into prompt delegate questions.
func DelegateQuestions(qs []proto.Question) []prompts.DelegateQuestion {
	out := make([]prompts.DelegateQuestion, 0, len(qs))
	for _, q := range qs {
		dq := prompts.DelegateQuestion{Question: q.Question, MultiSelect: q.MultiSelect}
		for _, o := range q.Options {
			dq.Options = append(dq.Options, prompts.DelegateOption{Label: o.Label, Description: o.Description})
		}
		out = append(out, dq)
	}
	return out
}

// RecentTurnsSummary extracts the last 3 user asks (clipped) and the latest assistant text reply from items.
func RecentTurnsSummary(items []proto.Item, clipMiddle func(string, int) string) (asks []string, reply string) {
	for _, it := range items {
		if it.Kind != proto.KindText || strings.TrimSpace(it.Text) == "" {
			continue
		}
		switch it.Role {
		case "user":
			asks = append(asks, clipMiddle(strings.TrimSpace(it.Text), 400))
		case "assistant":
			reply = it.Text
		}
	}
	if len(asks) > 3 {
		asks = asks[len(asks)-3:]
	}
	return asks, clipMiddle(strings.TrimSpace(reply), 1200)
}
