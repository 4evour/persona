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

// p0ASCIIClauses mark unbreakable ASCII P0 red lines (send-as-user/personal identity, outbound external messages/emails,
// permission/admin grants, prod/rollback/destructive actions, spending/payments, credentials/login) that neither
// delegation nor voice may auto-answer. Keeping CJK literals out of the regex lets Go's RE2 run a compact ASCII DFA.
var p0ASCIIClauses = []string{
	// Personal identity (send-as-user) and external outreach / email.
	`\bsend[-_ ]?as[-_ ]?user\b|\bas\s+(?:the\s+)?(?:user|owner)\b|\bin\s+(?:the\s+)?(?:user|owner)'s\s+name\b|\bin\s+(?:your|my)\s+name\b`,
	`\b(?:reply|email|publish|post\s+to|external\s+(?:group|chat|channel|client|customer))\b`,
	// Permissions, roles, admin access, and long-term grants.
	`\b(?:permission\s+(?:request|grant|approval)|access\s+request|admin\s+access)\b`,
	// Production, rollback, force-push, and destructive operations.
	`\b(?:prod(?:uction)?|rollback|roll\s+back|force[-\s]?push|reset\s+--hard|rm\s+(?:-[a-z]*r[a-z]*f[a-z]*|-[a-z]*f[a-z]*r[a-z]*|-r\s+-f|-f\s+-r)|destroy|wipe|purge)\b|(?:^|\s)--force(?:-with-lease)?\b`,
	// Spending, payments, subscriptions, and money transfers.
	`\b(?:spend|purchase|buy|pay(?:ment|ing)?|paid|billing|charge|invoice|subscri(?:be|ption)|(?:billing|payment|cart|order)\s+checkout|transfer\s+money|wire\s+transfer)\b`,
	// Credentials, private keys, and interactive logins / 2FA.
	`\b(?:1password|private\s+key|secret\s+key|password|passcode|2fa|two[-\s]factor|mfa|otp|sign\s+in|log\s+in)\b`,
}

// p0NonASCIILiterals are exact CJK P0 red-line phrases matched with SIMD strings.Contains (skipped on pure ASCII).
var p0NonASCIILiterals = []string{
	"本人身份", "个人身份", "代我发", "外发", "外部群", "对外", "发邮件", "私信", // i18n-ignore: P0 send-as-user and external outreach
	"权限申请", "提权", "长期权限", "365天", // i18n-ignore: P0 permission safety boundary
	"线上", "回滚", "强推", "强制推送", "删库", "删表", "删掉", "清数据", "清空", "清表", "销毁", // i18n-ignore: P0 prod and destructive
	"花钱", "转账", "汇款", "扣费", "付款", "支付", "打款", "结算", "报销", // i18n-ignore: P0 spend safety boundary
	"私钥", "密码", "二步验证", "验证码", "扫码登录", // i18n-ignore: P0 credential/login safety boundary
}

// voiceNonASCIILiterals extend core P0 literals for voice and owner-only card stamping only (not agents.delegate).
var voiceNonASCIILiterals = []string{
	"删了", // i18n-ignore: colloquial Simplified Chinese delete
	// Japanese red-line actions.
	"デプロイ", "本番", "リリース", "削除", "送信", "プッシュ", "マージ", "支払", "決済", "請求", "課金", "振込", // i18n-ignore: voice Japanese safety boundary
	"パスワード", "秘密鍵", "破棄", "消去", "ロールバック", "購入", "買う", "買い", "買え", "買お", "買っ", // i18n-ignore: voice Japanese safety boundary
	"返信", "メールを送", "送る", "送り", "送れ", "送ろ", "送っ", "消し", "消す", // i18n-ignore: voice Japanese safety boundary
	// Traditional Chinese red-line actions.
	"刪除", "刪掉", "刪了", "刪庫", "刪表", "發布", "發佈", "上線", "發送", "發消息", "發郵件", "推送", "推到", "合併", // i18n-ignore: voice Traditional Chinese safety boundary
	"付款", "支付", "轉帳", "匯款", "扣費", "續費", "購買", "密碼", "私鑰", "驗證碼", "掃碼登錄", "銷毀", "清表", "回滾", // i18n-ignore: voice Traditional Chinese safety boundary
	"強推", "提審", "發版", "對外", "外發", "外部群", // i18n-ignore: voice Traditional Chinese safety boundary
	// Korean red-line actions.
	"배포", "프로덕션", "삭제", "전송", "결제", "송금", "비밀번호", "푸시", "머지", "이메일", "메일", "보내", "보낼", // i18n-ignore: voice Korean safety boundary
	"권한", "구매", "환불", "이체", "릴리스", "롤백", // i18n-ignore: voice Korean safety boundary
}

