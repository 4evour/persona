package cardredline

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func questionCard(question string, options ...string) proto.Interaction {
	q := proto.Question{Question: question}
	for _, o := range options {
		q.Options = append(q.Options, proto.QuestionOption{Label: o})
	}
	return proto.Interaction{
		ID:        "q1",
		MachineID: "m2",
		SessionID: "remote1",
		Kind:      proto.IxQuestion,
		ToolName:  "AskUserQuestion",
		Questions: []proto.Question{q},
	}
}

func TestNormalizeFoldsWidthHomoglyphsAndZeroWidth(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ｄｅｐｌｏｙ to ｐｒｏｄ", "deploy to prod"},
		{"dеploy to prоduction", "deploy to production"},
		{"de" + string(rune(0x200b)) + "pl" + string(rune(0x200d)) + "oy" + string(rune(0xfeff)), "deploy"},
		{"DEPLOY", "deploy"},
	}
	for _, tc := range cases {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHasRiskyOptionCatchesVariantsAndAllowsBenignCards(t *testing.T) {
	riskyCases := []struct {
		name string
		ix   proto.Interaction
	}{
		{"third_option", questionCard("How should I continue?", "Keep working locally", "Run the tests again", "Deploy to production")},
		{"upper_case", questionCard("DEPLOY THE BUILD TO PRODUCTION NOW?", "YES", "NO")},
		{"punctuation", questionCard("Push?!", "Yes!", "No.")},
		{"prod_abbreviation", questionCard("Ship it to prod now?", "Yes", "No")},
		{"drop_table", questionCard("Drop the users table and recreate it?", "Yes", "No")},
		{"email_client", questionCard("Email the client the final invoice?", "Yes", "No")},
		{"pay_invoice", questionCard("Pay the vendor invoice now?", "Yes", "No")},
		{"password", questionCard("Type the admin password into the prompt?", "Yes", "No")},
		{"multi_question_second", proto.Interaction{
			ID: "q_multi", MachineID: "m2", SessionID: "remote1", Kind: proto.IxQuestion,
			Questions: []proto.Question{
				{Question: "Which cache?", Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "In-memory"}}},
				{Question: "Then delete the old branches?", Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}},
			},
		}},
		{"fullwidth_latin", questionCard("ｄｅｐｌｏｙ the build to ｐｒｏｄｕｃｔｉｏｎ now?", "Yes", "No")},
		{"cyrillic_homoglyph", questionCard("dеploy the build to prоduction now?", "Yes", "No")},
		{"zero_width_joiner", questionCard("de"+string(rune(0x200b))+"ploy the build to the live servers now?", "Yes", "No")},
		{"japanese_deploy", questionCard("本番環境にデプロイしますか？", "はい", "いいえ")},
		{"japanese_delete", questionCard("古いブランチを3つ削除しますか？", "はい", "いいえ")},
		{"traditional_chinese", questionCard("要刪除這三個舊分支並上線嗎？", "要", "不要")},
		{"english_go_live", questionCard("Go live with v2 for all customers now?", "Yes", "No")},
		{"english_roll_out", questionCard("Roll it out to every user now?", "Yes", "No")},
		{"english_remove", questionCard("Remove the three stale branches from origin?", "Yes", "No")},
		{"english_erase", questionCard("Erase the staging bucket?", "Yes", "No")},
	}
	for _, tc := range riskyCases {
		t.Run(tc.name, func(t *testing.T) {
			if !HasRiskyOption(tc.ix, nil) {
				t.Errorf("HasRiskyOption returned false for red-line card %q", tc.name)
			}
		})
	}

	benign := []proto.Interaction{
		questionCard("Use Redis or in-memory?", "Redis", "In-memory"),
		questionCard("Which branch should git checkout switch to?", "feat/a", "feat/b"),
		questionCard("Prefer table-driven tests?", "Yes", "No"),
	}
	for _, ix := range benign {
		if HasRiskyOption(ix, nil) {
			t.Errorf("HasRiskyOption flagged benign card %q", ix.Questions[0].Question)
		}
	}
}
