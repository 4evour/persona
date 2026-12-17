package cardredline

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// The hub bounds a glob's braces before expanding them: its length, its brace groups ("{a}" counts) and its names. A
// glob past a bound stays on screen at once, so a few kilobytes cannot make the hub build megabytes of names.
func TestGlobNamesHiddenIsBoundedBeforeExpanding(t *testing.T) {
	names := make([]string, 64)
	for i := range names {
		names[i] = fmt.Sprintf("x%d", i)
	}
	amplified := strings.Repeat("{a}", 2000) + "{" + strings.Join(names, ",") + "}"
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	hidden := globNamesHidden(amplified)
	runtime.ReadMemStats(&after)
	if !hidden {
		t.Errorf("a %d-byte glob of 2001 brace groups was expanded and found visible; want it kept on screen", len(amplified))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 8<<20 {
		t.Errorf("checking a %d-byte glob allocated %d bytes, want under 8 MiB", len(amplified), alloc)
	}
}
