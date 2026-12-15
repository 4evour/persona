package sysproxy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/osproc"
)

var proxyVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy"}

var macLoginShell = func() string { return "" }

func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

func withoutEnv(environ, clear []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		for _, c := range clear {
			if p, ok := strings.CutSuffix(c, "*"); ok && strings.HasPrefix(key, p) || key == c {
				return true
			}
		}
		return false
	})
}

func killGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = osproc.SessionGroupAttr()
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return osproc.StopGroup(cmd.Process.Pid, true)
	}
	cmd.WaitDelay = 2 * time.Second
}

func loginShell(ctx context.Context, script string) *exec.Cmd {
	shell := os.Getenv("SHELL")
	if shell == "" && runtime.GOOS == "darwin" {
		shell = macLoginShell()
	}
	if shell == "" {
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		} else {
			shell = "/bin/sh"
		}
	}
	flag := "-lc"
	if runtime.GOOS == "darwin" && (filepath.Base(shell) == "zsh" || filepath.Base(shell) == "bash") {
		flag = "-lic"
	}
	cmd := exec.CommandContext(ctx, shell, flag, script)
	cmd.Stdin = nil
	return cmd
}
