package cardredline

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/proto"
)

// MaxVoiceShellCommandRunes caps shell commands eligible for voice local-test approval.
const MaxVoiceShellCommandRunes = 200

// Voice permission tiers returned by ClassifyVoicePermission under the single fail-closed voice whitelist shared by
// the assistant manager (resolveOwnerOnlyRefused / CardOwnerOnly) and the voice module (classifyCallApproval).
const (
	// VoicePermissionDenied marks any permission outside the strict read-only and local-test whitelists: screen-only.
	VoicePermissionDenied = iota
	// VoicePermissionReadOnly marks manager-verified ReadOnlyCommand or workspace-scoped Read/Grep/Glob/LS.
	VoicePermissionReadOnly
	// VoicePermissionLocalTest marks strictly parsed local test commands (go test / npm test / make test / cargo test).
	VoicePermissionLocalTest
)

// ClassifyVoicePermission enforces the single fail-closed whitelist for voice approvals on IxPermission cards:
//   - VoicePermissionReadOnly: manager-verified ReadOnlyCommand, or workspace-scoped Read/Grep/Glob/LS whose
//     every input key is known and checked (isSafeReadOnlyToolInputFor);
//   - VoicePermissionLocalTest: strictly character-allowlisted and argv-parsed `go test` (safe flags + "./" workspace
//     package paths) or zero-argument `npm test` / `make test` / `cargo test`, the input's only command, run in the
//     session's directory without an environment of its own (shellToolCommand);
//   - VoicePermissionDenied: all file writes, unknown tools, MCP tools, shell commands outside the test whitelist,
//     non-permission cards, or any card carrying owner-only / screen-confirmation metadata.
func ClassifyVoicePermission(ix proto.Interaction) int {
	if ix.Kind != proto.IxPermission {
		return VoicePermissionDenied
	}
	base := ix
	base.OwnerOnly = false
	if base.OwnerOnlyForVoice() || ix.Delegate != nil ||
		len(ix.Fields) > 0 || ix.MessagePreview != nil ||
		len(ix.SenderOptions) > 0 || ix.EditableText != "" || ix.HasVoiceLintHardBlocks() {
		return VoicePermissionDenied
	}
	if ix.ReadOnlyCommand {
		return VoicePermissionReadOnly
	}
	switch tool := strings.ToLower(strings.TrimSpace(ix.ToolName)); tool {
	case "read", "grep", "glob", "ls":
		if isSafeReadOnlyToolInputFor(tool, ix.Cwd, ix.ToolInput) {
			return VoicePermissionReadOnly
		}
		return VoicePermissionDenied
	case "bash", "shell", "exec", "command":
		if cmd, ok := shellToolCommand(ix.Cwd, ix.ToolInput); ok && IsSafeLocalTestCommand(cmd) {
			return VoicePermissionLocalTest
		}
		return VoicePermissionDenied
	default:
		return VoicePermissionDenied
	}
}

// VoicePermissionAllowed reports whether ix is an IxPermission card admitted by the shared strict voice whitelist.
func VoicePermissionAllowed(ix proto.Interaction) bool {
	return ClassifyVoicePermission(ix) != VoicePermissionDenied
}

// toolInputFields maps each key spelling the voice tiers know to the field it names: Claude Code's keys, opencode's
// filePath and include, and the shell aliases runtimes use (cmd, cwd, working_directory, timeout_ms). Keys are compared
// exactly, as the runtimes read them: any other spelling ("Command", "CMD", "c_m_d", "workingDirectory",
// "dangerouslyDisableSandbox", "paths", "hidden", "absolute_path") names no field, keeps the request on screen and is
// never what the read-back speaks. Every field's own name is one of its spellings.
var toolInputFields = map[string]string{
	"command": "command", "cmd": "command",
	"workdir": "workdir", "cwd": "workdir", "working_directory": "workdir",
	"description": "description",
	"timeout":     "timeout", "timeout_ms": "timeout",
	"run_in_background": "run_in_background",
	"file_path":         "file_path", "filePath": "file_path",
	"path":          "path",
	"notebook_path": "notebook_path",
	"pattern":       "pattern",
	"glob":          "glob",
	"include":       "include",
	"type":          "type",
	"output_mode":   "output_mode",
	"-i":            "-i", "-n": "-n", "-A": "-A", "-B": "-B", "-C": "-C",
	"context":    "context",
	"multiline":  "multiline",
	"head_limit": "head_limit",
	"offset":     "offset",
	"limit":      "limit",
	"pages":      "pages",
}

