package decisionformat

import (
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/textfmt"
)

const (
	AnswerRelayRecommended = "recommended"
	AnswerRelayChosen      = "chosen"
	AnswerRelayDefault     = "default"
	AnswerRelayReply       = "reply"

	answerRelayQuestionMaxRunes = 300
)

// RoutesToSupervisorOnly reports whether answering a decision card should be
// recorded for the supervisor instead of waking the task's worker Agent.
// Acceptance/closeout cards (why_owner=acceptance) whose chosen option does not
// grant execution authorization are confirmation records for the supervisor,
// not new instructions for a stopped or compacted worker Agent.
func RoutesToSupervisorOnly(whyOwner string, grantsExecute bool) bool {
	return whyOwner == "acceptance" && !grantsExecute
}

// CardQuestion resolves a concise single-line question/headline for a decision
// card answer, falling back to the generic decision title when both are empty.
func CardQuestion(l i18n.Lang, headline, reason string) string {
	q := strings.TrimSpace(FullQuestion(reason, headline, ""))
	if q == "" {
		return i18n.T(l, "assistant-reports.verdict_decide")
	}
	return ClipWordSafe(textfmt.OneLine(q), answerRelayQuestionMaxRunes)
}

// AnswerRelay formats the full cataloged message relayed to a task's Agent for
// an answered decision card, preserving the card question, chosen option,
// option leads_to consequence, and explicit authorization boundary.
func AnswerRelay(l i18n.Lang, kind, headline, reason, choice, leadsTo string, grantsExecute bool) string {
	question := CardQuestion(l, headline, reason)
	choice = strings.TrimSpace(choice)
	leadsTo = strings.TrimSpace(leadsTo)
	grants := grantsExecute && kind != AnswerRelayDefault && kind != AnswerRelayReply

	switch kind {
	case AnswerRelayReply:
		return i18n.T(l, "assistant-reports.verdict_decided_to_agent", i18n.Args{
			"question": question,
			"decision": choice,
		})
	case AnswerRelayDefault:
		if leadsTo != "" {
			return i18n.T(l, "assistant-reports.verdict_default_leads_to_agent", i18n.Args{
				"question": question,
				"option":   choice,
				"leads_to": leadsTo,
			})
		}
		return i18n.T(l, "assistant-reports.verdict_default_to_agent", i18n.Args{
			"question": question,
			"option":   choice,
		})
	case AnswerRelayChosen:
		if grants {
			if leadsTo != "" {
				return i18n.T(l, "assistant-reports.decision_chosen_execute_to_agent", i18n.Args{
					"question": question,
					"option":   choice,
					"leads_to": leadsTo,
				})
			}
			return i18n.T(l, "assistant-reports.decision_chosen_execute_noleads_to_agent", i18n.Args{
				"question": question,
				"option":   choice,
			})
		}
		if leadsTo != "" {
			return i18n.T(l, "assistant-reports.decision_chosen_to_agent", i18n.Args{
				"question": question,
				"option":   choice,
				"leads_to": leadsTo,
			})
		}
		return i18n.T(l, "assistant-reports.decision_chosen_noleads_to_agent", i18n.Args{
			"question": question,
			"option":   choice,
		})
	default:
		if grants {
			if leadsTo != "" {
				return i18n.T(l, "assistant-reports.verdict_take_execute_to_agent", i18n.Args{
					"question": question,
					"option":   choice,
					"leads_to": leadsTo,
				})
			}
			return i18n.T(l, "assistant-reports.verdict_take_execute_noleads_to_agent", i18n.Args{
				"question": question,
				"option":   choice,
			})
		}
		if leadsTo != "" {
			return i18n.T(l, "assistant-reports.verdict_take_leads_to_agent", i18n.Args{
				"question": question,
				"option":   choice,
				"leads_to": leadsTo,
			})
		}
		return i18n.T(l, "assistant-reports.verdict_take_to_agent", i18n.Args{
			"question": question,
			"option":   choice,
		})
	}
}

// AcceptanceSupervisorDetail formats the supervisor signal detail for an
// acceptance card recorded for the supervisor without waking the worker Agent.
func AcceptanceSupervisorDetail(l i18n.Lang, kind, headline, reason, choice, leadsTo string) string {
	question := CardQuestion(l, headline, reason)
	choice = ClipWordSafe(textfmt.OneLine(choice), 120)
	leadsTo = ClipWordSafe(textfmt.OneLine(leadsTo), 240)
	if kind == AnswerRelayDefault {
		if leadsTo != "" {
			return i18n.T(l, "assistant-reports.acceptance_default_to_supervisor", i18n.Args{
				"question": question,
				"option":   choice,
				"leads_to": leadsTo,
			})
		}
		return i18n.T(l, "assistant-reports.acceptance_default_noleads_to_supervisor", i18n.Args{
			"question": question,
			"option":   choice,
		})
	}
	if leadsTo != "" {
		return i18n.T(l, "assistant-reports.acceptance_decided_to_supervisor", i18n.Args{
			"question": question,
			"option":   choice,
			"leads_to": leadsTo,
		})
	}
	return i18n.T(l, "assistant-reports.acceptance_decided_noleads_to_supervisor", i18n.Args{
		"question": question,
		"option":   choice,
	})
}

// RecordReason formats the supervisor-facing TodoDecisionRow.Reason carrying
// the chosen option's leads_to consequence and explicit authorization boundary.
func RecordReason(l i18n.Lang, leadsTo string, grantsExecute bool) string {
	leads := ClipWordSafe(textfmt.OneLine(leadsTo), 300)
	if grantsExecute {
		if leads != "" {
			return i18n.T(l, "assistant-reports.decision_record_reason_execute", i18n.Args{"leads_to": leads})
		}
		return i18n.T(l, "assistant-reports.decision_record_reason_execute_noleads")
	}
	if leads != "" {
		return i18n.T(l, "assistant-reports.decision_record_reason_boundary", i18n.Args{"leads_to": leads})
	}
	return i18n.T(l, "assistant-reports.decision_record_reason_boundary_noleads")
}

// AppendRecordReason preserves an existing provenance reason (such as a chat
// quote or deadline note) and uses RecordReason when none is set.
func AppendRecordReason(l i18n.Lang, existing, leadsTo string, grantsExecute bool) string {
	existing = strings.TrimSpace(existing)
	if existing == "" {
		return RecordReason(l, leadsTo, grantsExecute)
	}
	return existing
}
