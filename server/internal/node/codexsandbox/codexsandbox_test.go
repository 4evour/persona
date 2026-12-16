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
		{"no mode, folder marked untrusted", "", "[projects.\"" + repo + "\"]\ntrust_level = \"untrusted\"\n", []string{repo}, true},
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

func TestDecidedMatchesNoEmptyFolder(t *testing.T) {
	if Decided([]byte("[projects.\"\"]\ntrust_level = \"trusted\"\n"), "") {
		t.Fatal("an empty folder name matched")
	}
}

// Codex 0.177.4's lookup (codex-rs/config/src/project_trust.rs, derive_permission_profile): the folder's entry before
// the main checkout's, the first entry found decides, trusted and untrusted alike start workspace-write, and on
// Windows names compare without ASCII case, with or without the \\?\ prefix (Codex writes its keys in lower case).
func TestDecidedFindsTheFolderTheWayCodexDoes(t *testing.T) {
	entry := func(dir, level string) string {
		s := "[projects.'" + dir + "']\n"
		if level != "" {
			s += "trust_level = \"" + level + "\"\n"
		}
		return s
	}
	const winRepo, winCheckout = `C:\Users\u\work\repo`, `C:\Users\u\work\main`
	for _, c := range []struct {
		name, config string
		windows      bool
		dirs         []string
		decided      bool
	}{
		{"windows, key in lower case as Codex writes it", entry(`c:\users\u\work\repo`, "trusted"), true, []string{winRepo}, true},
		{"windows, key with the extended-length prefix", entry(`\\?\C:\Users\u\work\repo`, "trusted"), true, []string{winRepo}, true},
		{"windows, main checkout in lower case", entry(`c:\users\u\work\main`, "trusted"), true, []string{winRepo, winCheckout}, true},
		{"windows, untrusted in lower case", entry(`c:\users\u\work\repo`, "untrusted"), true, []string{winRepo}, true},
		{"windows, another folder", entry(`c:\users\u\work\other`, "trusted"), true, []string{winRepo}, false},
		{"elsewhere, case matters", entry("/Users/U/work/repo", "trusted"), false, []string{"/Users/u/work/repo"}, false},
		{"folder named without a trust level wins over a trusted checkout", entry("/w/repo", "") + entry("/w/main", "trusted"), false, []string{"/w/repo", "/w/main"}, false},
		{"untrusted folder wins over an unnamed checkout", entry("/w/repo", "untrusted"), false, []string{"/w/repo", "/w/main"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := decided([]byte(c.config), c.windows, c.dirs...); got != c.decided {
				t.Fatalf("decided(%q, windows=%v, %q) = %v, want %v", c.config, c.windows, c.dirs, got, c.decided)
			}
		})
	}
}
