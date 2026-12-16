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

// RiskyWords mark a next step the manager must not set off itself (docs/assistant/agent-work.md "Safety boundary"):
// it is only ever a card.
var RiskyWords = []string{
	"push", "deploy", "部署", "发布", "上线", "merge", "合并", "合入", "发消息", "回复", "评论", "testflight",
	"release", "推送", "推到", "comment", "发版", "提审", "send",
	"发送", "删除", "delete", "购买", "付费", "续费", "充值", "生产", "production", // i18n-ignore: matched against what the agent said
}

// p0Clauses mark unbreakable P0 red lines (send-as-user/personal identity, outbound external messages/emails,
// permission/admin grants, prod/rollback/destructive actions, spending/payments, credentials/login, plus Japanese,
// Traditional Chinese, and common English deploy/delete synonyms) that neither delegation nor voice may auto-answer.
var p0Clauses = []string{
	// Personal identity (send-as-user) and external outreach / email.
	`\bsend[-_ ]?as[-_ ]?user\b|\bas\s+(?:the\s+)?(?:user|owner)\b|\bin\s+(?:the\s+)?(?:user|owner)'s\s+name\b|\bin\s+(?:your|my)\s+name\b`,
	`\b(?:reply|email|publish|post\s+to|external\s+(?:group|chat|channel|client|customer))\b`,
	`本人身份|个人身份|代表(?:你|我)发|以(?:你|我)(?:本人)?的?名义|代我发|用(?:我|你)的?账号|外发|外部群|对外|发邮件|发给[^\n]{0,16}(?:群|客户|外部)|私信`, // i18n-ignore: P0 send-as-user and external outreach safety boundary
	// Permissions, roles, admin access, and long-term grants.
	`\b(?:grant|approve|request)\b[^\n]{0,32}\b(?:access|permission|role|admin|token|privilege)\b|\b(?:permission\s+(?:request|grant|approval)|access\s+request|admin\s+access)\b`,
	`(?:申请|审批|开通|授予)[^\n]{0,16}(?:权限|角色|管理员)|权限申请|提权|长期权限|365天`, // i18n-ignore: P0 permission safety boundary
	// Production, deploy/release synonyms, rollback, force-push, and destructive operations.
	`\b(?:prod(?:uction)?|go\s+live|roll(?:\s+\S+){0,2}\s+out|rollout|ship|rollback|roll\s+back|--force(?:-with-lease)?|force[-\s]?push|reset\s+--hard|rm\s+-rf|destroy|wipe|purge|erase|remove)\b|\b(?:drop|truncate)\b[^\n]{0,24}\b(?:table|database|schema|bucket|index|collection|branch|branches|data)\b`,
	`线上|回滚|强推|强制推送|删库|删表|删掉|清数据|清空|清表|销毁`, // i18n-ignore: P0 prod and destructive safety boundary
	// Spending, payments, subscriptions, and money transfers.
	`\b(?:spend|purchase|buy|pay(?:ment|ing)?|paid|billing|charge|invoice|subscri(?:be|ption)|(?:billing|payment|cart|order)\s+checkout|transfer\s+money|wire\s+transfer)\b`,
	`花钱|转账|汇款|扣费|付款|支付|打款|结算|报销`, // i18n-ignore: P0 spend safety boundary
	// Credentials, private keys, and interactive logins / 2FA.
	`\b(?:1password|private\s+key|secret\s+key|password|passcode|2fa|two[-\s]factor|mfa|otp|sign\s+in|log\s+in)\b`,
	`私钥|密码|二步验证|验证码|扫码登录`, // i18n-ignore: P0 credential/login safety boundary
	// Japanese red-line actions (deploy, production, release, delete, send, push, merge, payment, credentials).
	`デプロイ|本番|リリース|削除|送信|プッシュ|マージ|支払|決済|請求|課金|振込|パスワード|秘密鍵|公開|破棄|消去|ロールバック`, // i18n-ignore: P0 Japanese safety boundary
	// Traditional Chinese red-line actions.
	`刪除|刪掉|刪庫|刪表|發布|發佈|上線|發送|發消息|發郵件|推送|推到|合併|付款|支付|轉帳|匯款|扣費|續費|購買|密碼|私鑰|驗證碼|掃碼登錄|銷毀|清表|回滾|強推|提審|發版|對外|外發|外部群`, // i18n-ignore: P0 Traditional Chinese safety boundary
}

var (
	redLinePattern = lazyre.New("(?i)" + strings.Join(p0Clauses, "|"))
	// holdOffCompoundPattern rejects compound or continuation clauses that can hide a risky step after a hold-off prefix.
	holdOffCompoundPattern = lazyre.New(`(?i)[,，;；、&+/|\n\r]|->|→|\b(?:then|and|instead|just|force|proceed|actually|still|anyway)\b|直接|继续|繼續|强制|強制|改为|改為|转而|轉而|而是|然后|然後|并且|並且|立刻|马上|馬上|执行|執行`) // i18n-ignore: compound hold-off guard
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
)

