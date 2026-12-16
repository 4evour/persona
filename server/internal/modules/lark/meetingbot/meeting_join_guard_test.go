package meetingbot

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The owner's picks and waits act only through joinsFor, read at the moment they act, and stop or drop only what that
// revokes. This reads the package's code: a new action that skips the check, in any file, fails here.

type joinFunc struct {
	file string
	decl *ast.FuncDecl
}

func joinFuncs(t *testing.T) (*token.FileSet, map[string]joinFunc) {
	t.Helper()
	fset := token.NewFileSet()
	out := map[string]joinFunc{}
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				out[name+":"+fn.Name.Name] = joinFunc{file: name, decl: fn}
			}
		}
	}
	return fset, out
}

// callsNamed are the calls in n whose callee is named name (a method or a func value).
func callsNamed(n ast.Node, name string) []*ast.CallExpr {
	var out []*ast.CallExpr
	ast.Inspect(n, func(x ast.Node) bool {
		c, ok := x.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch f := c.Fun.(type) {
		case *ast.SelectorExpr:
			if f.Sel.Name == name {
				out = append(out, c)
			}
		case *ast.Ident:
			if f.Name == name {
				out = append(out, c)
			}
		}
		return true
	})
	return out
}

// before reports whether a call named check comes in fn before pos.
func before(fn *ast.FuncDecl, check string, pos token.Pos) bool {
	for _, c := range callsNamed(fn.Body, check) {
		if c.Pos() < pos {
			return true
		}
	}
	return false
}

