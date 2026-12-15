package claudeoverflow

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/osproc"
)

const pruneID = "11111111-2222-3333-4444-555555555555"

func pruningLine(typ string, extra ...string) string {
	parts := []string{`"type":"` + typ + `"`}
	for _, e := range extra {
		if e = strings.TrimSuffix(e, ","); e != "" {
			parts = append(parts, e)
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func prunePrompt(uuid, text string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`, `"message":{"role":"user","content":`+quote(text)+`}`)
}

// pruneVirtualPrompt is a user row Claude Code writes itself (a summary line, a tool note): no turn starts there.
func pruneVirtualPrompt(uuid, text string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`, `"isVirtual":true`, `"message":{"role":"user","content":`+quote(text)+`}`)
}

func pruneToolResult(uuid string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`,
		`"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}`)
}

func pruneAssistant(uuid, stopReason, content string) string {
	return pruningLine("assistant", `"uuid":"`+uuid+`"`, `"message":{"role":"assistant","model":"primary-model",`+
		stopReason+`"content":`+content+`}`)
}

func pruneSynthetic(uuid, extra, content string) string {
	return pruningLine("assistant", `"uuid":"`+uuid+`"`, extra,
		`"message":{"role":"assistant","model":"<synthetic>","content":`+content+`}`)
}

func pruneText(s string) string { return `[{"type":"text","text":` + quote(s) + `}]` }

// quote is JSON string quoting for the fixtures.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func cleanTurn(text string) []string {
	return []string{prunePrompt("u-"+text, text), pruneAssistant("a-"+text, `"stop_reason":"end_turn",`, pruneText("done "+text))}
}

func refusalTurnLines(text string) []string {
	return []string{
		prunePrompt("u-r-"+text, text),
		pruningLine("system", `"subtype":"model_refusal_no_fallback"`),
		pruneSynthetic("e-r-"+text, `"error":"invalid_request",`,
			pruneText("API Error: Opus 5.5 can't help with this. Start a new session to continue.")),
	}
}

// writePruneFile writes lines as a transcript file and returns its path.
func writePruneFile(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), pruneID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readPruneFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The exact production gateway fixture (#24951), used verbatim as a positive.
const overflowFixtureText = "prompt length 1202961 exceeds max length 1040384"

// overflowSyntheticLine is the trailing <synthetic> assistant entry carrying the overflow error text.
func overflowSyntheticLine(uuid, text string) string {
	return pruneSynthetic(uuid, `"error":"invalid_request","isApiErrorMessage":true,`, pruneText(text))
}

// overflowCompactTailLines builds records (a)-(d) that Claude Code appends after the synthetic overflow entry
// when the user already clicked a failed /compact: the queue-operation for /compact, the isMeta caveat user row,
// the non-meta <command-name>/compact</command-name> invocation row (not a prompt start), and the
// system/local_command row with the compaction stderr.
func overflowCompactTailLines() []string {
	return []string{
		pruningLine("queue-operation", `"uuid":"q-compact"`, `"operation":"enqueue","content":"/compact"`, `"timestamp":"2026-12-07T00:00:00.000Z"`),
		pruningLine("user", `"uuid":"u-caveat"`, `"isMeta":true`, `"message":{"role":"user","content":`+
			quote("<local-command-caveat>Press enter to run the command</local-command-caveat>")+`}`),
		pruningLine("user", `"uuid":"u-command"`, `"isMeta":false`, `"message":{"role":"user","content":`+
			quote("<command-name>/compact</command-name><command-message>compact</command-message><command-args></command-args>")+`}`),
		pruningLine("system", `"uuid":"s-local"`, `"subtype":"local_command"`, `"commandRun":{"command":"compact","exitCode":1}`,
			`"message":{"role":"system","content":`+
				quote("<local-command-stderr>Error during compaction: "+overflowFixtureText+"</local-command-stderr>")+`}`),
	}
}

// overflowTurnLines builds one poisoned overflow prompt turn: its queue-operation prefix, the real prompt, a
// tool step and result, the synthetic overflow entry, and optionally the failed-/compact tail.
func overflowTurnLines(tag, promptText, overflowText string, withCompactTail bool) []string {
	lines := []string{
		pruningLine("queue-operation", `"uuid":"q-ov-`+tag+`"`, `"operation":"enqueue","content":`+quote(promptText)),
		prunePrompt("u-ov-"+tag, promptText),
		pruneAssistant("a-ov-"+tag, `"stop_reason":"tool_use",`, `[{"type":"tool_use","id":"t-ov-"+tag,"name":"Bash","input":{}}]`),
		pruneToolResult("tr-ov-" + tag),
		overflowSyntheticLine("e-ov-"+tag, overflowText),
	}
	if withCompactTail {
		lines = append(lines, overflowCompactTailLines()...)
	}
	return lines
}

// cleanBoundaryMeta are the short metadata rows Claude Code writes after a clean turn's final assistant entry.
func cleanBoundaryMeta() []string {
	return []string{
		pruningLine("last-prompt", `"leafUuid":"u-one"`),
		pruningLine("cost-state", `"cost":{"total":1}`),
	}
}

func assertOverflowBackup(t *testing.T, path, original string) {
	t.Helper()
	backup := path + BackupSuffix
	if filepath.Ext(backup) != ".bak" || strings.HasSuffix(backup, ".jsonl") {
		t.Fatalf("the backup name must not be a session file: %s", backup)
	}
	st, err := os.Stat(backup)
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("the backup is %o, want 0600", st.Mode().Perm())
	}
	if got := readPruneFile(t, backup); got != original {
		t.Fatal("the backup is not the complete original transcript")
	}
}

// A clean transcript is untouched, has no backup and the predicate is false.
func TestOverflowPruneCleanTranscriptUntouched(t *testing.T) {
	path := writePruneFile(t, append(cleanTurn("one"), cleanTurn("two")...))
	before := readPruneFile(t, path)
	if HasTrailingFile(path) {
		t.Fatal("the predicate flagged a clean transcript")
	}
	pruned, hasClean, err := PruneFile(path)
	if err != nil || pruned || !hasClean {
		t.Fatalf("clean transcript: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	if got := readPruneFile(t, path); got != before {
		t.Fatalf("a clean transcript changed:\n%s", got)
	}
	if _, err := os.Stat(path + BackupSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a clean transcript was backed up: %v", err)
	}
}

// A single overflow turn behind a clean turn is cut back to the clean boundary (metadata rows included), with a
// complete 0600 backup whose name is not *.jsonl.
func TestOverflowPruneSingleTurnTruncatesToLastCleanTurn(t *testing.T) {
	clean := cleanTurn("one")
	meta := cleanBoundaryMeta()
	lines := append(append(append([]string{}, clean...), meta...), overflowTurnLines("x", "overflowing request", overflowFixtureText, false)...)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)
	if !HasTrailingFile(path) {
		t.Fatal("the predicate did not see the trailing overflow")
	}

	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("overflow turn: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	want := strings.Join(append(append([]string{}, clean...), meta...), "\n") + "\n"
	if got := readPruneFile(t, path); got != want {
		t.Fatalf("not truncated to the clean boundary:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(readPruneFile(t, path), overflowFixtureText) {
		t.Fatal("the overflow text survived truncation")
	}
	assertOverflowBackup(t, path, original)
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the truncated file's mode changed: %v %v", st, err)
	}
	if HasTrailingFile(path) {
		t.Fatal("the predicate still flags the truncated transcript")
	}
}

// The full failed-/compact tail (records a-d) is skipped with the overflow turn: the <command-name>/compact
// user row is not a prompt start, so the cut stays at the overflow turn's queue prefix.
func TestOverflowPruneSkipsFailedCompactTail(t *testing.T) {
	clean := cleanTurn("one")
	lines := append(append([]string{}, clean...), overflowTurnLines("x", "overflowing request", overflowFixtureText, true)...)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)

	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("overflow with compact tail: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	want := strings.Join(clean, "\n") + "\n"
	got := readPruneFile(t, path)
	if got != want {
		t.Fatalf("the overflow turn and compact tail were not cut to the clean turn:\n%s", got)
	}
	for _, marker := range []string{overflowFixtureText, "<command-name>/compact</command-name>", "<local-command-stderr>", "queue-operation"} {
		if strings.Contains(got, marker) {
			t.Fatalf("the pruned file still contains %q", marker)
		}
	}
	assertOverflowBackup(t, path, original)
	// The backup keeps the exact production tail shape for recovery.
	backup := readPruneFile(t, path+BackupSuffix)
	if !strings.Contains(backup, "<command-name>/compact</command-name>") || !strings.Contains(backup, overflowFixtureText) {
		t.Fatal("the backup lost the failed-compact tail or overflow entry")
	}
}

// Large payloads (beyond the old 512 KiB tail-peek window) do not break the line scan or the exact cut.
func TestOverflowPruneLargePayloads(t *testing.T) {
	big := strings.Repeat("x", 700<<10)

	t.Run("large clean turn before a small overflow tail", func(t *testing.T) {
		clean := append([]string{}, cleanTurn("head")...)
		clean = append(clean, prunePrompt("u-big", "big request"),
			pruneAssistant("a-big", `"stop_reason":"end_turn",`, pruneText(big)))
		lines := append(append([]string{}, clean...), overflowTurnLines("tail", "tail request", overflowFixtureText, false)...)
		path := writePruneFile(t, lines)
		if pruned, hasClean, err := PruneFile(path); err != nil || !pruned || !hasClean {
			t.Fatalf("large clean + overflow: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
		}
		want := strings.Join(clean, "\n") + "\n"
		if got := readPruneFile(t, path); got != want {
			t.Fatalf("large transcript did not truncate cleanly (got %d bytes, want %d)", len(got), len(want))
		}
	})

	t.Run("large tool result inside the overflow turn", func(t *testing.T) {
		clean := cleanTurn("one")
		bigResult := pruningLine("user", `"uuid":"u-big-result"`,
			`"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t-big","content":`+quote(big)+`}]}`)
		ov := []string{
			prunePrompt("u-ov-big", "request with a huge tool result"),
			pruneAssistant("a-ov-big", `"stop_reason":"tool_use",`, `[{"type":"tool_use","id":"t-big","name":"Read","input":{}}]`),
			bigResult,
			overflowSyntheticLine("e-ov-big", overflowFixtureText),
		}
		lines := append(append([]string{}, clean...), ov...)
		path := writePruneFile(t, lines)
		if !HasTrailingFile(path) {
			t.Fatal("predicate missed the overflow behind a >512KiB tool result")
		}
		if pruned, hasClean, err := PruneFile(path); err != nil || !pruned || !hasClean {
			t.Fatalf("large overflow turn: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
		}
		if got := readPruneFile(t, path); got != strings.Join(clean, "\n")+"\n" {
			t.Fatalf("the large poisoned turn was not removed exactly (len=%d)", len(got))
		}
	})
}

// Several consecutive overflow turns (the last carrying the compact tail) are removed as one poisoned run.
func TestOverflowPruneConsecutiveOverflowTurns(t *testing.T) {
	clean := cleanTurn("one")
	lines := append([]string{}, clean...)
	lines = append(lines, overflowTurnLines("two", "second", overflowFixtureText, false)...)
	lines = append(lines, overflowTurnLines("three", "third", "maximum context length is 200000 tokens", true)...)
	path := writePruneFile(t, lines)
	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("consecutive overflows: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	if got := readPruneFile(t, path); got != strings.Join(clean, "\n")+"\n" {
		t.Fatalf("not every trailing overflow turn was pruned:\n%s", got)
	}
}

// The very first prompt turn overflowed (with the compact tail): no clean turn remains, so the file is removed and
// the complete original stays in the 0600 .overflow.bak.
func TestOverflowPruneFirstTurnRemoved(t *testing.T) {
	lines := overflowTurnLines("one", "first message", overflowFixtureText, true)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)
	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || hasClean {
		t.Fatalf("first-turn overflow: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the poisoned transcript stayed: %v", err)
	}
	assertOverflowBackup(t, path, original)
}

// Other trailing synthetic errors (500/429/auth/output-limit/command-length) are not overflow: the file is
// untouched and no backup is created.
func TestOverflowPruneKeepsOtherSyntheticFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"http 500", "API Error: 500 internal server error"},
		{"http 429", "API Error: 429 Too Many Requests"},
		{"auth", "Invalid API key · Fix external API key"},
		{"output token limit", "API Error: 400 max_tokens 1000000 exceeds the maximum output token limit of 64000"},
		{"command too long", "command too long"},
		{"refusal safeguards", "API Error: Opus can't help with this. Start a new session to continue."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := append(append([]string{}, cleanTurn("one")...),
				prunePrompt("u-r", "second request"),
				overflowSyntheticLine("e-r", tc.text))
			path := writePruneFile(t, lines)
			before := readPruneFile(t, path)
			if HasTrailingFile(path) {
				t.Fatal("predicate flagged a non-overflow trailing error")
			}
			pruned, hasClean, err := PruneFile(path)
			if err != nil || pruned || !hasClean {
				t.Fatalf("other error: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
			}
			if got := readPruneFile(t, path); got != before {
				t.Fatalf("the transcript changed for %q", tc.text)
			}
			if _, err := os.Stat(path + BackupSuffix); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a non-overflow error was backed up: %v", err)
			}
		})
	}
}

