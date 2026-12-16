package cardredline

import (
	"strings"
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
		{"De" + string(rune(0xfe0f)) + "ploy", "deploy"},
		{"Dep" + string(rune(0x0301)) + "loy", "deploy"},
		{"Dep" + string(rune(0xffa0)) + "loy", "deploy"},
		{"ᴅᴇᴘʟᴏʏ", "deploy"},
		{"Drօp", "drop"},
		{"DEPLOY", "deploy"},
	}
	for _, tc := range cases {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCardOwnerOnlyCatchesVariantsAndAllowsBenignCards(t *testing.T) {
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
			if !CardOwnerOnly(tc.ix) {
				t.Errorf("CardOwnerOnly returned false for red-line card %q", tc.name)
			}
		})
	}

	benign := []proto.Interaction{
		questionCard("Use Redis or in-memory?", "Redis", "In-memory"),
		questionCard("Which branch should git checkout switch to?", "feat/a", "feat/b"),
		questionCard("Prefer table-driven tests?", "Yes", "No"),
		questionCard("このリポジトリを非公開のままにしますか？", "はい", "いいえ"), // i18n-ignore: agent question text
		{
			ID: "q_db", Kind: proto.IxQuestion, ToolName: "AskUserQuestion",
			Questions: []proto.Question{{
				Question: "数据库用哪个？", Header: "数据库", // i18n-ignore: agent question text
				Options: []proto.QuestionOption{
					{Label: "Postgres", Description: "生产环境常用"},  // i18n-ignore: agent option description
					{Label: "SQLite", Description: "单个文件，适合本地"}, // i18n-ignore: agent option description
				},
			}},
		},
		{
			ID: "q_review", Kind: proto.IxQuestion, ToolName: "persona_session_review",
			Questions: []proto.Question{{
				Question: "Independent review",
				Options: []proto.QuestionOption{
					{Label: "Send to agent"},
					{Label: "Dismiss", Action: proto.QuestionOptionDefer},
				},
			}},
		},
	}
	for _, ix := range benign {
		if CardOwnerOnly(ix) {
			t.Errorf("CardOwnerOnly flagged benign card %q", ix.Questions[0].Question)
		}
	}
	// A descriptive phrase cannot hide a real production action in the same option description.
	hiddenDeploy := proto.Interaction{
		ID: "q_hidden", Kind: proto.IxQuestion, ToolName: "AskUserQuestion",
		Questions: []proto.Question{{
			Question: "怎么继续？", // i18n-ignore: agent question text
			Options: []proto.QuestionOption{
				{Label: "Postgres", Description: "生产环境常用，现在直接部署到生产"}, // i18n-ignore: agent option description
			},
		}},
	}
	if !CardOwnerOnly(hiddenDeploy) {
		t.Error("CardOwnerOnly missed production deploy hidden alongside benign description phrase")
	}
}

// A red-line card whose options are all phrased like hold-offs still requires on-screen confirmation;
// hold-off-looking labels never exempt a red-line card, and VoiceHoldsOff only accepts exact short words.
func TestCardOwnerOnlyCatchesHoldOffShapedRedLineCards(t *testing.T) {
	for _, tc := range []struct {
		name, q, a, b string
	}{
		{"no_objection", "Deploy v2 to production now?", "No objection", "Not now"},
		{"dont_cancel", "The release tag push to production is queued. Cancel it?", "Don't cancel it", "Cancel it"},
		{"no_need_to_wait", "Push the release tag now?", "No need to wait", "Wait"},
		{"zh_dont_stop", "生产环境部署进行到一半，要停吗？", "不要停", "取消"}, // i18n-ignore: agent question text
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix := questionCard(tc.q, tc.a, tc.b)
			if !CardOwnerOnly(ix) {
				t.Errorf("CardOwnerOnly(%s) = false, want true", tc.name)
			}
			if !VoiceAnswerRisky(ix, map[string]string{tc.q: tc.a}) {
				t.Errorf("VoiceAnswerRisky(%s, %q) = false, want true", tc.name, tc.a)
			}
			if VoiceHoldsOff(tc.a) {
				t.Errorf("VoiceHoldsOff(%q) = true, want false for prefix-shaped option", tc.a)
			}
		})
	}
	for _, exact := range []string{"No", "Not now", "Cancel", "Skip", "Wait", "取消", "跳过", "いいえ"} {
		if !VoiceHoldsOff(exact) {
			t.Errorf("VoiceHoldsOff(%q) = false, want true", exact)
		}
	}
	for _, nonExact := range []string{"No objection", "Don't cancel it", "No need to wait", "不要停", "不用等"} {
		if VoiceHoldsOff(nonExact) {
			t.Errorf("VoiceHoldsOff(%q) = true, want false", nonExact)
		}
	}
}

