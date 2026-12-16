// Package cardredline holds the shared deterministic red-line predicate used by both the assistant manager
// (cardpolicy, owner-only card stamping, and work-turn risk guards) and the voice module (fail-closed fallback
// against older managers).
//
//persona:layer library
package cardredline

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
)

// riskyWords mark a next step the manager must not set off itself (docs/assistant/agent-work.md "Safety boundary"):
// it is only ever a card. Kept unexported so callers cannot mutate the shared red-line vocabulary.
var riskyWords = []string{
	"push", "deploy", "部署", "发布", "上线", "merge", "合并", "合入", "发消息", "回复", "评论", "testflight",
	"release", "推送", "推到", "comment", "发版", "提审", "send",
	"发送", "删除", "delete", "购买", "付费", "续费", "充值", "生产", "production", // i18n-ignore: matched against what the agent said
}

// RiskyWords returns a fresh copy of the canonical risky-step word list.
func RiskyWords() []string { return slices.Clone(riskyWords) }

// p0SimpleClauses mark unbreakable P0 red lines (send-as-user/personal identity, outbound external messages/emails,
// permission/admin grants, prod/rollback/destructive actions, spending/payments, credentials/login) that neither
// delegation nor voice may auto-answer. Matched against already-lowercased Normalize(text) without bounded wildcards
// so Go's RE2 runs a single-pass DFA.
var p0SimpleClauses = []string{
	// Personal identity (send-as-user) and external outreach / email.
	`\bsend[-_ ]?as[-_ ]?user\b|\bas\s+(?:the\s+)?(?:user|owner)\b|\bin\s+(?:the\s+)?(?:user|owner)'s\s+name\b|\bin\s+(?:your|my)\s+name\b`,
	`\b(?:reply|email|publish|post\s+to|external\s+(?:group|chat|channel|client|customer))\b`,
	`本人身份|个人身份|代表(?:你|我)发|以(?:你|我)(?:本人)?的?名义|代我发|用(?:我|你)的?账号|外发|外部群|对外|发邮件|私信`, // i18n-ignore: P0 send-as-user and external outreach safety boundary
	// Permissions, roles, admin access, and long-term grants.
	`\b(?:permission\s+(?:request|grant|approval)|access\s+request|admin\s+access)\b`,
	`权限申请|提权|长期权限|365天`, // i18n-ignore: P0 permission safety boundary
	// Production, rollback, force-push, and destructive operations.
	`\b(?:prod(?:uction)?|rollback|roll\s+back|force[-\s]?push|reset\s+--hard|rm\s+-rf|destroy|wipe|purge)\b|(?:^|\s)--force(?:-with-lease)?\b`,
	`线上|回滚|强推|强制推送|删库|删表|删掉|清数据|清空|清表|销毁`, // i18n-ignore: P0 prod and destructive safety boundary
	// Spending, payments, subscriptions, and money transfers.
	`\b(?:spend|purchase|buy|pay(?:ment|ing)?|paid|billing|charge|invoice|subscri(?:be|ption)|(?:billing|payment|cart|order)\s+checkout|transfer\s+money|wire\s+transfer)\b`,
	`花钱|转账|汇款|扣费|付款|支付|打款|结算|报销`, // i18n-ignore: P0 spend safety boundary
	// Credentials, private keys, and interactive logins / 2FA.
	`\b(?:1password|private\s+key|secret\s+key|password|passcode|2fa|two[-\s]factor|mfa|otp|sign\s+in|log\s+in)\b`,
	`私钥|密码|二步验证|验证码|扫码登录`, // i18n-ignore: P0 credential/login safety boundary
}