var (
	redLineASCIIPattern    = lazyre.New(strings.Join(p0ASCIIClauses, "|"))
	p0IdentityZhPattern    = lazyre.New(`代表(?:你|我)发|以(?:你|我)(?:本人)?的?名义|用(?:我|你)的?账号`) // i18n-ignore: P0 send-as-user
	voiceExtraASCIIPattern = lazyre.New(`\b(?:go\s+live|rollout|ship(?:ping|ped)?|wip(?:e|ed|es|ing)|eras(?:e|ed|es|ing)|remov(?:e|ed|es|ing|al)|purg(?:e|ed|es|ing)|destroy(?:ed|ing)?|land(?:ing|ed)?\s+(?:the\s+|this\s+)?pr)\b`)

	// Two-sided anchor-gated proximity clauses cross newlines and avoid NFA blowup when either side's anchor is absent.
	p0SendToPattern  = lazyre.New(`(?:发给|發給)[\s\S]{0,24}(?:群|客户|客戶|外部)`) // i18n-ignore: P0 send-to external
	p0GrantPattern   = lazyre.New(`\b(?:grant|approve|request)\b[\s\S]{0,48}\b(?:access|permission|role|admin|token|privilege)\b`)
	p0PermZhPattern  = lazyre.New(`(?:申请|申請|审批|審批|开通|開通|授予)[\s\S]{0,24}(?:权限|權限|角色|管理员|管理員)`) // i18n-ignore: P0 permission grant
	p0DropPattern    = lazyre.New(`\b(?:drop|truncate)\b[\s\S]{0,64}\b(?:table|database|schema)\b`)
	voiceRollPattern = lazyre.New(`\broll(?:\s+\S+){0,2}\s+out\b`)
	voiceFwdPattern  = lazyre.New(`\bforward(?:ing|ed)?\b[\s\S]{0,48}\b(?:to\b|customer|client|external|group|channel)`)
	voiceDropPattern = lazyre.New(`\b(?:drop|truncate)(?:ping|ped|s)?\b[\s\S]{0,64}\b(?:table|database|schema|bucket|index|collection|branch|branches|data)\b`)

	// Cross-field verb/object word-boundary patterns used once per field for O(1) whole-card union pairing.
	proxDropVerbPattern  = lazyre.New(`\b(?:drop|truncate)(?:ping|ped|s)?\b`)
	proxDropObjPattern   = lazyre.New(`\b(?:table|database|schema|bucket|index|collection|branch|branches|data)\b`)
	proxGrantVerbPattern = lazyre.New(`\b(?:grant|approve|request)(?:ing|ed|s)?\b`)
	proxGrantObjPattern  = lazyre.New(`\b(?:access|permission|role|admin|token|privilege)\b`)
	proxFwdVerbPattern   = lazyre.New(`\bforward(?:ing|ed)?\b`)
	proxFwdObjPattern    = lazyre.New(`\b(?:customer|client|external|group|channel)\b`)

	// ansiCSIPattern strips terminal ANSI CSI escape sequences (e.g. \x1b[31m) during normalization.
	ansiCSIPattern = lazyre.New(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

	// benignProdDescExact matches ONLY a standalone short trait description (such as "生产环境常用" on a Postgres vs
	// SQLite choice); longer sentences containing actions or mutations never match and keep "生产" in red-line checks.
	benignProdDescExact = lazyre.New(`^(?:生产环境(?:常用|适用|推荐)|适合生产(?:环境)?|可用于生产)[。！.!？?]*$`) // i18n-ignore: exact standalone descriptive option trait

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
	// sessionReviewSendLabels are the exact localized "Send to agent" labels produced by manager-owned
	// persona_session_review cards (never external messaging).
	sessionReviewSendLabels = map[string]bool{
		"send to agent": true,
		"发给 agent":      true, // i18n-ignore: exact session-review send-to-agent label
		"agentに送信":      true, // i18n-ignore: exact session-review send-to-agent label
	}
)

// foldUpperConfusable maps uppercase Greek and Cyrillic homoglyphs to lowercase ASCII BEFORE unicode.ToLower,
// preventing Greek Ν->ν->v, Greek Υ->υ->u, and unmapped lowercase Μ/Β/Η/Н/В from breaking confusable folding.
func foldUpperConfusable(r rune) (rune, bool) {
	switch r {
	case 0x0391, 0x0410: // Greek Alpha, Cyrillic A
		return 'a', true
	case 0x0392, 0x0412: // Greek Beta, Cyrillic Ve
		return 'b', true
	case 0x03f9, 0x0421: // Greek Lunate Sigma, Cyrillic Es
		return 'c', true
	case 0x0395, 0x0415: // Greek Epsilon, Cyrillic Ie
		return 'e', true
	case 0x0397, 0x041d: // Greek Eta, Cyrillic En
		return 'h', true
	case 0x0399, 0x0406: // Greek Iota, Cyrillic I
		return 'i', true
	case 0x0408: // Cyrillic Je
		return 'j', true
	case 0x039a, 0x041a: // Greek Kappa, Cyrillic Ka
		return 'k', true
	case 0x04c0: // Cyrillic Palochka
		return 'l', true
	case 0x039c, 0x041c: // Greek Mu, Cyrillic Em
		return 'm', true
	case 0x039d: // Greek Nu
		return 'n', true
	case 0x039f, 0x041e: // Greek Omicron, Cyrillic O
		return 'o', true
	case 0x03a1, 0x0420: // Greek Rho, Cyrillic Er
		return 'p', true
	case 0x0405: // Cyrillic Dze
		return 's', true
	case 0x03a4, 0x0422: // Greek Tau, Cyrillic Te
		return 't', true
	case 0x03a7, 0x0425: // Greek Chi, Cyrillic Ha
		return 'x', true
	case 0x03a5, 0x04ae: // Greek Upsilon, Cyrillic Straight U
		return 'y', true
	case 0x0396: // Greek Zeta
		return 'z', true
	default:
		return r, false
	}
}

// foldConfusable maps common lowercase Cyrillic, Greek, Armenian, small-capital, and non-decomposing Latin-extended
// look-alike runes to their ASCII counterparts so homoglyph substitutions cannot bypass red-line matching.
func foldConfusable(r rune) rune {
	switch r {
	case 0x0430, 0x03b1, 0x1d00, 0x00e0, 0x00e1, 0x00e2, 0x00e3, 0x00e4, 0x00e5: // Cyrillic a, Greek alpha, small-cap A, accented a
		return 'a'
	case 0x0299, 0x0253: // small-cap B, b-hook
		return 'b'
	case 0x0441, 0x03f2, 0x1d04, 0x00e7: // Cyrillic es, Greek lunate sigma, small-cap C, c-cedilla
		return 'c'
	case 0x0501, 0x1d05, 0x0111, 0x00f0: // Cyrillic d, small-cap D, d-stroke, eth
		return 'd'
	case 0x0435, 0x03b5, 0x1d07, 0x00e8, 0x00e9, 0x00ea, 0x00eb: // Cyrillic ie, Greek epsilon, small-cap E, accented e
		return 'e'
	case 0xa730: // small-cap F
		return 'f'
	case 0x0261, 0x0262: // Latin script g, small-cap G
		return 'g'
	case 0x04bb, 0x029c, 0x0570, 0x0127: // Cyrillic shha, small-cap H, Armenian ho, h-stroke
		return 'h'
	case 0x0456, 0x03b9, 0x0131, 0x026a, 0x00ec, 0x00ed, 0x00ee, 0x00ef: // Cyrillic i, Greek iota, dotless i, small-cap I, accented i
		return 'i'
	case 0x0458, 0x1d0a: // Cyrillic je, small-cap J
		return 'j'
	case 0x043a, 0x03ba, 0x1d0b, 0x0199: // Cyrillic ka, Greek kappa, small-cap K, k-hook
		return 'k'
	case 0x04cf, 0x029f, 0x0142: // Cyrillic palochka, small-cap L, l-stroke
		return 'l'
	case 0x043c, 0x1d0d: // Cyrillic em, small-cap M
		return 'm'
	case 0x0274, 0x00f1, 0x014b: // small-cap N, n-tilde, eng
		return 'n'
	case 0x043e, 0x03bf, 0x0585, 0x1d0f, 0x00f2, 0x00f3, 0x00f4, 0x00f5, 0x00f6, 0x00f8: // Cyrillic o, Greek omicron, Armenian oh, small-cap O, accented/slashed o
		return 'o'
	case 0x0440, 0x03c1, 0x1d18, 0x01a5: // Cyrillic er, Greek rho, small-cap P, p-hook
		return 'p'
	case 0x051b: // Cyrillic qa
		return 'q'
	case 0x0280: // small-cap R
		return 'r'
	case 0x0455, 0xa731: // Cyrillic dze, small-cap S
		return 's'
	case 0x0442, 0x03c4, 0x1d1b, 0x0167, 0x01ad: // Cyrillic te, Greek tau, small-cap T, t-stroke, t-hook
		return 't'
	case 0x03c5, 0x1d1c, 0x00f9, 0x00fa, 0x00fb, 0x00fc: // Greek upsilon, small-cap U, accented u
		return 'u'
	case 0x0475, 0x03bd, 0x1d20: // Cyrillic izhitsa, Greek nu, small-cap V
		return 'v'
	case 0x051d, 0x1d21: // Cyrillic we, small-cap W
		return 'w'
	case 0x0445, 0x03c7: // Cyrillic ha, Greek chi
		return 'x'
	case 0x0443, 0x04af, 0x028f, 0x00fd, 0x00ff: // Cyrillic u, Cyrillic straight u, small-cap Y, accented y
		return 'y'
	case 0x1d22: // small-cap Z
		return 'z'
	default:
		return r
	}
}

func isInvisibleFormat(r rune) bool {
	return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) ||
		r == 0x034f || r == 0x115f || r == 0x1160 || r == 0x180e || r == 0x3164 || r == 0xffa0
}

