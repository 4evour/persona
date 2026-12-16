package node

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/codexsandbox"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/shellcmd"
)

// Codex protects these children as read-only within each workspace-write root.
// A symlink here makes the Linux sandbox fail before any command can execute.
func guardCodexWritableSymlinks(ctx context.Context, argv, env []string, cwd, home string) error {
	if codexOnRemote(argv) {
		return nil
	}
	roots := []string{cwd}
	var overrideRoots []string
	for i := 1; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		flag, value, hasValue := strings.Cut(argv[i], "=")
		if flag == "-c" || flag == "--config" {
			if !hasValue && i+1 < len(argv) {
				i++
				value = argv[i]
			}
			if key, raw, ok := strings.Cut(value, "="); ok && strings.TrimSpace(key) == "sandbox_workspace_write.writable_roots" {
				overrideRoots = tomlPathArray(raw)
			}
			continue
		}
		if flag != "--add-dir" && flag != "--cd" && flag != "-C" {
			if codexValueFlags[flag] && !hasValue {
				i++
			}
			continue
		}
		if !hasValue && i+1 < len(argv) {
			i++
			value = argv[i]
		}
		if flag == "--add-dir" {
			roots = append(roots, value)
		} else {
			roots[0] = value
		}
	}
	effective := proto.ExpandHome(roots[0], home)
	if !filepath.IsAbs(effective) {
		effective = filepath.Join(cwd, effective)
	}
	if resolved, err := filepath.EvalSymlinks(effective); err == nil {
		effective = resolved
	}
	roots[0] = effective
	configs := codexsandbox.ConfigPaths(codexHomeIn(env, home), effective)
	reason := codexSandboxModeReason(argv, env, home, configs...)
	if reason == nil || reason.Key != "node-doctor.sandbox_codex_own" || reason.Args["mode"] != "workspace-write" {
		return nil
	}
	var configuredRoots []string
	for _, path := range configs {
		if body, err := os.ReadFile(path); err == nil {
			if parsed := codexConfigWritableRoots(string(body)); parsed != nil {
				configuredRoots = parsed
			}
		}
	}
	if overrideRoots != nil {
		configuredRoots = overrideRoots
	}
	roots = append(roots, configuredRoots...)
	for i, root := range roots {
		root = proto.ExpandHome(root, home)
		if root == "" {
			root = cwd
		}
		if !filepath.IsAbs(root) {
			root = filepath.Join(effective, root)
		}
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		roots[i] = root
	}
	return checkCodexSandboxRootLinks(ctx, roots)
}

func checkCodexSandboxRootLinks(ctx context.Context, roots []string) error {
	for _, root := range roots {
		for _, name := range []string{".aws", ".codex", ".agents", ".git"} {
			info, err := os.Lstat(filepath.Join(root, name))
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return refusal("codex_writable_symlink", i18n.T(i18n.From(ctx), "rpc-errors.codex_writable_symlink", i18n.Args{"name": name}), nil)
			}
		}
	}
	return nil
}

func (n *Node) checkCodexWritableSymlinks(ctx context.Context, launch host.Launcher, launcher string, argv []string, cwd string) error {
	env := append(os.Environ(), codexPaneEnv(launch)...)
	env = append(withoutEnv(env, []string{"CODEX_HOME"}), "CODEX_HOME="+n.codexHome())
	for len(argv) > 0 && shellcmd.AssignRe.MatchString(argv[0]) {
		key, _, _ := strings.Cut(argv[0], "=")
		env = append(withoutEnv(env, []string{key}), argv[0])
		argv = argv[1:]
	}
	if managed, ok := n.managedLauncher(launcher); ok && len(argv) >= 3 && argv[0] == n.bin && argv[1] == "launch" {
		if managed.Env != "" {
			return nil
		} // final provider environment is checked by Launch
		argv = append(append([]string{"codex"}, managed.Args...), argv[3:]...)
		if envValue(env, codexBypassEnv) == "1" {
			argv = codexBypassArgs(argv)
		}
	}
	// Use the node's scoped config home for this preflight. The native launch
	// repeats it with the shell/provider's final environment before exec.
	return guardCodexWritableSymlinks(ctx, argv, env, cwd, n.home)
}