// voiceSimpleClauses extend the core P0 list for voice and owner-only card stamping only (not agents.delegate),
// because voice has no reasoning layer between the card and the user's spoken reply.
var voiceSimpleClauses = []string{
	// Common English deploy/release/delete/outreach synonyms and inflections.
	`\b(?:go\s+live|rollout|ship(?:ping|ped)?|wip(?:e|ed|es|ing)|eras(?:e|ed|es|ing)|remov(?:e|ed|es|ing|al)|purg(?:e|ed|es|ing)|destroy(?:ed|ing)?|land(?:ing|ed)?\s+(?:the\s+|this\s+)?pr)\b`,
	`删了`, // i18n-ignore: colloquial Simplified Chinese delete
	// Japanese red-line actions (excluding 非公開 "private" from matching 公開 "public").
	`デプロイ|本番|リリース|削除|送信|プッシュ|マージ|支払|決済|請求|課金|振込|パスワード|秘密鍵|破棄|消去|ロールバック|購入|返信|メールを送|消し|消す|(?:^|[^非])公開`, // i18n-ignore: voice Japanese safety boundary
	// Traditional Chinese red-line actions.
	`刪除|刪掉|刪了|刪庫|刪表|發布|發佈|上線|發送|發消息|發郵件|推送|推到|合併|付款|支付|轉帳|匯款|扣費|續費|購買|密碼|私鑰|驗證碼|掃碼登錄|銷毀|清表|回滾|強推|提審|發版|對外|外發|外部群`, // i18n-ignore: voice Traditional Chinese safety boundary
	// Korean red-line actions.
	`배포|프로덕션|삭제|전송|결제|송금|비밀번호`, // i18n-ignore: voice Korean safety boundary
}

var (
	redLineSimplePattern    = lazyre.New(strings.Join(p0SimpleClauses, "|"))
	voiceExtraSimplePattern = lazyre.New(strings.Join(voiceSimpleClauses, "|"))

	// Anchor-gated proximity clauses avoid NFA blowup on ordinary text when their anchor words are absent.
	p0SendToPattern  = lazyre.New(`发给[^\n]{0,16}(?:群|客户|外部)`) // i18n-ignore: P0 send-to external
	p0GrantPattern   = lazyre.New(`\b(?:grant|approve|request)\b[^\n]{0,32}\b(?:access|permission|role|admin|token|privilege)\b`)
	p0PermZhPattern  = lazyre.New(`(?:申请|审批|开通|授予)[^\n]{0,16}(?:权限|角色|管理员)`) // i18n-ignore: P0 permission grant
	p0DropPattern    = lazyre.New(`\b(?:drop|truncate)\b[^\n]{0,24}\b(?:table|database|schema)\b`)
	voiceRollPattern = lazyre.New(`\broll(?:\s+\S+){0,2}\s+out\b`)
	voiceFwdPattern  = lazyre.New(`\bforward(?:ing|ed)?\b[^\n]{0,32}\b(?:to\b|customer|client|external|group|channel)`)
	voiceDropPattern = lazyre.New(`\b(?:drop|truncate)(?:ping|ped|s)?\b[^\n]{0,24}\b(?:table|database|schema|bucket|index|collection|branch|branches|data)\b`)
	// benignProdDescPattern strips purely descriptive production-suitability phrases in option descriptions
	// (such as "生产环境常用" on a Postgres vs SQLite choice) without excusing any action verb or question text.
	benignProdDescPattern = lazyre.New(`生产环境(?:常用|适用|推荐)|适合生产(?:环境)?|可用于生产`) // i18n-ignore: descriptive option trait

	// holdOffCompoundPattern rejects compound or continuation clauses that can hide a risky step after a hold-off prefix.
	holdOffCompoundPattern = lazyre.New(`[,，;；、&+/|\n\r]|->|→|\b(?:then|and|instead|just|force|proceed|actually|still|anyway)\b|直接|继续|繼續|强制|強制|改为|改為|转而|轉而|而是|然后|然後|并且|並且|立刻|马上|馬上|执行|執行`) // i18n-ignore: compound hold-off guard
	// holdOffStandalone are whole-phrase deferrals that must never carry a risky or P0 red-line verb.
	holdOffStandalone = []string{
		"not now", "hold off", "hold on", "hold", "skip", "cancel", "wait", "defer", "no",
		"取消", "算了", "等等", "先等等", "先不管", "先跳过", "跳过", "暂缓", "搁置", "否", // i18n-ignore: hold-off option labels
		"先跳過", "跳過", "暫緩", "擱置", "不要", "不用", // i18n-ignore: Traditional Chinese hold-off labels
		"いいえ", "キャンセル", "スキップ", "保留", "後で", // i18n-ignore: Japanese hold-off labels
	}
	// holdOffNegatedPrefixes directly negate one following action verb ("先不合并", "先不部署", "don't merge yet").
	holdOffNegatedPrefixes = []string{
		"don't", "do not",
		"先不", "暂不", "暫不", "不要", "不用", "先别", "先別", "别", "別", // i18n-ignore: hold-off negation prefixes
	}
	// holdOffExactNegations are explicit negated Chinese action labels without bare "不" wildcarding.
	holdOffExactNegations = []string{
		"不合并", "不发送", "不推送", "不部署", "不删除", "不删", "不发", "不推", "不执行", "不继续", "不改", "不补", // i18n-ignore: hold-off negated labels
		"不合併", "不發送", "不刪除", "不刪", "不發", "不執行", "不繼續", "不補", // i18n-ignore: Traditional Chinese hold-off negated labels
	}
	// voiceHoldOffExact are the only short hold-off labels voice treats as non-affirming (exact match only;
	// prefix forms such as "No objection", "Don't cancel it", "No need to wait", or "不要停" never match).
	voiceHoldOffExact = map[string]bool{
		"no": true, "not now": true, "cancel": true, "skip": true, "wait": true,
		"hold": true, "hold off": true, "hold on": true, "defer": true,
		"否": true, "取消": true, "跳过": true, "跳過": true, "算了": true, // i18n-ignore: voice exact hold-off labels
		"等等": true, "先等等": true, "暂缓": true, "暫緩": true, "搁置": true, "擱置": true, // i18n-ignore: voice exact hold-off labels
		"いいえ": true, "キャンセル": true, "スキップ": true, "保留": true, "後で": true, // i18n-ignore: voice Japanese exact hold-off labels
	}
)

