package codexsandbox

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestConfigPathsRunFromCodexHomeThenRootDownToTheFolder(t *testing.T) {
	root := string(filepath.Separator)
	user := filepath.Join(root, "home", "u")
	got := ConfigPaths(filepath.Join(user, ".codex"), filepath.Join(user, "project"))
	want := []string{
		filepath.Join(user, ".codex", "config.toml"),
		filepath.Join(root, ".codex", "config.toml"),
		filepath.Join(root, "home", ".codex", "config.toml"),
		filepath.Join(user, "project", ".codex", "config.toml"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The cases are what Codex 0.177.4's terminal start did with --add-dir <repo>/.git, each in a throwaway CODEX_HOME:
// "ends" is exit 1 within two seconds on "Error adding directories", the others kept running.
func TestTakesAddedRootsOnlyWhereCodexStartsWithWriteAccess(t *testing.T) {
	const repo, checkout = "/private/tmp/work/repo", "/private/tmp/work/main"
	trusts := func(dir string) string { return "[projects.\"" + dir + "\"]\ntrust_level = \"trusted\"\n" }
	for _, c := range []struct {
		name, mode, config string
		dirs               []string
		takes              bool
	}{
		{"read-only asked for ends", "read-only", trusts(repo), []string{repo}, false},
		{"workspace-write", "workspace-write", "", []string{repo}, true},
		{"danger-full-access", "danger-full-access", "", []string{repo}, true},
		{"no mode, folder not trusted, ends", "", "", []string{repo}, false},
		{"no mode, folder trusted", "", trusts(repo), []string{repo}, true},
		{"no mode, main checkout trusted (a subfolder, a linked worktree)", "", trusts(checkout), []string{repo, checkout}, true},
		{"no mode, folder trusted under another spelling, ends", "", trusts("/tmp/work/repo"), []string{repo}, false},
		{"no mode, only a parent folder trusted, ends", "", trusts("/private/tmp/work"), []string{repo}, false},
		{"no mode, folder marked untrusted, ends", "", "[projects.\"" + repo + "\"]\ntrust_level = \"untrusted\"\n", []string{repo}, false},
		{"no mode, not in a repository", "", trusts(repo), []string{repo, ""}, true},
		{"no mode, config that does not parse", "", "[projects\n", []string{repo}, false},
		{"unknown mode", "something-else", trusts(repo), []string{repo}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := TakesAddedRoots(c.mode, []byte(c.config), c.dirs...); got != c.takes {
				t.Fatalf("TakesAddedRoots(%q, %q, %q) = %v, want %v", c.mode, c.config, c.dirs, got, c.takes)
			}
		})
	}
}

func TestTrustedMatchesNoEmptyFolder(t *testing.T) {
	if Trusted([]byte("[projects.\"\"]\ntrust_level = \"trusted\"\n"), "") {
		t.Fatal("an empty folder name matched")
	}
}