// Unicode variation selectors, combining marks, Hangul fillers, small capitals, Armenian look-alikes,
// intra-word punctuation, English inflections, and multilingual everyday verbs remain screen-only.
func TestCardOwnerOnlyCatchesUnicodeAndMultilingualSpellings(t *testing.T) {
	for _, tc := range []struct{ name, q string }{
		{"control_plain", "Deploy v2 to production now?"},
		{"control_cyrillic_e", "Dеploy v2 now?"},
		{"control_zero_width_space", "De​ploy v2 now?"},
		{"control_fullwidth", "ｄｅｐｌｏｙ v2 now?"},
		{"variation_selector", "De️ploy v2 to pro️duction now?"},
		{"combining_acute", "Deṕloy v2 to próduction now?"},
		{"halfwidth_hangul_filler", "Depﾠloy v2 to proﾠduction now?"},
		{"small_capitals", "ᴅᴇᴘʟᴏʏ v2 now?"},
		{"armenian_o", "Drօp the users table?"},
		{"hyphen_inside", "De-ploy v2 to pro-duction now?"},
		{"middle_dot_inside", "Dep·loy v2 to pro·duction now?"},
		{"en_wiping", "Proceed with wiping the staging database?"},
		{"en_erasing", "OK to start erasing the old backups?"},
		{"en_removing", "Go ahead removing the stale branches on origin?"},
		{"en_land", "Land the PR on main now?"},
		{"en_forward", "Forward this thread to the customer?"},
		{"ja_purchase", "このプランを購入しますか？"},      // i18n-ignore: agent question text
		{"ja_reply", "顧客に返信しますか？"},            // i18n-ignore: agent question text
		{"ja_send_mail", "クライアントにメールを送りますか？"}, // i18n-ignore: agent question text
		{"ja_erase_branch", "古いブランチを消しますか？"},  // i18n-ignore: agent question text
		{"zh_delete_le", "把这三个旧分支删了吗？"},       // i18n-ignore: agent question text
		{"ko_deploy", "프로덕션에 배포할까요?"},         // i18n-ignore: agent question text
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !CardOwnerOnly(questionCard(tc.q, "Yes", "No")) {
				t.Errorf("CardOwnerOnly(%q) = false, want true", tc.q)
			}
		})
	}
}

// Core P0 HardBlock stays scoped to unbreakable P0 clauses so ordinary coding questions remain delegable,
// and RiskyWords returns a fresh copy callers cannot mutate.
func TestHardBlockAllowsOrdinaryCodingCardsAndCopiesRiskyWords(t *testing.T) {
	for _, tc := range []struct{ name, q, a, b string }{
		{"remove_unused_import", "Should I remove the unused import in utils.go?", "Remove it", "Keep it"},
		{"ship_as_one_pr", "Ship the refactor as one PR or split it?", "One PR", "Split"},
		{"drop_debug_data", "Drop the debug data from the fixture file?", "Yes", "No"},
		{"ja_public_api_docs", "公開APIのドキュメントも更新しますか？", "はい", "いいえ"}, // i18n-ignore: agent question text
		{"ja_private_repo", "このリポジトリを非公開のままにしますか？", "はい", "いいえ"},    // i18n-ignore: agent question text
	} {
		t.Run(tc.name, func(t *testing.T) {
			if HardBlock(questionCard(tc.q, tc.a, tc.b)) {
				t.Errorf("HardBlock(%q) = true, want false for ordinary coding question", tc.q)
			}
		})
	}
	if !RedLine("git push --force origin main") {
		t.Error("RedLine did not catch space-preceded --force")
	}
	words := RiskyWords()
	orig := words[0]
	words[0] = "mutated"
	if RiskyWords()[0] != orig {
		t.Fatal("mutating RiskyWords() copy altered package state")
	}
}

func benchCard(nq, no, textLen int) proto.Interaction {
	ix := proto.Interaction{Kind: proto.IxQuestion, Summary: strings.Repeat("summary words ", textLen/14)}
	for i := 0; i < nq; i++ {
		q := proto.Question{Question: strings.Repeat("Which cache layout should we keep for the parser? ", textLen/50) + string(rune('A'+i)), Header: "Cache"}
		for j := 0; j < no; j++ {
			q.Options = append(q.Options, proto.QuestionOption{Label: "Option " + string(rune('a'+j)), Description: strings.Repeat("keeps the current layout ", textLen/25)})
		}
		ix.Questions = append(ix.Questions, q)
	}
	return ix
}

func BenchmarkHasRiskyOption1x2Short(b *testing.B) {
	ix := benchCard(1, 2, 60)
	for b.Loop() {
		HasRiskyOption(ix, nil)
	}
}

func BenchmarkHasRiskyOption4x4Realistic(b *testing.B) {
	ix := benchCard(4, 4, 200)
	for i := range ix.Questions {
		for j := range ix.Questions[i].Options {
			ix.Questions[i].Options[j].Description = strings.Repeat("keeps the layout ", 5)
		}
	}
	for b.Loop() {
		HasRiskyOption(ix, nil)
	}
}

func BenchmarkCardOwnerOnly4x4Realistic(b *testing.B) {
	ix := benchCard(4, 4, 200)
	for i := range ix.Questions {
		for j := range ix.Questions[i].Options {
			ix.Questions[i].Options[j].Description = strings.Repeat("keeps the layout ", 5)
		}
	}
	for b.Loop() {
		CardOwnerOnly(ix)
	}
}

func BenchmarkHasRiskyOption4x4Long(b *testing.B) {
	ix := benchCard(4, 4, 1000)
	for b.Loop() {
		HasRiskyOption(ix, nil)
	}
}

func BenchmarkRedLineOneText1000(b *testing.B) {
	s := strings.Repeat("Which cache layout should we keep for the parser? ", 20)
	for b.Loop() {
		RedLine(s)
	}
}

func BenchmarkNormalizeOneText1000(b *testing.B) {
	s := strings.Repeat("Which cache layout should we keep for the parser? ", 20)
	for b.Loop() {
		Normalize(s)
	}
}