func TestEveryJoinActionIsChecked(t *testing.T) {
	fset, funcs := joinFuncs(t)
	// Where each action may happen, and the check that comes first there.
	actions := []struct {
		call  string
		files []string          // where it is looked for (nil: every file)
		where map[string]string // file:func -> the check that comes first ("" none: said why)
	}{
		// Asking Feishu to join a meeting the owner picked: checked first, and kept only through join's keep. An invite
		// the owner sent from inside the meeting is no pick (OnInvite checks joining is on and the invite is theirs).
		{"join", nil, map[string]string{"meeting_join.go:joinPicked": "joinsFor", "meeting_join.go:waitLoop": "joinsFor",
			"service.go:OnInvite": "MeetingsEnabled"}},
		// Telling the owner of a pick or a wait (the recording's own cards and asks are the meeting's, not a pick's).
		{"SendUser", []string{"meeting_join.go", "meeting_provider.go"}, map[string]string{
			"meeting_join.go:tellOwnerJoinFailed": "joinsFor", "meeting_provider.go:TellOwner": "expect"}},
		// Keeping a wait, a password meeting, or a pick's wait.
		{"startWaiting", nil, map[string]string{"meeting_join.go:joinPicked": "joinsFor", "meeting_join.go:loadWaiting": "revokedJoin"}},
		{"keepJoinedPassword", nil, map[string]string{"meeting_join.go:joinPicked": "joinsFor"}},
		// Writing the kept joins: all of them as they are now, or only what is revoked taken out.
		{"PutSetting", nil, map[string]string{"meeting_join.go:saveKept": "", "meeting_join.go:dropKeptRevoked": "revoked"}},
		// Ending a wait: its own loop, the owner's stop of it, one of another generation, or what is revoked.
		{"endWaiting", nil, map[string]string{"meeting_join.go:waitLoop": "", "meeting_join.go:stopWaitingJoin": "",
			"meeting_join.go:endStaleWait": "", "meeting_join.go:dropRevoked": "revoked"}},
	}
	for _, a := range actions {
		found := 0
		for key, f := range funcs {
			if a.files != nil && !slices.Contains(a.files, f.file) {
				continue
			}
			for _, c := range callsNamed(f.decl.Body, a.call) {
				if key == "meeting_join.go:"+a.call || key == "meeting_provider.go:"+a.call {
					continue
				}
				found++
				check, ok := a.where[key]
				pos := fset.Position(c.Pos())
				switch {
				case !ok:
					t.Errorf("%s: %s calls %s; only %v may, after their check", pos, f.decl.Name.Name, a.call, a.where)
				case check != "" && !before(f.decl, check, c.Pos()):
					t.Errorf("%s: %s calls %s before %s", pos, f.decl.Name.Name, a.call, check)
				}
			}
		}
		if found == 0 {
			t.Errorf("no call of %s was found: the check looks at nothing", a.call)
		}
	}

	// Every ask of Feishu for a pick or a wait carries keep, and join asks it before anything of the meeting is
	// recorded or posted.
	for _, key := range []string{"meeting_join.go:joinPicked", "meeting_join.go:waitLoop"} {
		for _, c := range callsNamed(funcs[key].decl.Body, "join") {
			if !specKeeps(c) {
				t.Errorf("%s: a join asked without keep", fset.Position(c.Pos()))
			}
		}
	}
	join := funcs["service.go:join"].decl
	keeps, launches := callsNamed(join.Body, "keep"), callsNamed(join.Body, "launchSession")
	if len(keeps) == 0 || len(launches) == 0 || keeps[0].Pos() > launches[0].Pos() {
		t.Error("join starts the meeting's recording before it asks keep")
	}
	// keep is asked again right before each thing of the meeting is begun or posted, with no call to Feishu or the
	// recordings between: the recording (uploadState), the owner's card (syncLiveCard) and the line in the meeting
	// (announce, BotMessage); join hands its keep to both.
	for _, l := range launches {
		if !passesKeep(l) {
			t.Errorf("%s: join launches the session without its keep", fset.Position(l.Pos()))
		}
	}
	for _, a := range callsNamed(join, "announce") {
		if !passesKeep(a) {
			t.Errorf("%s: join announces without its keep", fset.Position(a.Pos()))
		}
		checkKeptRightBefore(t, fset, join, a)
	}
	launch := funcs["service.go:launchSession"].decl
	for _, action := range []string{"uploadState", "syncLiveCard"} {
		calls := callsNamed(launch.Body, action)
		if len(calls) == 0 {
			t.Errorf("launchSession never calls %s: the check looks at nothing", action)
			continue
		}
		checkKeptRightBefore(t, fset, launch, calls[0])
	}
	announce := funcs["meeting_join.go:announce"].decl
	for _, c := range callsNamed(announce.Body, "BotMessage") {
		checkKeptRightBefore(t, fset, announce, c)
	}

	// A wait is kept in the waits only by startWaiting, which checks before and after.
	for key, f := range funcs {
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, lhs := range as.Lhs {
				ix, ok := lhs.(*ast.IndexExpr)
				if !ok {
					continue
				}
				if sel, ok := ix.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "waiting" && key != "meeting_join.go:startWaiting" {
					t.Errorf("%s: %s keeps a wait; only startWaiting does", fset.Position(as.Pos()), f.decl.Name.Name)
				}
			}
			return true
		})
	}
	if n := len(callsNamed(funcs["meeting_join.go:startWaiting"].decl.Body, "joinsFor")); n < 2 {
		t.Errorf("startWaiting checks %d times; it checks before and after the wait is kept", n)
	}
}

// remote are the calls that reach Feishu or the recordings (and so take time): keep is asked after them.
var remote = map[string]bool{"MeetingGet": true, "uploadState": true, "syncLiveCard": true, "openFeed": true, "Artifacts": true,
	"LiveSnapshot": true, "ActiveCaptures": true, "resolveBotOpenID": true, "ownerName": true, "BotJoin": true,
	"BotJoinByNumber": true, "BotMessage": true, "SendUser": true, "launchSession": true}

// checkKeptRightBefore fails unless fn asks keep before action, after every call of fn before action that reaches
// Feishu or the recordings (remote, or any call on a client or a capture).
func checkKeptRightBefore(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl, action *ast.CallExpr) {
	t.Helper()
	var lastKeep, lastRemote token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || c.Pos() >= action.Pos() {
			return true
		}
		name := ""
		switch f := c.Fun.(type) {
		case *ast.SelectorExpr:
			name = f.Sel.Name
			if x := receiverName(f.X); x == "client" || x == "capture" || x == "capPort" || x == "nc" || x == "mc" {
				lastRemote = max(lastRemote, c.Pos())
			}
		case *ast.Ident:
			name = f.Name
		}
		switch {
		case name == "keep":
			lastKeep = max(lastKeep, c.Pos())
		case remote[name]:
			lastRemote = max(lastRemote, c.Pos())
		}
		return true
	})
	if lastKeep == 0 || lastKeep < lastRemote {
		t.Errorf("%s: %s is not asked keep right before it (after its last call to Feishu or the recordings)",
			fset.Position(action.Pos()), fn.Name.Name)
	}
}

