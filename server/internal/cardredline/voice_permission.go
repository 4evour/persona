package cardredline

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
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
//   - VoicePermissionReadOnly: manager-verified ReadOnlyCommand, or workspace-scoped Read/Grep/Glob/LS with no
//     parent traversal or hidden dot-file segments;
//   - VoicePermissionLocalTest: strictly character-allowlisted and argv-parsed `go test` (safe flags + in-workspace
//     package paths) or zero-argument `npm test` / `make test` / `cargo test`;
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
		if cmd, ok := extractStrictShellCommand(ix.ToolInput); ok && IsSafeLocalTestCommand(cmd) {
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

// parseStrictToolInputObject decodes a top-level JSON object strictly (aligned with shellread.InputCommand): invalid
// JSON, non-object JSON, duplicate or case-colliding keys, and trailing tokens all fail closed.
func parseStrictToolInputObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	seen := make(map[string]struct{})
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok {
			return nil, false
		}
		lower := strings.ToLower(name)
		if _, dup := seen[lower]; dup {
			return nil, false
		}
		seen[lower] = struct{}{}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		fields[name] = value
	}
	endTok, err := d.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

// extractStrictShellCommand extracts a single unambiguous string command from a shell ToolInput object, rejecting
// invalid/non-object JSON, duplicate keys, both command and cmd together, case-variant command keys, and execution
// override fields such as env, shell, cwd, workdir, script, commandline, args, or stdin.
func extractStrictShellCommand(raw json.RawMessage) (string, bool) {
	fields, ok := parseStrictToolInputObject(raw)
	if !ok {
		return "", false
	}
	var cmd string
	found := false
	for name, val := range fields {
		switch strings.ToLower(name) {
		case "env", "shell", "cwd", "workdir", "working_directory", "workingdir", "dir",
			"commandline", "script", "args", "argv", "stdin", "input":
			return "", false
		case "command", "cmd":
			if found || (name != "command" && name != "cmd") {
				return "", false
			}
			var s string
			if json.Unmarshal(val, &s) != nil {
				return "", false
			}
			s = strings.TrimSpace(s)
			if s == "" {
				return "", false
			}
			cmd, found = s, true
		}
	}
	return cmd, found
}

// ExtractToolInputField returns the first non-empty trimmed string field among keys in raw JSON tool input.
func ExtractToolInputField(raw json.RawMessage, keys ...string) string {
	fields, ok := parseStrictToolInputObject(raw)
	if !ok {
		return ""
	}
	for _, k := range keys {
		val, exists := fields[k]
		if !exists {
			continue
		}
		var s string
		if json.Unmarshal(val, &s) == nil && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// ExtractToolPath extracts a file or directory path from a permission card's ToolInput.
func ExtractToolPath(raw json.RawMessage) string {
	return ExtractToolInputField(raw, "file_path", "path", "notebook_path")
}

// ExtractToolCommand extracts a shell command string strictly from a permission card's ToolInput.
func ExtractToolCommand(raw json.RawMessage) string {
	cmd, _ := extractStrictShellCommand(raw)
	return cmd
}

// PathWithinWorkspace ensures target stays inside cwd without ".." traversal or escaping the workspace.
func PathWithinWorkspace(cwd, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsRune(target, '\x00') {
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
// any path or glob/pattern field, never smuggle duplicate/non-string keys, and never auto-read hidden dot-files.
func IsSafeReadOnlyToolInput(cwd string, raw json.RawMessage) bool {
	return isSafeReadOnlyToolInputFor("", cwd, raw)
}

func isSafeReadOnlyToolInputFor(tool, cwd string, raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return tool != "read"
	}
	fields, ok := parseStrictToolInputObject(raw)
	if !ok {
		return false
	}
	hasPath := false
	for name, val := range fields {
		switch strings.ToLower(name) {
		case "file_path", "path", "notebook_path", "filepath", "dir", "directory",
			"cwd", "workdir", "working_directory", "workingdir", "root", "target", "file":
			var p string
			if json.Unmarshal(val, &p) != nil {
				return false
			}
			p = strings.TrimSpace(p)
			if p != "" {
				if !PathWithinWorkspace(cwd, p) || hasDotSegment(cwd, p) {
					return false
				}
				hasPath = true
			}
		case "pattern", "glob", "include", "path_glob", "file_glob":
			var pat string
			if json.Unmarshal(val, &pat) != nil {
				return false
			}
			pat = strings.TrimSpace(pat)
			if pat != "" {
				if strings.HasPrefix(pat, "/") || strings.HasPrefix(pat, "~") || filepath.IsAbs(pat) ||
					pat == ".." || strings.Contains(pat, "..") || strings.ContainsRune(pat, '\x00') ||
					patternHasDotSegment(pat) {
					return false
				}
			}
		}
	}
	if tool == "read" && !hasPath {
		return false
	}
	return true
}

func patternHasDotSegment(pat string) bool {
	norm := strings.ReplaceAll(pat, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if strings.HasPrefix(seg, ".") || strings.Contains(seg, "{.") || strings.Contains(seg, ",.") {
			return true
		}
	}
	return false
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

func isSafeGoTestPackageArg(pkg string) bool {
	if pkg == "" || strings.ContainsAny(pkg, "\\\x00\n\r") || strings.HasPrefix(pkg, "/") || strings.HasPrefix(pkg, "~") || filepath.IsAbs(pkg) {
		return false
	}
	if pkg == "." || pkg == "..." || pkg == "./..." {
		return true
	}
	trimmed := strings.TrimPrefix(pkg, "./")
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return false
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if seg == "..." {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}