type toolInput struct {
	fields  map[string]json.RawMessage
	unknown bool
}

// parseToolInput reads raw token by token, as shellread.InputCommand does: false unless raw is a single JSON object
// (not empty, null, an array or a scalar) in which no field appears twice, comparing keys once their escapes are decoded
// ("\u0063ommand" is "command") and spellings of one field as that field ("command" and "cmd", "cwd" and "workdir",
// "file_path" and "filePath"). A runtime may honour either copy of a repeated key, so neither can be checked alone.
func parseToolInput(raw json.RawMessage) (toolInput, bool) {
	if !json.Valid(raw) {
		return toolInput{}, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return toolInput{}, false
	}
	in := toolInput{fields: map[string]json.RawMessage{}}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey {
			return toolInput{}, false
		}
		var val json.RawMessage
		if d.Decode(&val) != nil {
			return toolInput{}, false
		}
		field, known := toolInputFields[key]
		if !known {
			field = key // never a field's name: every field's name is one of its spellings
		}
		if seen[field] {
			return toolInput{}, false
		}
		seen[field] = true
		if known {
			in.fields[field] = val
		} else {
			in.unknown = true
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return toolInput{}, false
	}
	if _, err := d.Token(); err != io.EOF {
		return toolInput{}, false
	}
	return in, true
}