// All four Claude Code local-command wrapper tags are recognized on a user string, including a leading BOM and
// surrounding whitespace; ordinary prose that merely mentions a tag is not a local command record.
func TestIsLocalCommandRecordTags(t *testing.T) {
	yes := []string{
		"<command-name>/compact</command-name>",
		"<command-name>/compact<command-message>compact</command-message></command-name>",
		"  <local-command-stderr>Error during compaction: boom</local-command-stderr>  ",
		"\ufeff<local-command-stdout>Compacted.</local-command-stdout>",
		"<local-command-caveat>Press enter to run the command</local-command-caveat>",
	}
	for _, text := range yes {
		if !IsLocalCommandRecord(text) {
			t.Errorf("IsLocalCommandRecord(%q) = false, want true", text)
		}
	}
	no := []string{
		"please compact this conversation",
		`the <command-name> tag marks a slash command in the transcript`,
		`see <local-command-stderr> handling in the docs`,
		`"<command-name>/compact</command-name>" is an example in prose`,
		"Prompt is too long",
		"<other-tag>not a local command wrapper</other-tag>",
		"",
	}
	for _, text := range no {
		if IsLocalCommandRecord(text) {
			t.Errorf("IsLocalCommandRecord(%q) = true, want false", text)
		}
	}
}

