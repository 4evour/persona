// Package codexsandbox reads what decides the sandbox a start of the Codex CLI gets, the way Codex reads it: the
// config.toml layers for a folder, the folders its config trusts, and whether that sandbox takes another writable root.
//
//persona:layer library
package codexsandbox

import (
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// ConfigPaths are the config.toml files Codex reads for a start in cwd, in the order they apply: codexHome's first, then
// the .codex/config.toml of each folder from the filesystem root down to cwd (codexHome's own, met on the way, once).
func ConfigPaths(codexHome, cwd string) []string {
	paths := []string{filepath.Join(codexHome, "config.toml")}
	var project []string
	for dir := cwd; dir != ""; dir = filepath.Dir(dir) {
		file := filepath.Join(dir, ".codex", "config.toml")
		if file != paths[0] {
			project = append(project, file)
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	for i := len(project) - 1; i >= 0; i-- {
		paths = append(paths, project[i])
	}
	return paths
}

// WorkDir is the folder a Codex start works in: the -C / --cd folder argv gives (Codex 0.177's
// `#[clap(long = "cd", short = 'C')]`: -C DIR, -CDIR, -C=DIR, --cd DIR, --cd=DIR), relative to cwd, else cwd. The
// values of Codex's other options that take one are skipped, so they are never read as the folder; nothing after
// "--" is an option.
func WorkDir(argv []string, cwd string) string {
	dir := ""
	for i := 1; i < len(argv); i++ {
		switch a := argv[i]; {
		case a == "--":
			i = len(argv)
		case a == "-C" || a == "--cd":
			if i+1 < len(argv) {
				i++
				dir = argv[i]
			}
		case strings.HasPrefix(a, "--cd="):
			dir = strings.TrimPrefix(a, "--cd=")
		case strings.HasPrefix(a, "-C"):
			dir = strings.TrimPrefix(strings.TrimPrefix(a, "-C"), "=")
		case slices.Contains(valueOptions, a):
			i++
		}
	}
	if dir == "" {
		return cwd
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return dir
}

// valueOptions are Codex 0.177's options written apart from the value they take.
var valueOptions = []string{"-c", "--config", "-p", "--profile", "-s", "--sandbox", "-m", "--model", "-i", "--image",
	"--local-provider", "--add-dir", "-a", "--ask-for-approval", "--remote"}

// TakesAddedRoots reports whether Codex, started in mode (its effective sandbox_mode, "" when nothing sets one), takes
// another writable root (--add-dir). workspace-write and danger-full-access do. With no mode Codex starts
// workspace-write in a folder its config holds a trust decision for (Decided) and read-only elsewhere. Read-only takes
// none: Codex 0.177 then ends at startup, exit 1, "Error adding directories: Ignoring --add-dir (…) because the
// effective permissions do not allow additional writable roots".
func TakesAddedRoots(mode string, config []byte, dirs ...string) bool {
	return takesAddedRoots(mode, config, runtime.GOOS == "windows", dirs...)
}

func takesAddedRoots(mode string, config []byte, windows bool, dirs ...string) bool {
	switch mode {
	case "workspace-write", "danger-full-access":
		return true
	case "":
		return decided(config, windows, dirs...)
	}
	return false
}

// Decided reports whether config, a config.toml, holds a trust decision for the folder: the first of dirs it names
// has [projects."<dir>"] trust_level = "trusted" or "untrusted". With no sandbox_mode either one starts Codex
// workspace-write (derive_permission_profile in Codex 0.177); a folder named without a trust_level, or not named,
// starts read-only. Codex names a folder by its physical path and looks the folder up before its repository's main
// checkout (which covers subfolders and linked worktrees), so dirs are the physical folder and then that checkout, and
// the folder's own entry wins. "" matches nothing; a config that does not parse decides nothing.
func Decided(config []byte, dirs ...string) bool {
	return decided(config, runtime.GOOS == "windows", dirs...)
}

func decided(config []byte, windows bool, dirs ...string) bool {
	var c struct {
		Projects map[string]struct {
			TrustLevel string `toml:"trust_level"`
		} `toml:"projects"`
	}
	if toml.Unmarshal(config, &c) != nil {
		return false
	}
	for _, dir := range dirs {
		if name, ok := projectName(c.Projects, dir, windows); ok {
			level := c.Projects[name].TrustLevel
			return level == "trusted" || level == "untrusted"
		}
	}
	return false
}

// projectName is the name projects holds dir under, found the way Codex finds it (project_trust.rs): elsewhere that
// very name; on Windows the name with the \\?\ prefix and then without it, ASCII letters in lower case, each tried
// as written and then against every name compared without ASCII case (the first such name in sorted order). Codex
// writes its own keys there in lower case (c:\users\…), so a folder's Windows spelling would never match them exactly.
func projectName[V any](projects map[string]V, dir string, windows bool) (string, bool) {
	if dir == "" {
		return "", false
	}
	keys := []string{dir}
	if windows {
		plain := asciiLower(strings.TrimPrefix(dir, `\\?\`))
		keys = []string{`\\?\` + plain, plain}
	}
	for _, key := range keys {
		if _, ok := projects[key]; ok {
			return key, true
		}
		if !windows {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(projects)) {
			if asciiLower(name) == key {
				return name, true
			}
		}
	}
	return "", false
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