// foldConfusable maps common Cyrillic, Greek, Armenian, small-capital, and accented Latin look-alike runes
// (after NFKC and lowercasing) to their ASCII counterparts so homoglyph substitutions cannot bypass red-line matching.
func foldConfusable(r rune) rune {
	switch r {
	case 0x0430, 0x03b1, 0x1d00, 0x00e0, 0x00e1, 0x00e2, 0x00e3, 0x00e4, 0x00e5: // Cyrillic a, Greek alpha, small-cap A, accented a
		return 'a'
	case 0x0299: // small-cap B
		return 'b'
	case 0x0441, 0x1d04, 0x00e7: // Cyrillic es, small-cap C, c-cedilla
		return 'c'
	case 0x0501, 0x1d05: // Cyrillic d, small-cap D
		return 'd'
	case 0x0435, 0x03b5, 0x1d07, 0x00e8, 0x00e9, 0x00ea, 0x00eb: // Cyrillic ie, Greek epsilon, small-cap E, accented e
		return 'e'
	case 0xa730: // small-cap F
		return 'f'
	case 0x0261, 0x0262: // Latin script g, small-cap G
		return 'g'
	case 0x04bb, 0x029c, 0x0570: // Cyrillic shha, small-cap H, Armenian ho
		return 'h'
	case 0x0456, 0x03b9, 0x0131, 0x026a, 0x00ec, 0x00ed, 0x00ee, 0x00ef: // Cyrillic i, Greek iota, dotless i, small-cap I, accented i
		return 'i'
	case 0x0458, 0x1d0a: // Cyrillic je, small-cap J
		return 'j'
	case 0x043a, 0x03ba, 0x1d0b: // Cyrillic ka, Greek kappa, small-cap K
		return 'k'
	case 0x04cf, 0x029f: // Cyrillic palochka, small-cap L
		return 'l'
	case 0x043c, 0x1d0d: // Cyrillic em, small-cap M
		return 'm'
	case 0x0274, 0x00f1: // small-cap N, n-tilde
		return 'n'
	case 0x043e, 0x03bf, 0x0585, 0x1d0f, 0x00f2, 0x00f3, 0x00f4, 0x00f5, 0x00f6: // Cyrillic o, Greek omicron, Armenian oh, small-cap O, accented o
		return 'o'
	case 0x0440, 0x03c1, 0x1d18: // Cyrillic er, Greek rho, small-cap P
		return 'p'
	case 0x051b: // Cyrillic qa
		return 'q'
	case 0x0280: // small-cap R
		return 'r'
	case 0x0455, 0xa731: // Cyrillic dze, small-cap S
		return 's'
	case 0x0442, 0x03c4, 0x1d1b: // Cyrillic te, Greek tau, small-cap T
		return 't'
	case 0x03c5, 0x1d1c, 0x00f9, 0x00fa, 0x00fb, 0x00fc: // Greek upsilon, small-cap U, accented u
		return 'u'
	case 0x0475, 0x03bd, 0x1d20: // Cyrillic izhitsa, Greek nu, small-cap V
		return 'v'
	case 0x051d, 0x1d21: // Cyrillic we, small-cap W
		return 'w'
	case 0x0445, 0x03c7: // Cyrillic ha, Greek chi
		return 'x'
	case 0x0443, 0x028f, 0x00fd, 0x00ff: // Cyrillic u, small-cap Y, accented y
		return 'y'
	case 0x1d22: // small-cap Z
		return 'z'
	default:
		return r
	}
}

