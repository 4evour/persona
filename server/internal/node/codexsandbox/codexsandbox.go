// Package codexsandbox reads what decides the sandbox a start of the Codex CLI gets, the way Codex reads it: the
// config.toml layers for a folder, the folders its config trusts, and whether that sandbox takes another writable root.
//
//persona:layer library
package codexsandbox

import (
	"path/filepath"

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

// TakesAddedRoots reports whether Codex, started in mode (its effective sandbox_mode, "" when nothing sets one), takes
// another writable root (--add-dir). workspace-write and danger-full-access do. With no mode Codex starts
// workspace-write in a folder config trusts (Trusted) and read-only elsewhere. Read-only takes none: Codex 0.177 then
// ends at startup, exit 1, "Error adding directories: Ignoring --add-dir (…) because the effective permissions do not
// allow additional writable roots".
func TakesAddedRoots(mode string, config []byte, dirs ...string) bool {
	switch mode {
	case "workspace-write", "danger-full-access":
		return true
	case "":
		return Trusted(config, dirs...)
	}
	return false
}

// Trusted reports whether config, a config.toml, trusts one of dirs ([projects."<dir>"] trust_level = "trusted"). Codex
// names a folder by its physical path and trusts a repository's subfolders and linked worktrees through its main
// checkout, so dirs are the physical folder and that checkout. "" matches nothing; a config that does not parse trusts
// nothing.
func Trusted(config []byte, dirs ...string) bool {
	var c struct {
		Projects map[string]struct {
			TrustLevel string `toml:"trust_level"`
		} `toml:"projects"`
	}
	if toml.Unmarshal(config, &c) != nil {
		return false
	}
	for _, dir := range dirs {
		if dir != "" && c.Projects[dir].TrustLevel == "trusted" {
			return true
		}
	}
	return false
}
