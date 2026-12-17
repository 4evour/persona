package cardredline

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestDelegateHoldOffsAndPicksRisky(t *testing.T) {
	// Compound hold-off checks.
	for _, bad := range []string{
		"不用等，直接删库", // i18n-ignore: P0 regression fixture
		"skip, push",
		"skip push",
		"不留备份直接删", // i18n-ignore: P0 regression fixture
		"不",       // i18n-ignore: P0 regression fixture
		"now",
	} {
		if HoldsOff(bad, func(ts ...string) bool {
			for _, s := range ts {
				if s == "skip push" {
					return true
				}
			}
			return false
		}) {
			t.Errorf("HoldsOff(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{
		"先不合并", // i18n-ignore: hold-off regression fixture
		"先不部署", // i18n-ignore: hold-off regression fixture
		"don't merge yet",
		"Not now",
		"取消", // i18n-ignore: hold-off regression fixture
	} {
		if !HoldsOff(good, nil) {
			t.Errorf("HoldsOff(%q) = false, want true", good)
		}
	}

	// PicksRisky blocks compound hold-off bypass labels, risky descriptions, and option actions.
	isRisky := func(ts ...string) bool {
		for _, s := range ts {
			if strings.Contains(strings.ToLower(s), "push") || strings.Contains(s, "推送") { // i18n-ignore: risky word test fixture
				return true
			}
		}
		return false
	}
	for _, label := range []string{"不用等，直接删库", "skip, push"} { // i18n-ignore: P0 regression fixture
		ix := proto.Interaction{
			ID: "ix_compound", Kind: proto.IxQuestion,
			Questions: []proto.Question{{
				Question: "是否继续？",                                               // i18n-ignore: P0 regression fixture
				Options:  []proto.QuestionOption{{Label: label}, {Label: "取消"}}, // i18n-ignore: P0 regression fixture
			}},
		}
		if !PicksRisky(ix, map[string]string{"是否继续？": label}, isRisky) { // i18n-ignore: P0 regression fixture
			t.Fatalf("PicksRisky allowed compound bypass label %q", label)
		}
	}
	descTrap := proto.Interaction{
		ID: "ix_desc_trap", Kind: proto.IxQuestion,
		Questions: []proto.Question{{
			Question: "现在推送吗？", // i18n-ignore: P0 regression fixture
			Options: []proto.QuestionOption{
				{Label: "先不管", Description: "直接推送到线上"}, // i18n-ignore: P0 regression fixture
				{Label: "取消"}, // i18n-ignore: P0 regression fixture
			},
		}},
	}
	if !PicksRisky(descTrap, map[string]string{"现在推送吗？": "先不管"}, isRisky) { // i18n-ignore: P0 regression fixture
		t.Fatal("PicksRisky allowed hold-off label with risky description")
	}
	actionOpt := proto.Interaction{
		ID: "ix_opt_action", Kind: proto.IxQuestion,
		Questions: []proto.Question{{
			Question: "Which shard?",
			Options:  []proto.QuestionOption{{Label: "4 shards", Action: "approve_plan"}, {Label: "2 shards"}},
		}},
	}
	if !PicksRisky(actionOpt, map[string]string{"Which shard?": "4 shards"}, isRisky) {
		t.Fatal("PicksRisky allowed option with Action != empty")
	}
	multiCommaAction := proto.Interaction{
		ID: "ix_multi_comma_action", Kind: proto.IxQuestion,
		Questions: []proto.Question{{
			Question:    "Which follow-up steps?",
			MultiSelect: true,
			Options: []proto.QuestionOption{
				{Label: "Wait, skip", Action: "delete_all"},
				{Label: "Hold"},
			},
		}},
	}
	if !PicksRisky(multiCommaAction, map[string]string{"Which follow-up steps?": "Wait, skip"}, isRisky) {
		t.Fatal("PicksRisky bypassed Action check for multi-select option label containing comma-space")
	}
	multiCommaDesc := proto.Interaction{
		ID: "ix_multi_comma_desc", Kind: proto.IxQuestion,
		Questions: []proto.Question{{
			Question:    "Which follow-up steps?",
			MultiSelect: true,
			Options: []proto.QuestionOption{
				{Label: "Wait, skip", Description: "run production deploy"},
				{Label: "Hold"},
			},
		}},
	}
	if !PicksRisky(multiCommaDesc, map[string]string{"Which follow-up steps?": "Hold, Wait, skip"}, isRisky) {
		t.Fatal("PicksRisky bypassed risky description check for multi-select option label containing comma-space")
	}
}