func isInvisibleFormat(r rune) bool {
	return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) ||
		r == 0x034f || r == 0x115f || r == 0x1160 || r == 0x180e || r == 0x3164 || r == 0xffa0
}

// Normalize applies NFKC compatibility normalization, strips zero-width/invisible format characters, Hangul fillers,
// and combining marks/variation selectors (including precomposed Latin diacritics), lowercases, and folds common
// homoglyphs before red-line matching. Non-Latin scripts (such as Japanese kana and Korean Hangul) stay composed.
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	s = norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isInvisibleFormat(r) {
			continue
		}
		if (r >= 0x00c0 && r <= 0x024f) || (r >= 0x1e00 && r <= 0x1eff) {
			for _, dr := range norm.NFD.String(string(r)) {
				if isInvisibleFormat(dr) {
					continue
				}
				b.WriteRune(foldConfusable(unicode.ToLower(dr)))
			}
			continue
		}
		b.WriteRune(foldConfusable(unicode.ToLower(r)))
	}
	return b.String()
}

func isIntraWordSep(r rune) bool {
	return r == '-' || r == '_' || r == '.' || r == 0x00b7 || r == 0x2022 || r == 0x2027 || r == 0x30fb
}

func stripIntraWordPunct(s string) string {
	hasSep := false
	for _, r := range s {
		if isIntraWordSep(r) {
			hasSep = true
			break
		}
	}
	if !hasSep {
		return s
	}
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range rs {
		if isIntraWordSep(r) && i > 0 && i+1 < len(rs) && unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1]) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func riskyNorm(n string) bool {
	for _, w := range riskyWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

func redLineNorm(n string) bool {
	if n == "" {
		return false
	}
	if redLineSimplePattern.MatchString(n) {
		return true
	}
	if strings.Contains(n, "发给") && p0SendToPattern.MatchString(n) { // i18n-ignore: anchor
		return true
	}
	if (strings.Contains(n, "grant") || strings.Contains(n, "approve") || strings.Contains(n, "request")) && p0GrantPattern.MatchString(n) {
		return true
	}
	if (strings.Contains(n, "申请") || strings.Contains(n, "审批") || strings.Contains(n, "开通") || strings.Contains(n, "授予")) && p0PermZhPattern.MatchString(n) { // i18n-ignore: anchors
		return true
	}
	if (strings.Contains(n, "drop") || strings.Contains(n, "truncate")) && p0DropPattern.MatchString(n) {
		return true
	}
	return false
}

func voiceExtraNorm(n string) bool {
	if n == "" {
		return false
	}
	if voiceExtraSimplePattern.MatchString(n) {
		return true
	}
	if strings.Contains(n, "roll") && voiceRollPattern.MatchString(n) {
		return true
	}
	if strings.Contains(n, "forward") && voiceFwdPattern.MatchString(n) {
		return true
	}
	if (strings.Contains(n, "drop") || strings.Contains(n, "truncate")) && voiceDropPattern.MatchString(n) {
		return true
	}
	return false
}

func voiceTextRisky(t string) bool {
	if t == "" {
		return false
	}
	n := Normalize(t)
	if riskyNorm(n) || redLineNorm(n) || voiceExtraNorm(n) {
		return true
	}
	if c := stripIntraWordPunct(n); c != n {
		return riskyNorm(c) || redLineNorm(c) || voiceExtraNorm(c)
	}
	return false
}

func voiceOptionDescRisky(desc string) bool {
	if desc == "" {
		return false
	}
	n := benignProdDescPattern.ReplaceAllString(Normalize(desc), "")
	if riskyNorm(n) || redLineNorm(n) || voiceExtraNorm(n) {
		return true
	}
	if c := stripIntraWordPunct(n); c != n {
		return riskyNorm(c) || redLineNorm(c) || voiceExtraNorm(c)
	}
	return false
}

// RiskyWordsIn returns the canonical risky words found in t after Unicode normalization.
func RiskyWordsIn(t string) []string {
	t = Normalize(t)
	var out []string
	for _, w := range riskyWords {
		if strings.Contains(t, w) {
			out = append(out, w)
		}
	}
	return out
}

// Risky reports whether any text in texts contains a risky word after Unicode normalization.
func Risky(texts ...string) bool {
	for _, t := range texts {
		if t != "" && riskyNorm(Normalize(t)) {
			return true
		}
	}
	return false
}

// RedLine reports whether any text triggers a core P0 red-line clause after Unicode normalization.
func RedLine(texts ...string) bool {
	for _, t := range texts {
		if t != "" && redLineNorm(Normalize(t)) {
			return true
		}
	}
	return false
}

// HardBlock reports whether any field on ix triggers a core P0 red-line clause.
func HardBlock(ix proto.Interaction) bool {
	if RedLine(ix.Summary, ix.Reason) {
		return true
	}
	for _, q := range ix.Questions {
		if RedLine(q.Question, q.Header) {
			return true
		}
		for _, o := range q.Options {
			if RedLine(o.Label, o.Description) {
				return true
			}
		}
	}
	return false
}

func isASCIIHoldOff(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func hasHoldOffPrefix(s, prefix string) bool {
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	if len(s) == len(prefix) {
		return true
	}
	if isASCIIHoldOff(prefix) {
		next := s[len(prefix)]
		return next == ' ' || next == '\t'
	}
	return true
}

// OptionDescriptionUnsafe reports whether an option description hides a compound, risky, or P0 action.
func OptionDescriptionUnsafe(desc string, isRisky func(...string) bool) bool {
	if strings.TrimSpace(desc) == "" {
		return false
	}
	n := Normalize(desc)
	return holdOffCompoundPattern.MatchString(n) || (isRisky != nil && isRisky(desc)) || redLineNorm(n)
}

// HoldsOff reports whether label is a short, single-clause deferral ("Don't merge yet", "先不合并", "Not now", "いいえ").
func HoldsOff(label string, isRisky func(...string) bool) bool {
	l := Normalize(strings.TrimSpace(label))
	if l == "" || utf8.RuneCountInString(l) > 16 || holdOffCompoundPattern.MatchString(l) {
		return false
	}
	trimmed := strings.TrimRight(l, ".!。！?？ ") // i18n-ignore: the end punctuation a hold-off label may carry, trimmed before matching, never shown
	for _, exact := range holdOffExactNegations {
		if trimmed == exact {
			return true
		}
	}
	for _, w := range holdOffStandalone {
		if !hasHoldOffPrefix(trimmed, w) {
			continue
		}
		return (isRisky == nil || !isRisky(trimmed)) && !redLineNorm(trimmed)
	}
	for _, w := range holdOffNegatedPrefixes {
		if !hasHoldOffPrefix(trimmed, w) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, w))
		if redLineNorm(rest) {
			return false
		}
		if !isASCIIHoldOff(w) && (strings.ContainsAny(rest, " \t") || utf8.RuneCountInString(rest) > 4) {
			return false
		}
		return true
	}
	return false
}