// text is a field's string value, trimmed: "" when the field is absent or null, and false when it holds anything but a
// string.
func (in toolInput) text(field string) (string, bool) {
	val, there := in.fields[field]
	if !there {
		return "", true
	}
	var s string
	if json.Unmarshal(val, &s) != nil {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// ExtractToolCommand is the command the spoken read-back names: the field shellToolCommand checks.
func ExtractToolCommand(raw json.RawMessage) string {
	in, ok := parseToolInput(raw)
	if !ok {
		return ""
	}
	command, _ := in.text("command")
	return command
}

// ExtractToolPath is the file or directory the spoken read-back names: the first of the path fields
// isSafeReadOnlyToolInputFor checks that holds one.
func ExtractToolPath(raw json.RawMessage) string {
	in, ok := parseToolInput(raw)
	if !ok {
		return ""
	}
	for _, field := range []string{"file_path", "path", "notebook_path"} {
		if p, _ := in.text(field); p != "" {
			return p
		}
	}
	return ""
}

// What one field of a read-only tool's input holds.
const (
	readInputUnknown = iota // a field read-only tools do not take: it may name a file or change what runs
	readInputPath           // a file or directory: inside the workspace, no dot-prefixed segment
	readInputGlob           // a glob of names: every expansion inside the workspace, naming no hidden file
	readInputRegex          // Grep's pattern, a regular expression: only the outside-the-workspace checks
	readInputOption         // a flag, a count or a mode: names no file
)

// Bounds on the globs the hub expands (expandGlobBraces); a glob past any of them stays on screen.
const (
	maxGlobBytes       = 1024 // the glob's own length
	maxGlobBraceGroups = 8    // brace groups, "{a}" included
	maxGlobExpansions  = 64   // the names its braces expand to
)

// readOnlyInputField says what a field of a read-only tool's input holds (toolInputFields): Claude Code's Read, Grep,
// Glob and LS, and opencode's filePath and include.
func readOnlyInputField(tool, field string) int {
	switch field {
	case "file_path", "path", "notebook_path":
		return readInputPath
	case "glob", "include":
		return readInputGlob
	case "pattern":
		if tool == "grep" {
			return readInputRegex
		}
		return readInputGlob
	case "type", "output_mode", "-i", "-n", "-A", "-B", "-C", "context", "multiline", "head_limit", "offset", "limit", "pages":
		return readInputOption
	default:
		return readInputUnknown
	}
}

// PathWithinWorkspace ensures target stays inside cwd without ".." traversal or escaping the workspace. A path in a
// home directory ("~/secrets.txt", "~root/x", "~") is outside it: the hub would read "~" as a folder in cwd, while the
// runtime on the node expands it to the home directory. So is one that starts with a variable ("$HOME/x", "${HOME}/x"),
// in case a runtime expands it.
func PathWithinWorkspace(cwd, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" || strings.HasPrefix(target, "~") || strings.HasPrefix(target, "$") || strings.ContainsRune(target, '\x00') {
		return false
	}
	cleanTarget := filepath.Clean(target)
	if cwd == "" {
		return !filepath.IsAbs(cleanTarget) && cleanTarget != ".." && !strings.HasPrefix(cleanTarget, ".."+string(filepath.Separator))
	}
	cleanCwd := filepath.Clean(cwd)
	resolved := cleanTarget
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(cleanCwd, resolved)
	}
	rel, err := filepath.Rel(cleanCwd, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// IsSafeReadOnlyToolInput ensures read-only tools (Read, Grep, Glob, LS) stay inside cwd, never traverse outside via
// any path or glob/pattern field, never smuggle unknown/duplicate/non-string keys, and never auto-read hidden files.
func IsSafeReadOnlyToolInput(cwd string, raw json.RawMessage) bool {
	return isSafeReadOnlyToolInputFor("", cwd, raw)
}

func isSafeReadOnlyToolInputFor(tool, cwd string, raw json.RawMessage) bool {
	in, ok := parseToolInput(raw)
	if !ok || in.unknown {
		return false
	}
	hasPath := false
	for field, val := range in.fields {
		kind := readOnlyInputField(tool, field)
		switch kind {
		case readInputUnknown:
			return false
		case readInputOption:
			if !jsonScalar(val) {
				return false
			}
			continue
		}
		s, ok := in.text(field)
		if !ok {
			return false
		}
		if s == "" {
			continue
		}
		switch kind {
		case readInputPath:
			if !PathWithinWorkspace(cwd, s) || hasDotSegment(cwd, s) || windowsSpelled(s) {
				return false
			}
			hasPath = true
		case readInputGlob:
			if globLeavesWorkspace(s) || GlobNamesHidden(s) {
				return false
			}
		case readInputRegex:
			if namesOutsideWorkspace(s) {
				return false
			}
		}
	}
	if tool == "read" && !hasPath {
		return false
	}
	return true
}

// jsonScalar: raw is a string, number, boolean or null, not an object or array.
func jsonScalar(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] != '{' && raw[0] != '['
}

// namesOutsideWorkspace: a name or pattern that may reach past the workspace: absolute ("/etc/passwd"), in the home
// directory ("~/notes"), climbing out (".."), or holding a NUL. Leading spaces do not hide it (" /etc/passwd").
func namesOutsideWorkspace(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") || filepath.IsAbs(s) ||
		strings.Contains(s, "..") || strings.ContainsRune(s, '\x00')
}

// windowsSpelled: a path or glob written for a Windows computer, with a backslash or a drive ("C:\Users\me\.ssh",
// "C:/Windows"). The hub runs on macOS or Linux and cannot tell where such a name points or whether it is hidden.
func windowsSpelled(s string) bool {
	s = strings.TrimSpace(s)
	if strings.ContainsRune(s, '\\') {
		return true
	}
	return len(s) >= 2 && s[1] == ':' && (asciiAlnumRun(s[0]) == 1 || asciiAlnumRun(s[0]) == 2)
}

// globLeavesWorkspace: a brace expansion of the glob is outside the workspace (namesOutsideWorkspace), starts with a
// variable ("$HOME/x"), or is spelled for Windows (windowsSpelled). A glob the hub does not expand counts as well.
func globLeavesWorkspace(pattern string) bool {
	expansions, ok := globExpansions(pattern)
	return !ok || slices.ContainsFunc(expansions, func(p string) bool {
		return namesOutsideWorkspace(p) || strings.HasPrefix(strings.TrimSpace(p), "$") || windowsSpelled(p)
	})
}

// GlobNamesHidden reports whether a glob may name a hidden (dot-prefixed) file or directory, failing closed. Braces
// are expanded first ("{,}.env" is ".env", "**/*.{ts,tsx}" is "**/*.ts" and "**/*.tsx"), and a segment of an expansion
// counts when it starts with a dot (after trimming spaces, so "**/{README.md, .env}" is caught) or uses what the hub
// would have to evaluate the way the matcher does: a character class other than letters, digits and ranges within a-z,
// A-Z or 0-9 ("[.]env", "*[.]env", "[].]env", "[,-0]env", "[^a-z]env"), an escape ("\.env"), negation or extended-glob
// syntax ("[!a-z]env", "@(.env)"), or braces it does not expand (globExpansions).
func GlobNamesHidden(pattern string) bool {
	expansions, ok := globExpansions(pattern)
	return !ok || slices.ContainsFunc(expansions, func(p string) bool {
		return slices.ContainsFunc(strings.Split(p, "/"), globSegmentHidden)
	})
}

// globExpansions is the names a glob's braces expand to (expandGlobBraces); false for a glob with an escape, negation
// or extended-glob syntax, or with braces and character classes inside each other (classesTangleBraces).
func globExpansions(pattern string) ([]string, bool) {
	if strings.ContainsAny(pattern, `\!()|`) || classesTangleBraces(pattern) {
		return nil, false
	}
	return expandGlobBraces(pattern)
}

// classesTangleBraces: a brace inside a character class ("[a{,-}z]env"), a class inside a brace group ("{[.],a}env"),
// or a class left open.
func classesTangleBraces(pattern string) bool {
	inClass, inBraces := false, false
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case inClass:
			if c == ']' {
				inClass = false
			} else if c == '{' || c == '}' {
				return true
			}
		case c == '[' || c == ']':
			if inBraces {
				return true
			}
			inClass = c == '['
		case c == '{':
			inBraces = true
		case c == '}':
			inBraces = false
		}
	}
	return inClass
}