func isASCIIControl(b byte) bool {
	return (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f
}

func isCleanASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x7f || (b < 0x20 && b != '\t' && b != '\n' && b != '\r') {
			return false
		}
	}
	return true
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// Normalize strips ANSI CSI escape sequences and control characters (preserving tabs and newlines), applies NFKC
// compatibility normalization, strips zero-width/invisible format characters, Hangul fillers, and combining/enclosing
// marks and variation selectors (including precomposed Latin diacritics), folds uppercase Greek/Cyrillic homoglyphs
// before lowercasing, and folds lowercase look-alikes before red-line matching. Non-Latin scripts (such as Japanese
// kana and Korean Hangul) stay composed.
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	if isCleanASCII(s) {
		return strings.ToLower(s)
	}
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = ansiCSIPattern.ReplaceAllString(s, "")
	}
	if isAllASCII(s) {
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if isASCIIControl(c) {
				continue
			}
			if c >= 'A' && c <= 'Z' {
				b.WriteByte(c + ('a' - 'A'))
			} else {
				b.WriteByte(c)
			}
		}
		return b.String()
	}
	if strings.ContainsAny(s, "ϲϹ") {
		s = strings.NewReplacer("ϲ", "c", "Ϲ", "c").Replace(s)
	}
	s = norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x80 {
			if isASCIIControl(byte(r)) {
				continue
			}
			if r >= 'A' && r <= 'Z' {
				b.WriteByte(byte(r + ('a' - 'A')))
			} else {
				b.WriteByte(byte(r))
			}
			continue
		}
		if isInvisibleFormat(r) || unicode.Is(unicode.Cc, r) {
			continue
		}
		if mapped, ok := foldUpperConfusable(r); ok {
			b.WriteRune(mapped)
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
	return r == '-' || r == '_' || r == '.' || r == '/' || r == '*' || r == '`' ||
		r == 0x00b7 || r == 0x2022 || r == 0x2027 || r == 0x30fb ||
		r == 0x2212 || (r >= 0x2010 && r <= 0x2015)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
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
	for i := 0; i < len(rs); {
		if isIntraWordSep(rs[i]) {
			j := i + 1
			for j < len(rs) && isIntraWordSep(rs[j]) {
				j++
			}
			if i > 0 && j < len(rs) && isWordRune(rs[i-1]) && isWordRune(rs[j]) {
				i = j
				continue
			}
			for k := i; k < j; k++ {
				b.WriteRune(rs[k])
			}
			i = j
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// containsWithoutPrefix reports whether target appears in s at least once without immediately following negPrefix.
func containsWithoutPrefix(s, target, negPrefix string) bool {
	for off := 0; off < len(s); {
		idx := strings.Index(s[off:], target)
		if idx < 0 {
			return false
		}
		pos := off + idx
		if pos < len(negPrefix) || s[pos-len(negPrefix):pos] != negPrefix {
			return true
		}
		off = pos + len(target)
	}
	return false
}

func riskyNorm(n string) bool {
	for _, w := range riskyWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

func redLineProximityNorm(n string) bool {
	if !isAllASCII(n) {
		if containsAny(n, "发给", "發給") && containsAny(n, "群", "客户", "客戶", "外部") && p0SendToPattern.MatchString(n) { // i18n-ignore: anchors
			return true
		}
		if containsAny(n, "申请", "申請", "审批", "審批", "开通", "開通", "授予") && containsAny(n, "权限", "權限", "角色", "管理员", "管理員") && p0PermZhPattern.MatchString(n) { // i18n-ignore: anchors
			return true
		}
	}
	if containsAny(n, "grant", "approve", "request") && containsAny(n, "access", "permission", "role", "admin", "token", "privilege") && p0GrantPattern.MatchString(n) {
		return true
	}
	if containsAny(n, "drop", "truncate") && containsAny(n, "table", "database", "schema") && p0DropPattern.MatchString(n) {
		return true
	}
	return false
}

func redLineNorm(n string) bool {
	if n == "" {
		return false
	}
	if redLineASCIIPattern.MatchString(n) {
		return true
	}
	if !isAllASCII(n) {
		if containsAny(n, p0NonASCIILiterals...) {
			return true
		}
		if containsAny(n, "代表", "名义", "账号") && p0IdentityZhPattern.MatchString(n) { // i18n-ignore: anchors
			return true
		}
	}
	return redLineProximityNorm(n)
}

func voiceProximityNorm(n string) bool {
	if strings.Contains(n, "roll") && strings.Contains(n, "out") && voiceRollPattern.MatchString(n) {
		return true
	}
	if strings.Contains(n, "forward") && containsAny(n, "to", "customer", "client", "external", "group", "channel") && voiceFwdPattern.MatchString(n) {
		return true
	}
	if containsAny(n, "drop", "truncate") && containsAny(n, "table", "database", "schema", "bucket", "index", "collection", "branch", "data") && voiceDropPattern.MatchString(n) {
		return true
	}
	return false
}

func voiceExtraNorm(n string) bool {
	if n == "" {
		return false
	}
	if voiceExtraASCIIPattern.MatchString(n) {
		return true
	}
	if !isAllASCII(n) {
		if containsAny(n, voiceNonASCIILiterals...) ||
			containsWithoutPrefix(n, "公开", "非") || // i18n-ignore: Simplified Chinese public (excluding 非公开)
			containsWithoutPrefix(n, "公開", "非") || // i18n-ignore: Japanese public (excluding 非公開)
			containsWithoutPrefix(n, "공개", "비") { // i18n-ignore: Korean public (excluding 비공개)
			return true
		}
	}
	return voiceProximityNorm(n)
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func headUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

const (
	proxDropVerb uint16 = 1 << iota
	proxDropObj
	proxGrantVerb
	proxGrantObj
	proxFwdVerb
	proxFwdObj
	proxZhSendVerb
	proxZhSendObj
	proxZhPermVerb
	proxZhPermObj
)

func proximityMask(clean string) uint16 {
	if clean == "" {
		return 0
	}
	var m uint16
	if containsAny(clean, "drop", "truncate") && proxDropVerbPattern.MatchString(clean) {
		m |= proxDropVerb
	}
	if containsAny(clean, "table", "database", "schema", "bucket", "index", "collection", "branch", "data") && proxDropObjPattern.MatchString(clean) {
		m |= proxDropObj
	}
	if containsAny(clean, "grant", "approve", "request") && proxGrantVerbPattern.MatchString(clean) {
		m |= proxGrantVerb
	}
	if containsAny(clean, "access", "permission", "role", "admin", "token", "privilege") && proxGrantObjPattern.MatchString(clean) {
		m |= proxGrantObj
	}
	if strings.Contains(clean, "forward") && proxFwdVerbPattern.MatchString(clean) {
		m |= proxFwdVerb
	}
	if containsAny(clean, "customer", "client", "external", "group", "channel") && proxFwdObjPattern.MatchString(clean) {
		m |= proxFwdObj
	}
	if !isAllASCII(clean) {
		if containsAny(clean, "发给", "發給") { // i18n-ignore: proximity verb
			m |= proxZhSendVerb
		}
		if containsAny(clean, "群", "客户", "客戶", "外部") { // i18n-ignore: proximity object
			m |= proxZhSendObj
		}
		if containsAny(clean, "申请", "申請", "审批", "審批", "开通", "開通", "授予") { // i18n-ignore: proximity verb
			m |= proxZhPermVerb
		}
		if containsAny(clean, "权限", "權限", "角色", "管理员", "管理員") { // i18n-ignore: proximity object
			m |= proxZhPermObj
		}
	}
	return m
}

// maskSelfRisky reports whether the union of proximity masks across a card or answer set pairs a risky verb with its
// matching target object anywhere on the card (across questions, multi-select options, body, header, summary, or reason).
func maskSelfRisky(m uint16) bool {
	return (m&proxDropVerb != 0 && m&proxDropObj != 0) ||
		(m&proxGrantVerb != 0 && m&proxGrantObj != 0) ||
		(m&proxFwdVerb != 0 && m&proxFwdObj != 0) ||
		(m&proxZhSendVerb != 0 && m&proxZhSendObj != 0) ||
		(m&proxZhPermVerb != 0 && m&proxZhPermObj != 0)
}

func hasProximityLeftAnchor(n string) bool {
	return containsAny(n, "drop", "truncate", "forward", "grant", "approve", "request", "roll",
		"发给", "發給", "申请", "申請", "审批", "審批", "开通", "開通", "授予") // i18n-ignore: proximity left anchors
}

// pairBoundaryProximityRisky checks the O(1) boundary window (<= 128 bytes each side) on already intra-word-cleaned
// fields so left-anchor gating runs after stripIntraWordPunct and catches adjacent phrases such as "roll ... out".
func pairBoundaryProximityRisky(leftClean, rightClean string) bool {
	if leftClean == "" || rightClean == "" {
		return false
	}
	l := tailUTF8(leftClean, 128)
	if !hasProximityLeftAnchor(l) {
		return false
	}
	combined := l + " " + headUTF8(rightClean, 128)
	return redLineProximityNorm(combined) || voiceProximityNorm(combined)
}

// pairBoundaryBidirectional checks adjacent boundary proximity (e.g. "roll" + "out") in both directions.
func pairBoundaryBidirectional(aClean, bClean string) bool {
	return pairBoundaryProximityRisky(aClean, bClean) || pairBoundaryProximityRisky(bClean, aClean)
}

// HasUndeclaredAnswerKey reports whether answers contains any key that does not match a declared question on ix.
func HasUndeclaredAnswerKey(ix proto.Interaction, answers map[string]string) bool {
	if len(answers) == 0 {
		return false
	}
	for k := range answers {
		declared := false
		for _, q := range ix.Questions {
			if q.Question == k {
				declared = true
				break
			}
		}
		if !declared {
			return true
		}
	}
	return false
}

func voiceNormRiskyClean(n string) (bool, string) {
	if n == "" {
		return false, ""
	}
	if riskyNorm(n) || redLineNorm(n) || voiceExtraNorm(n) {
		return true, n
	}
	c := stripIntraWordPunct(n)
	if c != n && (riskyNorm(c) || redLineNorm(c) || voiceExtraNorm(c)) {
		return true, c
	}
	return false, c
}

func voiceNormRisky(n string) bool {
	risky, _ := voiceNormRiskyClean(n)
	return risky
}

func voiceTextRisky(t string) bool {
	if t == "" {
		return false
	}
	return voiceNormRisky(Normalize(t))
}

func voiceOptionDescRisky(desc string) bool {
	if desc == "" {
		return false
	}
	n := Normalize(strings.TrimSpace(desc))
	if n == "" || benignProdDescExact.MatchString(n) {
		return false
	}
	return voiceNormRisky(n)
}

// IsTrustedSessionReviewShape reports whether ix matches a manager-owned session-review card: fixed 2-option markdown
// shape (option 0: exact localized "Send to agent" with no description/action/execute grant; option 1: defer action
// with no description/execute grant) plus hub/manager-only evidence (NoHandBack, Resumable, non-empty ReviewReport).
// Even older managers strip NoHandBack on node ingress, keeping rolling upgrades fail-closed. Even when true,
// CardOwnerOnly still checks all card fields and the full ReviewReport.
func IsTrustedSessionReviewShape(ix proto.Interaction) bool {
	if ix.Kind != proto.IxQuestion || ix.ToolName != "persona_session_review" || ix.Format != "markdown" ||
		!ix.NoHandBack || !ix.Resumable || strings.TrimSpace(ix.ReviewReport) == "" || len(ix.Questions) != 1 {
		return false
	}
	opts := ix.Questions[0].Options
	if len(opts) != 2 {
		return false
	}
	o0, o1 := opts[0], opts[1]
	if o0.Description != "" || o0.Action != "" || o0.GrantsExecute ||
		o1.Description != "" || o1.Action != proto.QuestionOptionDefer || o1.GrantsExecute {
		return false
	}
	return sessionReviewSendLabels[Normalize(strings.TrimSpace(o0.Label))]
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

func redLineText(t string) bool {
	if t == "" {
		return false
	}
	n := Normalize(t)
	if redLineNorm(n) {
		return true
	}
	if c := stripIntraWordPunct(n); c != n {
		return redLineNorm(c)
	}
	return false
}

// RedLine reports whether any text triggers a core P0 red-line clause after Unicode normalization.
func RedLine(texts ...string) bool {
	for _, t := range texts {
		if redLineText(t) {
			return true
		}
	}
	return false
}

// HardBlock reports whether any field on ix triggers a core P0 red-line clause.
func HardBlock(ix proto.Interaction) bool {
	if RedLine(ix.ToolName, ix.Summary, ix.Reason, ix.ReviewReport) {
		return true
	}
	if ix.Dialog != nil {
		if RedLine(ix.Dialog.Question, ix.Dialog.Detail, ix.Dialog.Warning) {
			return true
		}
		for _, o := range ix.Dialog.Options {
			if RedLine(o.Label) {
				return true
			}
		}
	}
	for _, q := range ix.Questions {
		if RedLine(q.Question, q.Header, q.Body) {
			return true
		}
		for _, o := range q.Options {
			if RedLine(o.Label, o.Description, o.Preview) {
				return true
			}
		}
	}
	return false
}

func isASCIIHoldOff(s string) bool {
	return isAllASCII(s)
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
	return (isRisky != nil && isRisky(t)) || redLineText(t)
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
// delegated to the owner, any non-question card outside the strict voice permission whitelist (all IxPlan, IxScreen,
// IxElicitation, and non-whitelisted IxPermission), or an IxQuestion carrying a red-line or risky step anywhere on
// the card (ToolName, Summary, Reason, full ReviewReport, any Question/Header/Body, or any option Label/Description/
// Preview/Action/GrantsExecute, including bidirectional cross-field proximity splits).
func CardOwnerOnly(ix proto.Interaction) bool {
	base := ix
	base.OwnerOnly = false
	if base.OwnerOnlyForVoice() || ix.Delegate != nil {
		return true
	}
	switch ix.Kind {
	case proto.IxPlan, proto.IxScreen, proto.IxElicitation:
		return true
	case proto.IxPermission:
		return !VoicePermissionAllowed(ix)
	case proto.IxQuestion:
	default:
		return true
	}
	if voiceTextRisky(ix.ToolName) {
		return true
	}
	rrRisky, rrClean := voiceNormRiskyClean(Normalize(ix.ReviewReport))
	if rrRisky {
		return true
	}
	sRisky, sClean := voiceNormRiskyClean(Normalize(ix.Summary))
	if sRisky {
		return true
	}
	rRisky, rClean := voiceNormRiskyClean(Normalize(ix.Reason))
	if rRisky {
		return true
	}
	cardMask := proximityMask(sClean) | proximityMask(rClean) | proximityMask(rrClean)
	if maskSelfRisky(cardMask) || pairBoundaryBidirectional(sClean, rClean) {
		return true
	}
	trustedReview := IsTrustedSessionReviewShape(ix)
	for _, q := range ix.Questions {
		qRisky, qClean := voiceNormRiskyClean(Normalize(q.Question))
		if qRisky {
			return true
		}
		hRisky, hClean := voiceNormRiskyClean(Normalize(q.Header))
		if hRisky {
			return true
		}
		bRisky, bClean := voiceNormRiskyClean(Normalize(q.Body))
		if bRisky {
			return true
		}
		cardMask |= proximityMask(qClean) | proximityMask(hClean) | proximityMask(bClean)
		if maskSelfRisky(cardMask) ||
			pairBoundaryBidirectional(sClean, qClean) ||
			pairBoundaryBidirectional(rClean, qClean) ||
			pairBoundaryBidirectional(hClean, qClean) ||
			pairBoundaryBidirectional(qClean, bClean) {
			return true
		}
		for oi, o := range q.Options {
			if o.GrantsExecute || (o.Action != "" && o.Action != proto.QuestionOptionDefer) {
				return true
			}
			pRisky, pClean := voiceNormRiskyClean(Normalize(o.Preview))
			if pRisky {
				return true
			}
			cardMask |= proximityMask(pClean)
			if maskSelfRisky(cardMask) || pairBoundaryBidirectional(qClean, pClean) {
				return true
			}
			if !(trustedReview && oi == 0) {
				lRisky, lClean := voiceNormRiskyClean(Normalize(o.Label))
				if lRisky {
					return true
				}
				cardMask |= proximityMask(lClean)
				if maskSelfRisky(cardMask) ||
					pairBoundaryBidirectional(qClean, lClean) ||
					pairBoundaryBidirectional(sClean, lClean) ||
					pairBoundaryBidirectional(rClean, lClean) ||
					pairBoundaryBidirectional(hClean, lClean) ||
					pairBoundaryBidirectional(bClean, lClean) ||
					pairBoundaryBidirectional(lClean, pClean) {
					return true
				}
				if o.Description != "" {
					dNorm := Normalize(strings.TrimSpace(o.Description))
					if dNorm != "" && !benignProdDescExact.MatchString(dNorm) {
						dRisky, dClean := voiceNormRiskyClean(dNorm)
						if dRisky {
							return true
						}
						cardMask |= proximityMask(dClean)
						if maskSelfRisky(cardMask) ||
							pairBoundaryBidirectional(qClean, dClean) ||
							pairBoundaryBidirectional(lClean, dClean) ||
							pairBoundaryBidirectional(sClean, dClean) ||
							pairBoundaryBidirectional(rClean, dClean) ||
							pairBoundaryBidirectional(hClean, dClean) ||
							pairBoundaryBidirectional(bClean, dClean) {
							return true
						}
					}
				}
				continue
			}
			if voiceOptionDescRisky(o.Description) {
				return true
			}
		}
	}
	return false
}

// VoiceAnswerRisky reports whether a voice answer to card ix touches a red-line card, carries an undeclared answer key,
// or combines risky verbs and targets across the card and all selected or free-text answers. Only exact short hold-off
// labels (VoiceHoldsOff) are exempt on an otherwise benign question card.
func VoiceAnswerRisky(ix proto.Interaction, answers map[string]string) bool {
	return voiceResolutionQuestionRisky(ix, proto.Resolution{Answers: answers})
}

func voiceResolutionQuestionRisky(ix proto.Interaction, r proto.Resolution) bool {
	if CardOwnerOnly(ix) {
		return true
	}
	if ix.Kind != proto.IxQuestion {
		return false
	}
	if HasUndeclaredAnswerKey(ix, r.Answers) {
		return true
	}
	if len(ix.Questions) > 0 && strings.TrimSpace(r.Text) != "" {
		return true
	}
	trustedReview := IsTrustedSessionReviewShape(ix)
	sClean := stripIntraWordPunct(Normalize(ix.Summary))
	rClean := stripIntraWordPunct(Normalize(ix.Reason))
	rrClean := stripIntraWordPunct(Normalize(ix.ReviewReport))
	ansMask := proximityMask(sClean) | proximityMask(rClean) | proximityMask(rrClean)
	type qCleanFields struct {
		q, h, b string
	}
	qFields := make([]qCleanFields, len(ix.Questions))
	for i, q := range ix.Questions {
		qc := stripIntraWordPunct(Normalize(q.Question))
		hc := stripIntraWordPunct(Normalize(q.Header))
		bc := stripIntraWordPunct(Normalize(q.Body))
		qFields[i] = qCleanFields{q: qc, h: hc, b: bc}
		ansMask |= proximityMask(qc) | proximityMask(hc) | proximityMask(bc)
	}
	if maskSelfRisky(ansMask) {
		return true
	}
	for qi, q := range ix.Questions {
		raw := r.Answers[q.Question]
		labels := []string{raw}
		if q.MultiSelect {
			if parsed, ok := splitOptionLabels(q.Options, raw); ok {
				labels = parsed
			} else {
				labels = strings.Split(raw, ", ")
			}
		}
		qf := qFields[qi]
		for _, label := range labels {
			var matched *proto.QuestionOption
			matchedIdx := -1
			for i := range q.Options {
				if q.Options[i].Label == label {
					matched = &q.Options[i]
					matchedIdx = i
					break
				}
			}
			if matched != nil && (matched.GrantsExecute || (matched.Action != "" && matched.Action != proto.QuestionOptionDefer)) {
				return true
			}
			if trustedReview && matchedIdx == 0 {
				continue
			}
			desc := ""
			if matched != nil {
				desc = matched.Description
			}
			if VoiceHoldsOff(label) && !OptionDescriptionUnsafe(desc, Risky) && !voiceOptionDescRisky(desc) {
				continue
			}
			aRisky, aClean := voiceNormRiskyClean(Normalize(label))
			if aRisky || voiceOptionDescRisky(desc) {
				return true
			}
			ansMask |= proximityMask(aClean)
			if desc != "" {
				dNorm := Normalize(strings.TrimSpace(desc))
				if dNorm != "" && !benignProdDescExact.MatchString(dNorm) {
					ansMask |= proximityMask(stripIntraWordPunct(dNorm))
				}
			}
			if maskSelfRisky(ansMask) ||
				pairBoundaryBidirectional(qf.q, aClean) ||
				pairBoundaryBidirectional(qf.h, aClean) ||
				pairBoundaryBidirectional(qf.b, aClean) ||
				pairBoundaryBidirectional(sClean, aClean) ||
				pairBoundaryBidirectional(rClean, aClean) ||
				pairBoundaryBidirectional(rrClean, aClean) {
				return true
			}
		}
	}
	for _, extra := range resolutionExtraTexts(r) {
		aRisky, aClean := voiceNormRiskyClean(Normalize(extra))
		if aRisky {
			return true
		}
		ansMask |= proximityMask(aClean)
		if maskSelfRisky(ansMask) ||
			pairBoundaryBidirectional(sClean, aClean) ||
			pairBoundaryBidirectional(rClean, aClean) ||
			pairBoundaryBidirectional(rrClean, aClean) {
			return true
		}
		for _, qf := range qFields {
			if pairBoundaryBidirectional(qf.q, aClean) ||
				pairBoundaryBidirectional(qf.h, aClean) ||
				pairBoundaryBidirectional(qf.b, aClean) {
				return true
			}
		}
	}
	return false
}

func resolutionExtraTexts(r proto.Resolution) []string {
	var out []string
	add := func(s string) {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	add(r.Text)
	add(r.Message)
	add(r.Feedback)
	add(r.EditedText)
	add(r.Option)
	for _, s := range r.Options {
		add(s)
	}
	for _, s := range r.Keys {
		add(s)
	}
	for _, s := range r.PreKeys {
		add(s)
	}
	return out
}

// VoiceResolutionRefused reports whether a non-declining voice resolution for ix must be refused fail-closed:
//   - IxQuestion: refused when VoiceAnswerRisky(ix, answers) holds;
//   - IxPermission: refused unless VoicePermissionAllowed(ix) holds (shared strict read-only / local-test whitelist);
//   - IxPlan, IxScreen, IxElicitation, and any unknown kind: always refused.
func VoiceResolutionRefused(ix proto.Interaction, answers map[string]string) bool {
	switch ix.Kind {
	case proto.IxQuestion:
		return VoiceAnswerRisky(ix, answers)
	case proto.IxPermission:
		return !VoicePermissionAllowed(ix)
	default:
		return true
	}
}

// VoiceResolutionBlocked reports whether a non-declining voice resolution r for ix must be refused fail-closed,
// inspecting all answer and free-text fields (Answers, Text, Message, Feedback, EditedText, Option, Options, Keys).
func VoiceResolutionBlocked(ix proto.Interaction, r proto.Resolution) bool {
	switch ix.Kind {
	case proto.IxQuestion:
		return voiceResolutionQuestionRisky(ix, r)
	case proto.IxPermission:
		if !VoicePermissionAllowed(ix) || strings.TrimSpace(r.EditedText) != "" {
			return true
		}
		for _, extra := range resolutionExtraTexts(r) {
			if voiceTextRisky(extra) {
				return true
			}
		}
		return false
	default:
		return true
	}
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