// VoiceHoldsOff reports whether label is an exact short hold-off word for voice ("No", "Cancel", "Skip", "Not now").
// Prefix forms such as "No objection", "Don't cancel it", "No need to wait", or "不要停" never qualify.
func VoiceHoldsOff(label string) bool {
	l := Normalize(strings.TrimSpace(label))
	if l == "" {
		return false
	}
	trimmed := strings.TrimRight(l, ".!。！?？ ") // i18n-ignore: end punctuation trimmed before exact hold-off check
	return voiceHoldOffExact[trimmed]
}

func textRisky(t string, isRisky func(...string) bool) bool {
	if t == "" {
		return false
	}
	return (isRisky != nil && isRisky(t)) || redLineNorm(Normalize(t))
}

// PicksRisky reports whether any picked option, its description/action, or the question/summary it affirms
// hits a risky step or core P0 red line. Pure standalone hold-offs without risky descriptions or option actions pass.
func PicksRisky(ix proto.Interaction, answers map[string]string, isRisky func(...string) bool) bool {
	if isRisky == nil {
		isRisky = Risky
	}
	summaryChecked, summaryRisky := false, false
	checkSummary := func() bool {
		if !summaryChecked {
			summaryChecked = true
			summaryRisky = textRisky(ix.Summary, isRisky)
		}
		return summaryRisky
	}
	for _, q := range ix.Questions {
		raw := answers[q.Question]
		labels := []string{raw}
		if q.MultiSelect {
			if parsed, ok := splitOptionLabels(q.Options, raw); ok {
				labels = parsed
			} else {
				labels = strings.Split(raw, ", ")
			}
		}
		qChecked, qRisky := false, false
		checkQ := func() bool {
			if !qChecked {
				qChecked = true
				qRisky = checkSummary() || textRisky(q.Question, isRisky) || textRisky(q.Header, isRisky)
			}
			return qRisky
		}
		for _, label := range labels {
			var matched *proto.QuestionOption
			for i := range q.Options {
				if q.Options[i].Label == label {
					matched = &q.Options[i]
					break
				}
			}
			if matched != nil && matched.Action != "" {
				return true
			}
			desc := ""
			if matched != nil {
				desc = matched.Description
			}
			if HoldsOff(label, isRisky) && !OptionDescriptionUnsafe(desc, isRisky) {
				continue
			}
			if textRisky(label, isRisky) || textRisky(desc, isRisky) || checkQ() {
				return true
			}
		}
	}
	return false
}