// expandGlobBraces expands a glob's brace alternatives, which may hold "/" and may be empty; false when a brace is
// unbalanced or nested or the glob passes a bound (maxGlobBytes, maxGlobBraceGroups, maxGlobExpansions).
func expandGlobBraces(pattern string) ([]string, bool) {
	if len(pattern) > maxGlobBytes {
		return nil, false
	}
	var parts [][]string
	groups, names := 0, 1
	for rest := pattern; ; {
		open, closing := strings.IndexByte(rest, '{'), strings.IndexByte(rest, '}')
		if open < 0 {
			if closing >= 0 {
				return nil, false
			}
			parts = append(parts, []string{rest})
			break
		}
		if closing < open || strings.IndexByte(rest[open+1:closing], '{') >= 0 {
			return nil, false
		}
		groups++
		names *= strings.Count(rest[open+1:closing], ",") + 1
		if groups > maxGlobBraceGroups || names > maxGlobExpansions {
			return nil, false
		}
		parts = append(parts, []string{rest[:open]}, strings.Split(rest[open+1:closing], ","))
		rest = rest[closing+1:]
	}
	out := []string{""}
	for _, alts := range parts {
		next := make([]string, 0, len(out)*len(alts))
		for _, prefix := range out {
			for _, alt := range alts {
				next = append(next, prefix+alt)
			}
		}
		out = next
	}
	return out, true
}

// globSegmentHidden: one segment of a brace-free glob may match a dot-prefixed name (GlobNamesHidden).
func globSegmentHidden(seg string) bool {
	if seg == "" || seg == "." || seg == "**" {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(seg), ".") {
		return true
	}
	for i := 0; i < len(seg); i++ {
		switch seg[i] {
		case '[':
			end := strings.IndexByte(seg[i+1:], ']')
			if end < 0 || !plainGlobClass(seg[i+1:i+1+end]) {
				return true
			}
			i += 1 + end
		case ']', '{', '}':
			return true
		}
	}
	return false
}

// plainGlobClass: the inside of a character class is letters, digits and ranges within a-z, A-Z or 0-9 ("a-z0-9"),
// which never match a dot; a leading "^" (negation), "]" or any other character is not plain.
func plainGlobClass(class string) bool {
	if class == "" {
		return false
	}
	for i := 0; i < len(class); i++ {
		lo := class[i]
		if asciiAlnumRun(lo) == 0 {
			return false
		}
		if i+2 < len(class) && class[i+1] == '-' {
			hi := class[i+2]
			if asciiAlnumRun(hi) != asciiAlnumRun(lo) || hi < lo {
				return false
			}
			i += 2
		}
	}
	return true
}

// asciiAlnumRun: 1 for a-z, 2 for A-Z, 3 for 0-9, 0 for any other byte.
func asciiAlnumRun(c byte) int {
	switch {
	case c >= 'a' && c <= 'z':
		return 1
	case c >= 'A' && c <= 'Z':
		return 2
	case c >= '0' && c <= '9':
		return 3
	default:
		return 0
	}
}