// A failed /compact can write its <local-command-stderr> (and the stdout/caveat/command wrappers) as a non-meta
// type:"user" row. Such a row must not start a new prompt turn: the trailing overflow turn is still cut back to the
// last clean turn with the whole local-command tail.
func TestOverflowPruneUserLocalCommandOutputTail(t *testing.T) {
	tags := []string{
		"<command-name>/compact</command-name><command-message>compact</command-message>",
		"<local-command-stderr>Error during compaction: " + overflowFixtureText + "</local-command-stderr>",
		"<local-command-stdout>Compacted.</local-command-stdout>",
		"<local-command-caveat>Press enter to run the command</local-command-caveat>",
	}
	for _, tag := range tags {
		t.Run(tag, func(t *testing.T) {
			clean := cleanTurn("one")
			lines := append(append([]string{}, clean...), overflowTurnLines("x", "overflowing request", overflowFixtureText, false)...)
			lines = append(lines, pruningLine("user", `"uuid":"u-local-out"`, `"isMeta":false`,
				`"message":{"role":"user","content":`+quote(tag)+`}`))
			path := writePruneFile(t, lines)
			if !HasTrailingFile(path) {
				t.Fatal("the trailing overflow was not detected with the user local-command tail")
			}
			pruned, hasClean, err := PruneFile(path)
			if err != nil || !pruned || !hasClean {
				t.Fatalf("pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
			}
			want := strings.Join(clean, "\n") + "\n"
			if got := readPruneFile(t, path); got != want {
				t.Fatalf("the user local-command row was counted as a new prompt turn or the cut was wrong:\n%s", got)
			}
		})
	}
}

// A successful compaction after the overflow writes a main-chain compact_boundary and/or an isCompactSummary row.
// That barrier clears the preceding overflow candidate: the transcript is left untouched (no truncation across the
// barrier, no backup), so a later compaction cannot remove the successful summary.
func TestOverflowPruneStopsAtSuccessfulCompactBarrier(t *testing.T) {
	clean := cleanTurn("one")
	lines := append(append([]string{}, clean...), overflowTurnLines("x", "overflowing request", overflowFixtureText, true)...)
	lines = append(lines,
		pruningLine("system", `"uuid":"s-boundary"`, `"subtype":"compact_boundary"`, `"compactMetadata":{"trigger":"manual","preTokens":42}`),
		pruningLine("user", `"uuid":"u-summary"`, `"isCompactSummary":true`,
			`"message":{"role":"user","content":`+quote("Summary of the earlier conversation.")+`}`),
	)
	path := writePruneFile(t, lines)
	before := readPruneFile(t, path)
	if HasTrailingFile(path) {
		t.Fatal("the compact barrier did not clear the trailing overflow candidate")
	}
	pruned, hasClean, err := PruneFile(path)
	if err != nil || pruned || !hasClean {
		t.Fatalf("a barrier-closed transcript must be untouched: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	if got := readPruneFile(t, path); got != before {
		t.Fatal("the barrier-closed transcript was mutated")
	}
	if _, err := os.Stat(path + BackupSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a barrier-closed transcript was backed up: %v", err)
	}

	// Either barrier marker alone is sufficient (an isCompactSummary without a boundary row).
	summaryOnly := append(append([]string{}, clean...), overflowTurnLines("y", "req", overflowFixtureText, false)...)
	summaryOnly = append(summaryOnly, pruningLine("user", `"uuid":"u-summary2"`, `"isCompactSummary":true`,
		`"message":{"role":"user","content":`+quote("another compact summary")+`}`))
	path2 := writePruneFile(t, summaryOnly)
	if HasTrailingFile(path2) {
		t.Fatal("an isCompactSummary barrier did not clear the overflow candidate")
	}
	if pruned, _, err := PruneFile(path2); err != nil || pruned {
		t.Fatalf("an isCompactSummary barrier transcript was pruned: pruned=%v err=%v", pruned, err)
	}
}

// After a successful compact barrier, a NEW overflow in a later prompt turn is still healed, but the cut stops at
// the new turn and preserves the barrier and summary (and the older history) byte-for-byte.
func TestOverflowPruneAfterBarrierCutsOnlyNewOverflow(t *testing.T) {
	clean := cleanTurn("one")
	oldOverflow := overflowTurnLines("old", "old big request", overflowFixtureText, true)
	barrier := []string{
		pruningLine("system", `"uuid":"s-boundary2"`, `"subtype":"compact_boundary"`),
		pruningLine("user", `"uuid":"u-summary3"`, `"isCompactSummary":true`,
			`"message":{"role":"user","content":`+quote("compact summary preserved")+`}`),
	}
	newOverflow := overflowTurnLines("new", "new request after compact", "maximum context length is 4096 tokens", false)
	lines := append(append(append([]string{}, clean...), oldOverflow...), barrier...)
	lines = append(lines, newOverflow...)
	path := writePruneFile(t, lines)
	if !HasTrailingFile(path) {
		t.Fatal("the post-barrier overflow was not detected")
	}
	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("post-barrier overflow: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	want := strings.Join(append(append(append([]string{}, clean...), oldOverflow...), barrier...), "\n") + "\n"
	if got := readPruneFile(t, path); got != want {
		t.Fatalf("the cut crossed the compact barrier:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	got := readPruneFile(t, path)
	if !strings.Contains(got, `"subtype":"compact_boundary"`) || !strings.Contains(got, "compact summary preserved") {
		t.Fatal("the successful compaction boundary or summary was truncated away")
	}
	if strings.Contains(got, "new request after compact") {
		t.Fatal("the new post-barrier overflow prompt survived truncation")
	}
}

// Case A (#24951 final tuning): the first round overflowed, a later /compact succeeded and wrote the main-chain
// compact_boundary + isCompactSummary barrier, and Claude auto-continued from the summary but received a synthetic
// context-overflow reply BEFORE any new user prompt. The barrier is a hard boundary: the orphan overflow must be
// modeled as a tail turn starting strictly after the summary, so the prune removes only that orphan error line
// (and what follows it), never truncates before the summary and never deletes the whole JSONL. The boundary, the
// summary and the first round's history all survive byte-for-byte.
func TestOverflowPruneBarrierOrphanOverflowBeforeNewPrompt(t *testing.T) {
	firstRound := overflowTurnLines("first", "first message that overflowed", overflowFixtureText, true)
	barrier := []string{
		pruningLine("system", `"uuid":"s-boundary-orphan"`, `"subtype":"compact_boundary"`, `"compactMetadata":{"trigger":"auto","preTokens":42}`),
		pruningLine("user", `"uuid":"u-summary-orphan"`, `"isCompactSummary":true`,
			`"message":{"role":"user","content":`+quote("Compacted summary of the first round, preserved.")+`}`),
	}
	// No new user prompt between the summary and this synthetic overflow line.
	orphanText := "This model's maximum context length is 4096 tokens. However, you requested 8208 tokens (8192 in the messages, 16 in the completion)."
	orphan := overflowSyntheticLine("e-orphan-after-summary", orphanText)
	lines := append(append(append([]string{}, firstRound...), barrier...), orphan)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)

	if !HasTrailingFile(path) {
		t.Fatal("the post-barrier orphan overflow was not detected as the trailing overflow")
	}
	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("barrier orphan overflow: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	got := readPruneFile(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the JSONL must survive a barrier-bound orphan overflow: %v", err)
	}
	for _, marker := range []string{
		`"subtype":"compact_boundary"`,
		"Compacted summary of the first round, preserved.",
		"first message that overflowed",
		overflowFixtureText, // the first round's own overflow text is behind the successful compaction and stays
	} {
		if !strings.Contains(got, marker) {
			t.Fatalf("the prune crossed the compact barrier and lost %q:\n%s", marker, got)
		}
	}
	if strings.Contains(got, orphanText) {
		t.Fatal("the orphan synthetic overflow line after the summary survived the prune")
	}
	// The cut point is strictly after the summary record: the last non-empty line of the kept file is the summary.
	tailLines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	lastLine := tailLines[len(tailLines)-1]
	if !strings.Contains(lastLine, `"isCompactSummary":true`) || !strings.Contains(lastLine, "Compacted summary") {
		t.Fatalf("the kept file does not end on the compact summary line:\n%s", lastLine)
	}
	assertOverflowBackup(t, path, original)
	if HasTrailingFile(path) {
		t.Fatal("the pruned transcript still flags a trailing overflow")
	}
}

// Case B (#24951 final tuning): after a successful compact barrier a NEW user prompt starts a fresh post-barrier
// turn that ends on a synthetic overflow (here the swapped vLLM accounting whose input share exceeds the ceiling,
// which the three-end classifier must still call context overflow). Only that new user turn is cut; the barrier,
// the summary and the first round remain complete.
func TestOverflowPruneBarrierThenNewUserOverflowCutsOnlyNewTurn(t *testing.T) {
	first := cleanTurn("first")
	barrier := []string{
		pruningLine("system", `"uuid":"s-boundary-new"`, `"subtype":"compact_boundary"`),
		pruningLine("user", `"uuid":"u-summary-new"`, `"isCompactSummary":true`,
			`"message":{"role":"user","content":`+quote("compact summary before the new question")+`}`),
	}
	newOverflowText := "This model's maximum context length is 4096 tokens. However, you requested 8208 tokens (8192 in the messages, 16 in the completion)."
	newTurn := overflowTurnLines("new", "new question after compaction", newOverflowText, false)
	lines := append(append(append([]string{}, first...), barrier...), newTurn...)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)

	if !HasTrailingFile(path) {
		t.Fatal("the post-barrier new-turn overflow was not detected")
	}
	pruned, hasClean, err := PruneFile(path)
	if err != nil || !pruned || !hasClean {
		t.Fatalf("post-barrier new turn: pruned=%v hasClean=%v err=%v", pruned, hasClean, err)
	}
	want := strings.Join(append(append([]string{}, first...), barrier...), "\n") + "\n"
	if got := readPruneFile(t, path); got != want {
		t.Fatalf("the cut did not stop at the new post-barrier turn's start:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	got := readPruneFile(t, path)
	for _, marker := range []string{`"subtype":"compact_boundary"`, "compact summary before the new question", "done first"} {
		if !strings.Contains(got, marker) {
			t.Fatalf("the barrier or earlier history was truncated away: missing %q", marker)
		}
	}
	if strings.Contains(got, "new question after compaction") || strings.Contains(got, newOverflowText) {
		t.Fatal("the new post-barrier overflow turn survived truncation")
	}
	assertOverflowBackup(t, path, original)
}

// backupOverflowFile atomically replaces a pre-existing 0644 backup: the replacement is mode 0600 and holds the
// complete current transcript, with no temp file left in the directory.
func TestOverflowBackupAtomicReplacesOldBackupWith0600(t *testing.T) {
	lines := append(append([]string{}, cleanTurn("one")...), overflowTurnLines("x", "req", overflowFixtureText, false)...)
	path := writePruneFile(t, lines)
	original := readPruneFile(t, path)
	oldBackup := path + BackupSuffix
	if err := os.WriteFile(oldBackup, []byte("stale complete old backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := backupOverflowFile(f, path); err != nil {
		_ = f.Close()
		t.Fatalf("backupOverflowFile: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(oldBackup); err != nil {
		t.Fatalf("the backup was not replaced: %v", err)
	} else if !permIs(st, 0o600) {
		t.Fatalf("the replaced backup is mode %o, want 0600", st.Mode().Perm())
	}
	if got := readPruneFile(t, oldBackup); got != original {
		t.Fatal("the replaced backup is not the complete current transcript")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".overflow-bak-") {
			t.Fatalf("a temp backup file was left behind: %s", e.Name())
		}
	}
}

// A failed backup copy (the source is a directory fd, whose reads fail) removes the temp file and leaves the
// previous backup's content and 0644 mode untouched.
func TestOverflowBackupFailureKeepsOldBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, pruneID+".jsonl")
	if err := os.WriteFile(path, []byte("transcript"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldBackup := path + BackupSuffix
	oldContent := "the previous complete backup"
	if err := os.WriteFile(oldBackup, []byte(oldContent), 0o644); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := backupOverflowFile(src, path); err == nil {
		t.Fatal("expected the directory-source copy to fail")
	}
	if got := readPruneFile(t, oldBackup); got != oldContent {
		t.Fatalf("the old backup was destroyed or overwritten on copy failure: %q", got)
	}
	st, err := os.Stat(oldBackup)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("the old backup mode changed to %o after a failed copy", st.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".overflow-bak-") {
			t.Fatalf("a temp file was left after the failed backup: %s", e.Name())
		}
	}
}

func permIs(fi os.FileInfo, want os.FileMode) bool {
	return !osproc.PosixFileMode || fi.Mode().Perm() == want
}