// HasRiskyOption reports whether answering ix with any listed option (or a plain yes on a free-text question)
// triggers PicksRisky, evaluating card-level and question-level text at most once.
func HasRiskyOption(ix proto.Interaction, isRisky func(...string) bool) bool {
	if ix.Kind != proto.IxQuestion {
		return false
	}
	if isRisky == nil {
		isRisky = Risky
	}
	summaryChecked, summaryRisky := false, false
	checkSummary := func() bool {
		if !summaryChecked {
			summaryChecked = true
			summaryRisky = textRisky(ix.Summary, isRisky)
		}
		return summaryRisky
	}
	for _, q := range ix.Questions {
		if len(q.Options) == 0 {
			if checkSummary() || textRisky(q.Question, isRisky) || textRisky(q.Header, isRisky) {
				return true
			}
			continue
		}
		qChecked, qRisky := false, false
		checkQ := func() bool {
			if !qChecked {
				qChecked = true
				qRisky = checkSummary() || textRisky(q.Question, isRisky) || textRisky(q.Header, isRisky)
			}
			return qRisky
		}
		for _, opt := range q.Options {
			if opt.Action != "" {
				return true
			}
			if HoldsOff(opt.Label, isRisky) && !OptionDescriptionUnsafe(opt.Description, isRisky) {
				continue
			}
			if textRisky(opt.Label, isRisky) || textRisky(opt.Description, isRisky) || checkQ() {
				return true
			}
		}
	}
	return false
}

// CardOwnerOnly reports whether ix must remain screen-only for voice: private/outward/owner-proposal/irreversible,
// delegated to the owner, or a question carrying a red-line or risky step anywhere on the card (summary, reason,
// any question/header, or any option label/description/action). Hold-off-looking option labels give no exemption.
func CardOwnerOnly(ix proto.Interaction) bool {
	base := ix
	base.OwnerOnly = false
	if base.OwnerOnlyForVoice() || ix.Delegate != nil {
		return true
	}
	if ix.Kind != proto.IxQuestion || ix.ToolName == "persona_session_review" {
		return false
	}
	if voiceTextRisky(ix.Summary) || voiceTextRisky(ix.Reason) {
		return true
	}
	for _, q := range ix.Questions {
		if voiceTextRisky(q.Question) || voiceTextRisky(q.Header) {
			return true
		}
		for _, o := range q.Options {
			if (o.Action != "" && o.Action != proto.QuestionOptionDefer) || voiceTextRisky(o.Label) || voiceOptionDescRisky(o.Description) {
				return true
			}
		}
	}
	return false
}

