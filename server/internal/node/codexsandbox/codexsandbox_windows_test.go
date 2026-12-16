//go:build windows

package codexsandbox

import "testing"

// On Windows Codex writes a trusted folder's key in lower case; TakesAddedRoots must find the folder under it (#32729).
func TestTakesAddedRootsFindsCodexsLowerCaseKeyOnWindows(t *testing.T) {
	config := []byte("[projects.'c:\\users\\u\\work\\repo']\ntrust_level = \"trusted\"\n")
	if !TakesAddedRoots("", config, `C:\Users\u\work\repo`) {
		t.Fatal("a trusted folder under its lower-case key did not take added roots")
	}
}
