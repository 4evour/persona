package lcuinstall

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	installOS   = runtime.GOOS
	installArch = runtime.GOARCH
	lcuBin      = findLCU
	chatgptApp  = findChatGPT
)

func findLCU() string {
	if installOS != "darwin" && installOS != "linux" {
		return ""
	}
	var places []string
	if home, err := os.UserHomeDir(); err == nil {
		places = append(places, filepath.Join(home, ".local", "share", "lcu", "current", "bin", "lcu"))
	}
	places = append(places, "/opt/lcu/current/bin/lcu")
	for _, p := range places {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("lcu"); err == nil {
		return p
	}
	return ""
}

func findChatGPT() bool {
	path := "/usr/lib/chatgpt"
	if installOS == "darwin" {
		path = "/Applications/ChatGPT.app"
	}
	_, err := os.Stat(path)
	return err == nil
}

func lcuVersion(bin string) string {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
