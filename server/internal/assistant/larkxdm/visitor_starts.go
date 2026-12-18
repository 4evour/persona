package larkxdm

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// A start a visitor's tree asks for (a conversation, an Agent) is told apart before anything notes where the session it
// makes came from (its origin, custody or to-do link, outward_reader.go). The session the start asks for is kept in a
// book of its own before the start is made, and the session it made when it ends, each as that visitor's. While the
// start is under way, a window on its computer takes each session first seen there since it opened for a suspected
// visitor's (Unsure), and an uncertain end (the answer was lost, so the start may have run) keeps each such session as
// suspected. A suspicion counts only for a session nothing else tells where it came from, so it never stands over the
// owner's lineage, and the owner's sessions that were there when a window opened are never suspected.

const (
	startsKey  = "assistant.larkx_dm_visitor_starts"
	startsKept = 4096 // the newest kept; a session the book stood for has its origin, custody or to-do link by then
)

// visitorStart is a session a visitor's start made (Root: whose tree) or may have (Suspect).
type visitorStart struct {
	Root    string    `json:"root"`
	Suspect bool      `json:"suspect,omitempty"`
	At      time.Time `json:"at"`
}

// startWindow is a visitor's start under way on a computer: the sessions there when it opened.
type startWindow struct{ known map[string]bool }

type visitorStarts struct {
	mu      sync.Mutex
	loaded  bool
	book    map[string]visitorStart   // by machine and session (startKey)
	windows map[string][]*startWindow // by machine
}

func startKey(machine, session string) string { return machine + "/" + session }

// BeginStart opens the window of a start root's tree asks for on canonical machine (none for no visitor's or Unsure:
// the call's own refusal keeps those from starting), first keeping expected, the session it asks for (a string; none
// else); list is the machine's sessions now (nil ids: they could not be read, and the start is not made). The function
// it returns ends the window once, as the start returned out (its answer or *proto.Session) and err: it keeps the
// session the start made, and when the start may have made one though its answer was lost (uncertain), each session
// first seen meanwhile as suspected; then changed is told, so the lists the window narrowed are made again.
func (s *Service) BeginStart(ctx context.Context, machine, root string, expected any, list func(context.Context, string) (map[string]bool, []proto.Session),
	changed func(), uncertain func(error) bool) (func(out any, err *error), error) {
	if root == "" || root == Unsure {
		return func(any, *error) {}, nil
	}
	known, _ := list(ctx, machine)
	if known == nil {
		return func(any, *error) {}, errors.New("a visitor's start waits until its computer's sessions can be listed; nothing was started")
	}
	asked, _ := expected.(string)
	if err := s.keepStarts(ctx, machine, visitorStart{Root: root}, asked); err != nil {
		return func(any, *error) {}, err
	}
	b, w := &s.starts, &startWindow{known: known}
	b.mu.Lock()
	if b.windows == nil {
		b.windows = map[string][]*startWindow{}
	}
	b.windows[machine] = append(b.windows[machine], w)
	b.mu.Unlock()
	var once sync.Once
	return func(out any, failed *error) {
		once.Do(func() {
			ctx := context.WithoutCancel(ctx)
			err := s.keepStarts(ctx, machine, visitorStart{Root: root}, StartedSession(out))
			if *failed != nil && uncertain(*failed) {
				now, _ := list(ctx, machine)
				var met []string
				for id := range now {
					if !known[id] {
						met = append(met, id)
					}
				}
				err = errors.Join(err, s.keepStarts(ctx, machine, visitorStart{Root: root, Suspect: true}, met...))
			}
			if err != nil && s.host != nil {
				s.host.Logf("larkx dm visitor start operation=keep outcome=unavailable machine_id=%s: %v", machine, err)
			}
			b.mu.Lock()
			if b.windows[machine] = slices.DeleteFunc(b.windows[machine], func(o *startWindow) bool { return o == w }); len(b.windows[machine]) == 0 {
				delete(b.windows, machine)
			}
			b.mu.Unlock()
			changed()
		})
	}, nil
}

// VisitorKept is what larkx's books keep of session on canonical machine: the root of the visitor's tree it is (a full
// session: itself; one a visitor's start made: its root), whether such a start may have made it (suspect: kept so, or
// first seen while a window on machine is open), or why the books cannot be read.
func (s *Service) VisitorKept(ctx context.Context, machine, session string) (root string, suspect bool, err error) {
	if full, err := s.FullSession(ctx, session); err != nil {
		return "", false, err
	} else if full {
		return session, false, nil
	}
	b := &s.starts
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.windows[machine] {
		suspect = suspect || !w.known[session]
	}
	if s.host == nil || s.host.Store() == nil { // no store, no book: nothing was kept (no visitor's start is made)
		return "", suspect, nil
	} else if err := b.load(ctx, s.host); err != nil {
		return "", suspect, err
	}
	switch kept := b.book[startKey(machine, session)]; {
	case kept.Suspect:
		return "", true, nil
	case kept.Root != "":
		return kept.Root, false, nil
	}
	return "", suspect, nil
}

// keepStarts keeps sessions on machine as v says, a suspected one never over one known a visitor's.
func (s *Service) keepStarts(ctx context.Context, machine string, v visitorStart, sessions ...string) error {
	sessions = slices.DeleteFunc(sessions, func(id string) bool { return id == "" })
	if len(sessions) == 0 {
		return nil
	}
	b := &s.starts
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.load(ctx, s.host); err != nil {
		return err
	}
	v.At = time.Now().UTC()
	for _, id := range sessions {
		if was, ok := b.book[startKey(machine, id)]; !ok || was.Suspect || !v.Suspect {
			b.book[startKey(machine, id)] = v
		}
	}
	if over := len(b.book) - startsKept; over > 0 {
		keys := make([]string, 0, len(b.book))
		for k := range b.book {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(x, y string) int { return b.book[x].At.Compare(b.book[y].At) })
		for _, k := range keys[:over] {
			delete(b.book, k)
		}
	}
	err := s.host.Store().PutSetting(context.WithoutCancel(ctx), startsKey, b.book)
	if err != nil {
		b.loaded = false // read again: what is saved is what holds
	}
	return err
}

// load reads the book once; b.mu is held. Without a store there is no book, and no visitor's start is kept.
func (b *visitorStarts) load(ctx context.Context, h Host) error {
	if b.loaded {
		return nil
	}
	if h == nil || h.Store() == nil {
		return errors.New("a visitor's starts are kept in the manager store, and there is none")
	}
	book := map[string]visitorStart{}
	if _, err := h.Store().Setting(ctx, startsKey, &book); err != nil {
		return err
	}
	if book == nil {
		book = map[string]visitorStart{}
	}
	b.book, b.loaded = book, true
	return nil
}

// StartedSession is the session a start made, read from out: the session a conversation's start returned
// (*proto.Session), or what a session.start answer was decoded into (a struct with the answer's "session"); "" for none.
func StartedSession(out any) string {
	if sess, ok := out.(*proto.Session); ok {
		return sess.SessionID
	}
	var answer struct {
		Session struct {
			SessionID string `json:"session_id"`
		} `json:"session"`
	}
	if raw, err := json.Marshal(out); err != nil || json.Unmarshal(raw, &answer) != nil {
		return ""
	}
	return strings.TrimSpace(answer.Session.SessionID)
}