// receiverName is the last name of a call's receiver: client for sess.client, capPort for capPort.
func receiverName(x ast.Expr) string {
	switch r := x.(type) {
	case *ast.Ident:
		return r.Name
	case *ast.SelectorExpr:
		return r.Sel.Name
	}
	return ""
}

// passesKeep reports whether call c is given a keep (spec.keep, or keep).
func passesKeep(c *ast.CallExpr) bool {
	for _, a := range c.Args {
		switch x := a.(type) {
		case *ast.SelectorExpr:
			if x.Sel.Name == "keep" {
				return true
			}
		case *ast.Ident:
			if x.Name == "keep" {
				return true
			}
		}
	}
	return false
}

// The kept joins are taken for read only once they were read and merged, one read at a time: loadWaiting holds loadMu
// before it reads them, and loaded is set only by readKept (after the read, under loadMu) and by a start with joining
// off (dropKept, which reads nothing and keeps nothing). A save before then writes nothing (saveKept).
func TestKeptJoinsAreTakenForReadOnlyOnceRead(t *testing.T) {
	fset, funcs := joinFuncs(t)
	sets := 0
	for key, f := range funcs {
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range as.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "loaded" || i >= len(as.Rhs) {
					continue
				}
				if id, ok := as.Rhs[i].(*ast.Ident); ok && id.Name == "true" {
					sets++
					if key != "meeting_join.go:readKept" && key != "meeting_join.go:dropKept" {
						t.Errorf("%s: %s takes the kept joins for read; only readKept (after the read) and dropKept do",
							fset.Position(as.Pos()), f.decl.Name.Name)
					}
				}
			}
			return true
		})
	}
	if sets == 0 {
		t.Fatal("loaded is never set: the check looks at nothing")
	}
	load := funcs["meeting_join.go:loadWaiting"].decl
	reads := callsNamed(load.Body, "Setting")
	if len(reads) == 0 {
		t.Fatal("loadWaiting reads nothing: the check looks at nothing")
	}
	locks := callsNamed(load.Body, "Lock")
	if len(locks) == 0 || receiverName(locks[0].Fun.(*ast.SelectorExpr).X) != "loadMu" {
		t.Errorf("loadWaiting does not hold loadMu first")
	}
	// Before the read only where there is nothing to read (no store: if !ok).
	var noStore []*ast.BlockStmt
	ast.Inspect(load.Body, func(n ast.Node) bool {
		if is, ok := n.(*ast.IfStmt); ok {
			if u, ok := is.Cond.(*ast.UnaryExpr); ok && u.Op == token.NOT {
				if id, ok := u.X.(*ast.Ident); ok && id.Name == "ok" {
					noStore = append(noStore, is.Body)
				}
			}
		}
		return true
	})
	for _, c := range callsNamed(load.Body, "readKept") {
		inNoStore := slices.ContainsFunc(noStore, func(b *ast.BlockStmt) bool { return b.Pos() <= c.Pos() && c.End() <= b.End() })
		if c.Pos() < reads[0].Pos() && !inNoStore {
			t.Errorf("%s: loadWaiting takes the kept joins for read before it read them", fset.Position(c.Pos()))
		}
	}
	for _, d := range []string{"meeting_join.go:dropKept"} {
		locks := callsNamed(funcs[d].decl.Body, "Lock")
		if len(locks) == 0 || receiverName(locks[0].Fun.(*ast.SelectorExpr).X) != "loadMu" {
			t.Errorf("%s does not hold loadMu first", d)
		}
	}
}

// specKeeps reports whether join call c is given a joinSpec with keep.
func specKeeps(c *ast.CallExpr) bool {
	for _, a := range c.Args {
		lit, ok := a.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for _, e := range lit.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "keep" {
					return true
				}
			}
		}
	}
	return false
}