func hasDotSegment(cwd, target string) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(target))
	rel := cleanTarget
	if cwd != "" {
		cleanCwd := filepath.Clean(cwd)
		resolved := cleanTarget
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(cleanCwd, resolved)
		}
		r, err := filepath.Rel(cleanCwd, resolved)
		if err != nil {
			return true
		}
		rel = r
	}
	if rel == "." {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg != "" && seg != "." && strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// shellToolCommand is the one command a shell permission's input runs, and false when the input could make it run
// anything else or anywhere else than the read-back says (ExtractToolCommand reads the same field): an input
// parseToolInput refuses (so not both "command" and "cmd"), no command, a working directory other than the session's
// (cwd), or any field other than a description, a timeout or running in the background.
func shellToolCommand(cwd string, raw json.RawMessage) (string, bool) {
	in, ok := parseToolInput(raw)
	if !ok || in.unknown {
		return "", false
	}
	command, ok := in.text("command")
	if !ok || command == "" {
		return "", false
	}
	for field, val := range in.fields {
		switch field {
		case "command":
		case "workdir":
			dir, ok := in.text(field)
			if !ok || dir != "" && (cwd == "" || filepath.Clean(dir) != filepath.Clean(cwd)) {
				return "", false
			}
		case "description", "timeout", "run_in_background":
			if !jsonScalar(val) {
				return "", false
			}
		default:
			return "", false
		}
	}
	return command, true
}

// IsSafeLocalTestCommand validates the raw command string against a strict ASCII allowlist ([A-Za-z0-9 ._/=:-]) so
// shells cannot perform brace, glob, tilde, quote, variable, comment, or escape expansion, then applies the exact
// local-test argv whitelist.
func IsSafeLocalTestCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || utf8.RuneCountInString(cmd) > MaxVoiceShellCommandRunes {
		return false
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isAllowedPunct := c == ' ' || c == '.' || c == '_' || c == '/' || c == '=' || c == ':' || c == '-'
		if !isAlphaNum && !isAllowedPunct {
			return false
		}
	}
	return matchesLocalTestArgv(strings.Fields(cmd))
}

func matchesLocalTestArgv(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	switch argv[0] {
	case "npm", "make", "cargo":
		return len(argv) == 2 && argv[1] == "test"
	case "go":
		if argv[1] != "test" {
			return false
		}
		return matchGoTestArgs(argv[2:])
	default:
		return false
	}
}

func matchGoTestArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || strings.HasPrefix(a, "--") {
			return false
		}
		if strings.HasPrefix(a, "-") {
			name, val, hasEq := strings.Cut(a, "=")
			switch name {
			case "-v", "-race", "-short", "-cover":
				if hasEq {
					return false
				}
			case "-run", "-count", "-timeout":
				if !hasEq {
					if i+1 >= len(args) {
						return false
					}
					i++
					val = args[i]
				}
				if !validGoTestFlagValue(name, val) {
					return false
				}
			default:
				return false
			}
			continue
		}
		if !isSafeGoTestPackageArg(a) {
			return false
		}
	}
	return true
}

func validGoTestFlagValue(name, val string) bool {
	if val == "" || strings.ContainsAny(val, "/\\\x00\n\r") || strings.Contains(val, "..") {
		return false
	}
	switch name {
	case "-count":
		n, err := strconv.Atoi(val)
		return err == nil && n >= 1 && n <= 100
	case "-timeout":
		d, err := time.ParseDuration(val)
		return err == nil && d > 0 && d <= time.Hour
	case "-run":
		return !strings.HasPrefix(val, "-")
	default:
		return false
	}
}

// isSafeGoTestPackageArg accepts only workspace-relative package paths: ".", "./..." and "./" paths without empty,
// "..", or dot-prefixed segments. go test reads any other argument as an import path or a pattern ("all", "std",
// "...", "cmd/go", "internal/x", "github.com/x/y").
func isSafeGoTestPackageArg(pkg string) bool {
	if pkg == "." || pkg == "./..." {
		return true
	}
	rest, ok := strings.CutPrefix(pkg, "./")
	if !ok || rest == "" || strings.ContainsAny(rest, "\\\x00\n\r") {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg != "..." && (seg == "" || strings.HasPrefix(seg, ".")) {
			return false
		}
	}
	return true
}
