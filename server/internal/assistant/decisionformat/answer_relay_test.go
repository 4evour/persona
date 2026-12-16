package decisionformat

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
)

func TestRoutesToSupervisorOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		whyOwner      string
		grantsExecute bool
		want          bool
	}{
		{"acceptance without grants_execute", "acceptance", false, true},
		{"acceptance with grants_execute", "acceptance", true, false},
		{"priority without grants_execute", "priority", false, false},
		{"irreversible without grants_execute", "irreversible", false, false},
		{"visible_to_others without grants_execute", "visible_to_others", false, false},
		{"only_owner_knows without grants_execute", "only_owner_knows", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RoutesToSupervisorOnly(tc.whyOwner, tc.grantsExecute); got != tc.want {
				t.Fatalf("RoutesToSupervisorOnly(%q, %v) = %v, want %v", tc.whyOwner, tc.grantsExecute, got, tc.want)
			}
		})
	}
}

func TestAnswerRelayIncludesCardContextLeadsToAndBoundary(t *testing.T) {
	const (
		question = "Approve staging rollout and close the task?"
		choice   = "Approve and close"
		leadsTo  = "Marks the staging verification approved for closeout"
	)
	forbiddenBare := map[i18n.Lang]string{
		i18n.En:     "Go on with it.",
		i18n.ZhHans: "照这个接着做。",
		i18n.Ja:     "このとおり進めてください。",
	}
	nonGrantMarker := map[i18n.Lang]string{
		i18n.En:     "does not authorize new external write operations",
		i18n.ZhHans: "不授权新的外部写操作",
		i18n.Ja:     "新しい外部書き込み操作を許可するものではありません",
	}
	grantMarker := map[i18n.Lang]string{
		i18n.En:     "grants execution authorization",
		i18n.ZhHans: "授权执行",
		i18n.Ja:     "実行のみを許可します",
	}

	for _, lang := range i18n.Langs {
		for _, kind := range []string{AnswerRelayRecommended, AnswerRelayChosen, AnswerRelayDefault, AnswerRelayReply} {
			t.Run(string(lang)+"_"+kind+"_non_granting", func(t *testing.T) {
				got := AnswerRelay(lang, kind, question, "", choice, leadsTo, false)
				if !strings.Contains(got, question) {
					t.Errorf("missing question %q in %q", question, got)
				}
				if !strings.Contains(got, choice) {
					t.Errorf("missing choice %q in %q", choice, got)
				}
				if kind != AnswerRelayReply && !strings.Contains(got, leadsTo) {
					t.Errorf("missing leads_to %q in %q", leadsTo, got)
				}
				if !strings.Contains(got, nonGrantMarker[lang]) {
					t.Errorf("missing non-granting boundary %q in %q", nonGrantMarker[lang], got)
				}
				if strings.Contains(got, forbiddenBare[lang]) {
					t.Errorf("bare misleading instruction %q still present in %q", forbiddenBare[lang], got)
				}
			})
		}

		for _, kind := range []string{AnswerRelayRecommended, AnswerRelayChosen} {
			t.Run(string(lang)+"_"+kind+"_grants_execute", func(t *testing.T) {
				const grantChoice, grantLeads = "Apply writable fix", "Applies the change on the target server"
				got := AnswerRelay(lang, kind, question, "", grantChoice, grantLeads, true)
				if !strings.Contains(got, question) || !strings.Contains(got, grantChoice) || !strings.Contains(got, grantLeads) {
					t.Errorf("missing card context in %q", got)
				}
				if !strings.Contains(got, grantMarker[lang]) {
					t.Errorf("missing execution grant wording %q in %q", grantMarker[lang], got)
				}
			})
		}

		// Automatic default and free-text replies must never emit execution-grant wording even if grantsExecute is true.
		for _, kind := range []string{AnswerRelayDefault, AnswerRelayReply} {
			t.Run(string(lang)+"_"+kind+"_never_grants_execute", func(t *testing.T) {
				got := AnswerRelay(lang, kind, question, "", "Apply writable fix", "Applies the change", true)
				if !strings.Contains(got, nonGrantMarker[lang]) {
					t.Errorf("expected non-granting boundary in %q", got)
				}
				if strings.Contains(got, grantMarker[lang]) {
					t.Errorf("unexpected execution grant wording in %q", got)
				}
			})
		}
	}
}

func TestAcceptanceSupervisorDetailAndRecordReason(t *testing.T) {
	const (
		question = "Accept the verified staging delivery?"
		choice   = "Approve and close"
		leadsTo  = "Records owner acceptance for closeout"
	)
	for _, lang := range i18n.Langs {
		detail := AcceptanceSupervisorDetail(lang, AnswerRelayRecommended, question, "", choice, leadsTo)
		if !strings.Contains(detail, question) || !strings.Contains(detail, choice) || !strings.Contains(detail, leadsTo) {
			t.Errorf("%s supervisor detail missing card context: %q", lang, detail)
		}
		defDetail := AcceptanceSupervisorDetail(lang, AnswerRelayDefault, question, "", choice, leadsTo)
		if !strings.Contains(defDetail, question) || !strings.Contains(defDetail, choice) || !strings.Contains(defDetail, leadsTo) {
			t.Errorf("%s default supervisor detail missing card context: %q", lang, defDetail)
		}
		nonGrant := RecordReason(lang, leadsTo, false)
		if !strings.Contains(nonGrant, leadsTo) {
			t.Errorf("%s record reason missing leads_to: %q", lang, nonGrant)
		}
		grant := RecordReason(lang, leadsTo, true)
		if !strings.Contains(grant, leadsTo) || grant == nonGrant {
			t.Errorf("%s grant record reason should differ from non-grant: grant=%q nonGrant=%q", lang, grant, nonGrant)
		}
	}
}
