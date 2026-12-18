package larkxdm

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

var errLost = errors.New("the answer was lost")

// unreadableStore is a store whose every read and write fails.
type unreadableStore struct{}

func (unreadableStore) Setting(context.Context, string, any) (bool, error) { return false, errLost }
func (unreadableStore) PutSetting(context.Context, string, any) error      { return errLost }

// storeHost is testHost over another store.
type storeHost struct {
	*testHost
	st Store
}

func (h storeHost) Store() Store { return h.st }

// A visitor's start keeps the session it asks for before it is made. While it is under way a session first seen on its
// computer is suspected, one that was there (the owner's) is not, nor is one on another computer. Its end keeps the
// session it made, and an uncertain end keeps what came up meanwhile as suspected, never over one known the visitor's.
// What is kept holds across a restart; a start whose computer's sessions cannot be listed, or whose book cannot be
// kept, is not made, and a session nothing tells is suspected while the book cannot be read.
func TestVisitorStartsAreKept(t *testing.T) {
	ctx := context.Background()
	h := &testHost{store: &testStore{}}
	s := &Service{}
	s.Bind(h)
	listed := map[string]bool{"owner-agent": true}
	list := func(context.Context, string) (map[string]bool, []proto.Session) { return maps.Clone(listed), nil }
	down := &Service{}
	check := func(s *Service, machine, id, root string, suspect bool) {
		t.Helper()
		if r, sus, err := s.VisitorKept(ctx, machine, id); r != root || sus != suspect || err != nil && s != down {
			t.Errorf("VisitorKept(%s, %s) = %q, %v, %v; want %q, %v", machine, id, r, sus, err, root, suspect)
		}
	}
	changed := 0
	end, err := s.BeginStart(ctx, "mac", "full", "expected", list, func() { changed++ }, func(err error) bool { return err == errLost })
	if err != nil {
		t.Fatal(err)
	}
	check(s, "mac", "expected", "full", false)
	check(s, "mac", "owner-agent", "", false)
	check(s, "mac", "new", "", true)
	check(s, "pc", "new", "", false)
	listed["made"], listed["met"], listed["expected"] = true, true, true
	lost, none := errLost, error(nil)
	end(&proto.Session{SessionID: "made"}, &lost)
	end(&proto.Session{SessionID: "other"}, &none) // once
	if changed != 1 {
		t.Errorf("the lists were made again %d times", changed)
	}
	check(s, "mac", "made", "full", false)
	check(s, "mac", "met", "", true)
	check(s, "mac", "expected", "full", false)
	check(s, "mac", "new", "", false)
	check(s, "mac", "other", "", false)

	restarted := &Service{}
	restarted.Bind(h)
	check(restarted, "mac", "expected", "full", false)
	check(restarted, "mac", "made", "full", false)
	check(restarted, "mac", "met", "", true)
	check(restarted, "mac", "owner-agent", "", false)

	unknown := func(error) bool { return true }
	if _, err := s.BeginStart(ctx, "mac", "full", "x", func(context.Context, string) (map[string]bool, []proto.Session) { return nil, nil }, func() {}, unknown); err == nil {
		t.Error("a start whose computer's sessions could not be listed was made")
	}
	down.Bind(storeHost{h, unreadableStore{}})
	if _, err := down.BeginStart(ctx, "mac", "full", "x", list, func() {}, unknown); err == nil {
		t.Error("a start whose session could not be kept was made")
	}
	for _, root := range []string{"", Unsure} { // not a visitor's: no window, nothing kept
		end, err := down.BeginStart(ctx, "mac", root, "y", list, func() { t.Error("told of a window never opened") }, unknown)
		if end(nil, &lost); err != nil {
			t.Errorf("BeginStart(%q) = %v", root, err)
		}
	}
	if _, _, err := down.VisitorKept(ctx, "mac", "owner-agent"); err == nil {
		t.Error("an unreadable book is read as saying nothing")
	}
	s.Bind(h)
	full := &record{Key: "ou_v/oc_v", SessionID: "full", FullSession: true, At: time.Now()}
	s.larkxDMBook().records, s.larkxDMBook().loaded = map[string]*record{full.Key: full}, true
	check(s, "mac", "full", "full", false)

	if got := StartedSession(&struct {
		Session proto.Session `json:"session"`
	}{proto.Session{SessionID: "s9"}}); got != "s9" {
		t.Fatalf("StartedSession = %q", got)
	}
	if StartedSession(nil) != "" || StartedSession(func() {}) != "" {
		t.Fatal("StartedSession names a session for no answer")
	}
}
