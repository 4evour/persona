package gitplace

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitPlaceBlockedReadsAreBounded(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, Readers)
	var calls atomic.Int32
	c := NewCache(func(string) Place {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return Place{branch: "main"}
	})
	defer func() {
		close(release)
		for i := range Readers {
			awaitGitPlace(t, c, fmt.Sprint(i))
		}
	}()
	for i := range Readers {
		c.Lookup(fmt.Sprint(i))
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("reader did not start")
		}
	}
	for i := range PlaceLimit * 2 {
		c.Lookup(fmt.Sprint(i))
	}
	if got := calls.Load(); got != Readers {
		t.Fatalf("started %d readers", got)
	}
	if len(c.entries) != Readers {
		t.Fatalf("unbounded pending entries: %d", len(c.entries))
	}
}

func TestGitPlaceRefreshRetainsLabelsAndRecovers(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	var calls atomic.Int32
	c := NewCache(func(string) Place {
		if calls.Add(1) == 1 {
			return Place{branch: "main"}
		}
		entered <- struct{}{}
		<-release
		return Place{branch: "topic"}
	})
	if got := awaitGitPlace(t, c, "/repo"); got.branch != "main" {
		t.Fatal(got)
	}
	c.mu.Lock()
	c.entries["/repo"].at = time.Now().Add(-PlaceTTL)
	c.mu.Unlock()
	if got := c.Lookup("/repo"); got.branch != "main" {
		t.Fatal(got)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	for range 100 {
		if got := c.Lookup("/repo"); got.branch != "main" {
			t.Fatal(got)
		}
	}
	close(release)
	if got := awaitGitPlace(t, c, "/repo"); got.branch != "topic" {
		t.Fatal(got)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("duplicate refresh: %d", got)
	}
}

func TestGitPlaceCacheBoundsCompletedEntries(t *testing.T) {
	c := NewCache(func(string) Place { return Place{} })
	for i := range PlaceLimit + 2 {
		awaitGitPlace(t, c, fmt.Sprint(i))
	}
	if len(c.entries) != PlaceLimit {
		t.Fatalf("entries: %d", len(c.entries))
	}
}