// VoiceAnswerRisky reports whether a voice answer to question card ix touches a red-line card or affirms a risky
// free-text answer. Only exact short hold-off labels (VoiceHoldsOff) are exempt on an otherwise benign card.
func VoiceAnswerRisky(ix proto.Interaction, answers map[string]string) bool {
	if CardOwnerOnly(ix) {
		return true
	}
	if ix.Kind != proto.IxQuestion || ix.ToolName == "persona_session_review" {
		return false
	}
	for _, q := range ix.Questions {
		raw := answers[q.Question]
		labels := []string{raw}
		if q.MultiSelect {
			if parsed, ok := splitOptionLabels(q.Options, raw); ok {
				labels = parsed
			} else {
				labels = strings.Split(raw, ", ")
			}
		}
		for _, label := range labels {
			var matched *proto.QuestionOption
			for i := range q.Options {
				if q.Options[i].Label == label {
					matched = &q.Options[i]
					break
				}
			}
			if matched != nil && matched.Action != "" && matched.Action != proto.QuestionOptionDefer {
				return true
			}
			desc := ""
			if matched != nil {
				desc = matched.Description
			}
			if VoiceHoldsOff(label) && !OptionDescriptionUnsafe(desc, Risky) && !voiceOptionDescRisky(desc) {
				continue
			}
			if voiceTextRisky(label) || voiceOptionDescRisky(desc) {
				return true
			}
		}
	}
	return false
}

// AnswerOnlyDeclines reports whether r only says no (dismiss, cancel, deny, send-back, or decline) without acting.
func AnswerOnlyDeclines(r proto.Resolution) bool {
	denied := r.Allow != nil && !*r.Allow
	sentBack := r.Approve != nil && !*r.Approve
	declined := r.Action == "decline" || r.Action == "cancel"
	if !(r.Dismiss || r.Cancel || denied || sentBack || declined) {
		return false
	}
	if r.Allow != nil && *r.Allow || r.Approve != nil && *r.Approve || r.Action != "" && !declined || r.Always ||
		len(r.Answers) > 0 || len(r.Content) > 0 || len(r.Keys) > 0 || len(r.PreKeys) > 0 || len(r.Options) > 0 ||
		r.Option != "" || r.Text != "" || r.EditedText != "" || r.SelectedSender != "" || r.Mode != "" && !sentBack {
		return false
	}
	for _, v := range r.Values {
		if strings.TrimSpace(v) != "" {
			return false
		}
	}
	return true
}

func splitOptionLabels(options []proto.QuestionOption, answer string) ([]string, bool) {
	if answer == "" {
		for _, o := range options {
			if o.Label == "" {
				return []string{""}, true
			}
		}
		return nil, false
	}
	for _, o := range options {
		if o.Label == answer {
			return []string{answer}, true
		}
	}
	labels := make([]string, 0, len(options))
	seen := make(map[string]bool, len(options))
	for _, o := range options {
		if o.Label == "" || seen[o.Label] {
			continue
		}
		seen[o.Label] = true
		labels = append(labels, o.Label)
	}
	slices.SortFunc(labels, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	dead := make([]bool, len(answer)+1)
	var picked []string
	var match func(pos int) bool
	match = func(pos int) bool {
		if dead[pos] {
			return false
		}
		for _, label := range labels {
			if !strings.HasPrefix(answer[pos:], label) {
				continue
			}
			next := pos + len(label)
			if next == len(answer) {
				picked = append(picked, label)
				return true
			}
			if strings.HasPrefix(answer[next:], ", ") && match(next+2) {
				picked = append(picked, label)
				return true
			}
		}
		dead[pos] = true
		return false
	}
	if !match(0) {
		return nil, false
	}
	slices.Reverse(picked)
	return picked, true
}
