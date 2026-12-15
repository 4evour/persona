package gitplace

import (
	"sync"
	"time"
)

const (
	PlaceTTL   = 10 * time.Second
	PlaceLimit = 1024
	// A filesystem open can wait indefinitely for a mount or a privacy prompt.
	// Optional labels must neither hold up inventory nor accumulate readers.
	Readers           = 4
	PlaceStallAfter   = 200 * time.Millisecond
	PlaceStalledLimit = 16
)

type cacheEntry struct {
	place   Place
	at      time.Time
	pending chan struct{}
}

type Cache struct {
	mu         sync.Mutex
	entries    map[string]*cacheEntry
	active     int
	stalled    int
	stallAfter time.Duration // 0 uses PlaceStallAfter
	read       func(string) Place
}

var Places = NewCache(Physical)

// Dirs is a directory's physical path (realPath), kept in a Place's root, through the same cache: a host
// names its project's root on every list, and resolving a path can wait on a mount as reading a .git can.
var Dirs = NewCache(func(dir string) Place { return Place{root: realPath(dir)} })

func NewCache(read func(string) Place) *Cache {
	return &Cache{entries: make(map[string]*cacheEntry), read: read}
}

// peek returns the last completed labels for cwd, however old, and never starts a read (#29180).
func (c *Cache) Peek(cwd string) Place {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[cwd]; e != nil {
		return e.place
	}
	return Place{}
}

// lookup returns the last completed labels immediately. A cold or stale lookup
// refreshes in the background; session discovery and busy state never depend on
// a successful metadata read. Pending entries are never evicted or duplicated.
func (c *Cache) Lookup(cwd string) Place {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[cwd]
	if e != nil && (e.pending != nil || time.Since(e.at) < PlaceTTL) {
		return e.place
	}
	if c.active >= Readers {
		if e != nil {
			return e.place
		}
		return Place{}
	}
	if e == nil {
		if len(c.entries) >= PlaceLimit {
			var oldest string
			var at time.Time
			for key, entry := range c.entries {
				if entry.pending == nil && (at.IsZero() || entry.at.Before(at)) {
					oldest, at = key, entry.at
				}
			}
			if oldest != "" {
				delete(c.entries, oldest)
			}
		}
		e = &cacheEntry{}
		c.entries[cwd] = e
	}
	e.pending = make(chan struct{})
	c.active++
	stallAfter := c.stallAfter
	if stallAfter <= 0 {
		stallAfter = PlaceStallAfter
	}
	go func() {
		var p Place
		var done, stalled bool
		timer := time.AfterFunc(stallAfter, func() {
			c.mu.Lock()
			if !done && !stalled && c.stalled < PlaceStalledLimit {
				stalled = true
				c.active--
				c.stalled++
			}
			c.mu.Unlock()
		})
		defer func() {
			timer.Stop()
			c.mu.Lock()
			done = true
			e.place, e.at = p, time.Now()
			close(e.pending)
			e.pending = nil
			if stalled {
				c.stalled--
			} else {
				c.active--
			}
			c.mu.Unlock()
		}()
		p = c.read(cwd)
	}()
	return e.place
}

// EntryCount returns the number of cached entries (for tests).
func (c *Cache) EntryCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// SetEntryForTest inserts a cached entry with an explicit timestamp (for tests).
func (c *Cache) SetEntryForTest(cwd string, p Place, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*cacheEntry{}
	}
	c.entries[cwd] = &cacheEntry{place: p, at: at}
}

// EntryTimeForTest updates an existing cached entry timestamp (for tests).
func (c *Cache) EntryTimeForTest(cwd string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[cwd]; e != nil {
		e.at = at
	}
}

// PendingForTest returns the pending refresh channel for cwd, if any (for tests).
func (c *Cache) PendingForTest(cwd string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[cwd]; e != nil {
		return e.pending
	}
	return nil
}

// ActiveAndPendingForTest returns the active+stalled reader count and pending entry count (for tests).
func (c *Cache) ActiveAndPendingForTest() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := 0
	for _, e := range c.entries {
		if e.pending != nil {
			pending++
		}
	}
	return c.active + c.stalled, pending
}