// codexHomeIn is the Codex home of a process with env: its CODEX_HOME, or ~/.codex.
func codexHomeIn(env []string, home string) string {
	return cmp.Or(proto.ExpandHome(envValue(env, "CODEX_HOME"), home), filepath.Join(home, ".codex"))
}

// codexTakesAddedRoots reports whether the codex argv runs, started in cwd with codexHome, takes another writable root
// (--add-dir): Codex 0.177 ends at startup when one meets a read-only sandbox, whether asked for (-s, -c, a config's or
// a profile's sandbox_mode) or Codex's own where its config holds no trust decision (codexsandbox.TakesAddedRoots, #32721).
// Another program (a managed launcher, a script), a remote app-server or a configuration this cannot read keeps them.
func codexTakesAddedRoots(argv []string, codexHome, cwd, home string) bool {
	if len(argv) == 0 || filepath.Base(argv[0]) != "codex" || codexOnRemote(argv) {
		return true
	}
	cwd = codexsandbox.WorkDir(argv, cwd) // where Codex works and looks up trust: a launcher's -C / --cd (#32729)
	paths := codexsandbox.ConfigPaths(codexHome, realPath(cwd))
	reason := codexSandboxModeReason(argv, []string{"CODEX_HOME=" + codexHome}, home, paths...)
	if reason == nil || reason.Key != "node-doctor.sandbox_codex_own" && reason.Key != "node-doctor.sandbox_codex_own_default" {
		return true // full access, or a configuration this cannot read
	}
	mode, _ := reason.Args["mode"].(string)
	config, _ := os.ReadFile(paths[0]) // codexHome's, which names the folders Codex trusts
	return codexsandbox.TakesAddedRoots(mode, config, realPath(cwd), physicalGitPlace(cwd).root)
}

func codexConfigWritableRoots(body string) []string {
	inWorkspace := false
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inWorkspace = line == "[sandbox_workspace_write]"
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok && inWorkspace && strings.TrimSpace(key) == "writable_roots" {
			for j := i + 1; ; j++ {
				if roots := tomlPathArray(value); roots != nil {
					return roots
				}
				if j >= len(lines) {
					break
				}
				value += "\n" + lines[j]
			}
		}
	}
	return nil
}

// Common TOML path arrays use basic or literal strings, optionally trailing commas.
func tomlPathArray(raw string) []string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "[") {
		return nil
	}
	raw = strings.TrimSpace(raw[1:])
	paths := []string{}
	skip := func() {
		raw = strings.TrimSpace(raw)
		for strings.HasPrefix(raw, "#") {
			_, rest, ok := strings.Cut(raw, "\n")
			if !ok {
				raw = ""
				return
			}
			raw = strings.TrimSpace(rest)
		}
	}
	skip()
	for !strings.HasPrefix(raw, "]") {
		if raw == "" || raw[0] != '\'' && raw[0] != '"' {
			return nil
		}
		quote, end := raw[0], 1
		for end < len(raw) {
			if quote == '"' && raw[end] == '\\' {
				end += 2
				continue
			}
			if raw[end] == quote {
				break
			}
			end++
		}
		if end >= len(raw) {
			return nil
		}
		value, ok := tomlScalar(raw[:end+1])
		path, isString := value.(string)
		if !ok || !isString {
			return nil
		}
		paths = append(paths, path)
		raw = strings.TrimSpace(raw[end+1:])
		skip()
		if strings.HasPrefix(raw, ",") {
			raw = strings.TrimSpace(raw[1:])
			skip()
		} else if !strings.HasPrefix(raw, "]") {
			return nil
		}
	}
	return paths
}
