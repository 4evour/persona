package kb

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateSearchIndexDedupsMetadataOnlyRewrites(t *testing.T) {
	e := indexArchive(t)
	updateIndex(t, e)
	rel := "chats/lark-c0/messages/2026-03-01.md"
	raw, err := os.ReadFile(filepath.Join(e.Store.Dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}

	// The same bytes with a new mtime: read for the digest, but do not tokenize or publish another index entry.
	writeOld(t, e, rel, string(raw), 50*time.Minute)
	stats := updateIndex(t, e)
	if stats.Unchanged != 1 || stats.Read != 0 {
		t.Fatalf("metadata-only rewrite: read=%d unchanged=%d, want 0 and 1", stats.Read, stats.Unchanged)
	}
	// The replacement carries the new mtime/size; preserving only the old document would leave search filtering
	// unable to use it for the rewritten file.
	st := statFile(filepath.Join(e.Store.Dir, filepath.FromSlash(rel)))
	snap := e.Store.search.current()
	if ld := snap.log[rel]; ld != nil {
		if ld.mod != st.mod || ld.size != st.size {
			t.Fatalf("log stat was not refreshed: doc=%+v disk=%+v", ld.segDoc, st)
		}
	} else if r, ok := snap.where[rel]; !ok || r.mod != st.mod || r.size != st.size {
		t.Fatalf("segment stat was not refreshed: ref=%+v present=%v disk=%+v", r, ok, st)
	}

	// A second rewrite at another mtime is also recognized; the remembered stat only avoids a redundant look.
	writeOld(t, e, rel, string(raw), 40*time.Minute)
	stats = updateIndex(t, e)
	if stats.Unchanged != 1 || stats.Read != 0 {
		t.Fatalf("repeated metadata-only rewrite: read=%d unchanged=%d", stats.Read, stats.Unchanged)
	}

	writeOld(t, e, rel, "# 2026-03-01\n- 09:00 someone: genuinely different indexed text\n", 30*time.Minute)
	stats = updateIndex(t, e)
	if stats.Read != 1 {
		t.Fatalf("substantive rewrite read=%d, want 1", stats.Read)
	}
}