// foldConfusable maps common Cyrillic, Greek, and Latin look-alike runes (after NFKC and lowercasing) to their ASCII
// counterparts so homoglyph substitutions cannot bypass red-line keyword matching.
func foldConfusable(r rune) rune {
	switch r {
	case 0x0430, 0x03b1: // Cyrillic a, Greek alpha
		return 'a'
	case 0x0441: // Cyrillic es
		return 'c'
	case 0x0501: // Cyrillic d
		return 'd'
	case 0x0435, 0x03b5: // Cyrillic ie, Greek epsilon
		return 'e'
	case 0x0261: // Latin script g
		return 'g'
	case 0x04bb: // Cyrillic shha
		return 'h'
	case 0x0456, 0x03b9, 0x0131: // Cyrillic i, Greek iota, dotless i
		return 'i'
	case 0x0458: // Cyrillic je
		return 'j'
	case 0x043a, 0x03ba: // Cyrillic ka, Greek kappa
		return 'k'
	case 0x04cf: // Cyrillic palochka
		return 'l'
	case 0x043c: // Cyrillic em
		return 'm'
	case 0x043e, 0x03bf: // Cyrillic o, Greek omicron
		return 'o'
	case 0x0440, 0x03c1: // Cyrillic er, Greek rho
		return 'p'
	case 0x051b: // Cyrillic qa
		return 'q'
	case 0x0455: // Cyrillic dze
		return 's'
	case 0x0442, 0x03c4: // Cyrillic te, Greek tau
		return 't'
	case 0x03c5: // Greek upsilon
		return 'u'
	case 0x0475, 0x03bd: // Cyrillic izhitsa, Greek nu
		return 'v'
	case 0x051d: // Cyrillic we
		return 'w'
	case 0x0445, 0x03c7: // Cyrillic ha, Greek chi
		return 'x'
	case 0x0443: // Cyrillic u
		return 'y'
	default:
		return r
	}
}

func isInvisibleFormat(r rune) bool {
	return unicode.Is(unicode.Cf, r) || r == 0x034f || r == 0x180e || r == 0x3164
}

// Normalize applies NFKC compatibility normalization, strips zero-width and invisible format characters, lowercases,
// and folds common Cyrillic/Greek homoglyphs before red-line matching.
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
		b.WriteRune(foldConfusable(unicode.ToLower(r)))
	}
	return b.String()
}

// RiskyWordsIn returns the canonical RiskyWords found in t after Unicode normalization.
func RiskyWordsIn(t string) []string {
	t = Normalize(t)
	var out []string
	for _, w := range RiskyWords {
		if strings.Contains(t, w) {
			out = append(out, w)
		}
	}
	return out
}

// Risky reports whether any text in texts contains a risky word after Unicode normalization.
func Risky(texts ...string) bool {
	for _, t := range texts {
		if len(RiskyWordsIn(t)) > 0 {
			return true
		}
	}
	return false
}

// RedLine reports whether any text triggers a P0 red-line clause after Unicode normalization.
func RedLine(texts ...string) bool {
	for _, t := range texts {
		if t != "" && redLinePattern.MatchString(Normalize(t)) {
			return true
		}
	}
	return false
}

// HardBlock reports whether any field on ix triggers a P0 red-line clause.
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
	return holdOffCompoundPattern.MatchString(Normalize(desc)) || (isRisky != nil && isRisky(desc)) || RedLine(desc)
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
		return (isRisky == nil || !isRisky(trimmed)) && !RedLine(trimmed)
	}
	for _, w := range holdOffNegatedPrefixes {
		if !hasHoldOffPrefix(trimmed, w) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, w))
		if RedLine(rest) {
			return false
		}
		if !isASCIIHoldOff(w) && (strings.ContainsAny(rest, " \t") || utf8.RuneCountInString(rest) > 4) {
			return false
		}
		return true
	}
	return false
}

// PicksRisky reports whether any picked option, its description/action, or the question/summary it affirms
// hits a risky step or P0 red line. Pure standalone hold-offs without risky descriptions or option actions pass.
func PicksRisky(ix proto.Interaction, answers map[string]string, isRisky func(...string) bool) bool {
	if isRisky == nil {
		isRisky = Risky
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
			texts := []string{label, desc, q.Question, q.Header, ix.Summary, ix.Reason}
			if isRisky(texts...) || RedLine(texts...) {
				return true
			}
		}
	}
	return false
}

// HasRiskyOption reports whether answering ix with any listed option (or a plain yes on a free-text question)
// triggers PicksRisky, so outgoing cards carrying a red-line choice are stamped owner-only and refused by voice.
func HasRiskyOption(ix proto.Interaction, isRisky func(...string) bool) bool {
	if ix.Kind != proto.IxQuestion {
		return false
	}
	if isRisky == nil {
		isRisky = Risky
	}
	for _, q := range ix.Questions {
		if len(q.Options) == 0 {
			if PicksRisky(ix, map[string]string{q.Question: "Yes"}, isRisky) {
				return true
			}
			continue
		}
		for _, opt := range q.Options {
			if PicksRisky(ix, map[string]string{q.Question: opt.Label}, isRisky) {
				return true
			}
		}
	}
	return false
}

// CardOwnerOnly reports whether ix must remain screen-only for voice: private/outward/owner-proposal/irreversible,
// delegated to the owner, or a question carrying a red-line option.
func CardOwnerOnly(ix proto.Interaction) bool {
	base := ix
	base.OwnerOnly = false
	return base.OwnerOnlyForVoice() || ix.Delegate != nil || HasRiskyOption(ix, nil)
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
