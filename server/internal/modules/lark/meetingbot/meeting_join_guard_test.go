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
