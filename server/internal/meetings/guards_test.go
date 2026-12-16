package meetings

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// The checks below read this package's code: every action on a provider passes gate at the moment it acts, only a
// revocation and its bookkeeping see what is revoked, and no write's answer is dropped (a sweep stops at one that
// failed). A new action, a new unscoped read or a new write that does not follow them fails here.

// sourceFuncs parses the package's non-test files and gives each function with its name and receiver type.
func sourceFuncs(t *testing.T) (*token.FileSet, []sourceFunc) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []sourceFunc
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			recv := ""
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
					if id, ok := star.X.(*ast.Ident); ok {
						recv = id.Name
					}
				}
			}
			out = append(out, sourceFunc{name: fn.Name.Name, recv: recv, decl: fn})
		}
	}
	return fset, out
}

type sourceFunc struct {
	name, recv string
	decl       *ast.FuncDecl
}

// calls are the calls in f's body whose callee is a selector named one of names, with the node that holds each.
func calls(f *ast.FuncDecl, names ...string) []callAt {
	var out []callAt
	var stack []ast.Node
	ast.Inspect(f.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				for _, name := range names {
					if sel.Sel.Name == name {
						var parent ast.Node
						if len(stack) > 0 {
							parent = stack[len(stack)-1]
						}
						out = append(out, callAt{call: c, sel: sel, parent: parent})
					}
				}
			}
		}
		stack = append(stack, n)
		return true
	})
	return out
}

type callAt struct {
	call   *ast.CallExpr
	sel    *ast.SelectorExpr
	parent ast.Node
}

// onService reports whether the call's receiver is the Service itself, s or a sweep's sw.s (s.Join is the owner's
// route, not a provider's).
func (c callAt) onService() bool {
	switch x := c.sel.X.(type) {
	case *ast.Ident:
		return x.Name == "s"
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && id.Name == "sw" && x.Sel.Name == "s"
	}
	return false
}

// Every ask to join, word to the owner and stop of a wait goes to a provider through gate, at that moment: askJoin,
// tellOwner and stopHeld. A stop kept for a join that was let go names its own join (any generation: stopping a
// revoked one is what revoking is), and the owner's stop names the join they see.
func TestEveryProviderActionPassesTheGate(t *testing.T) {
	gated := map[string]bool{"askJoin": true, "tellOwner": true, "stopHeld": true}
	byID := map[string]string{
		"stopNow":  "a stop names the join it stops by that join's own id",
		"StopJoin": "the owner's stop of the join they name",
	}
	fset, funcs := sourceFuncs(t)
	seen := 0
	for _, f := range funcs {
		for _, c := range calls(f.decl, "Join", "TellOwner", "StopJoin") {
			if c.onService() {
				continue
			}
			seen++
			pos := fset.Position(c.call.Pos())
			switch {
			case gated[f.name]:
				gate := calls(f.decl, "gate")
				if len(gate) == 0 || gate[0].call.Pos() > c.call.Pos() {
					t.Errorf("%s: %s asks the provider (%s) before gate", pos, f.name, c.sel.Sel.Name)
				}
			case byID[f.name] != "" && c.sel.Sel.Name == "StopJoin":
			default:
				t.Errorf("%s: %s asks the provider (%s) without gate; go through askJoin, tellOwner or stopHeld", pos, f.name, c.sel.Sel.Name)
			}
		}
	}
	if seen < 4 {
		t.Fatalf("found %d provider actions: the check looks at nothing", seen)
	}
}

// Only a revocation and the bookkeeping of what was let go or told see the whole state (kept, commitAll): every other
// change and decision is scoped to what the providers' bindings allow at that moment.
func TestOnlyARevocationSeesWhatIsRevoked(t *testing.T) {
	allowed := map[string]string{
		"Revoke":        "drops what the binding revokes",
		"revocations":   "looks for what is revoked",
		"letHoldGo":     "lets the hold go, a revoked one too",
		"holdState":     "lets a revoked hold go before anything is decided",
		"releaseIfFree": "lets a revoked hold go before a join now",
		"tell":          "drops the notices revoked, never telling them",
		"snapshotWith":  "scopes it",
	}
	fset, funcs := sourceFuncs(t)
	seen := 0
	for _, f := range funcs {
		for _, c := range calls(f.decl, "kept", "commitAll") {
			seen++
			if allowed[f.name] == "" {
				t.Errorf("%s: %s reads or writes the whole state (%s): use snapshot and commit, scoped", fset.Position(c.call.Pos()), f.name, c.sel.Sel.Name)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no whole-state read was found: the check looks at nothing")
	}
}

// No write's answer is dropped, and in a sweep each goes to wrote, which stops the sweep at one that failed. A
// revocation that cannot be kept stays pending instead (its provider blocked) and is tried again first in every sweep.
func TestASweepLooksAtEveryWrite(t *testing.T) {
	writes := []string{"commit", "commitAll", "letHoldGo", "setHold", "giveUp", "settle", "gotInWhileStopping", "stopNow", "Revoke"}
	fset, funcs := sourceFuncs(t)
	seen := 0
	for _, f := range funcs {
		wroteArgs := map[string]bool{}
		for _, c := range calls(f.decl, "wrote") {
			for _, a := range c.call.Args {
				if id, ok := a.(*ast.Ident); ok {
					wroteArgs[id.Name] = true
				}
			}
		}
		for _, c := range calls(f.decl, writes...) {
			if !c.onService() {
				continue
			}
			seen++
			pos := fset.Position(c.call.Pos())
			name := c.sel.Sel.Name
			if f.name == "revocations" && name == "Revoke" {
				continue // kept pending when it fails
			}
			switch p := c.parent.(type) {
			case *ast.ExprStmt:
				t.Errorf("%s: %s drops the answer of %s", pos, f.name, name)
				continue
			case *ast.AssignStmt:
				if id, ok := p.Lhs[0].(*ast.Ident); ok && id.Name == "_" {
					t.Errorf("%s: %s drops the answer of %s", pos, f.name, name)
					continue
				}
			}
			if f.recv != "sweep" {
				continue
			}
			ok := false
			switch p := c.parent.(type) {
			case *ast.CallExpr:
				if sel, isSel := p.Fun.(*ast.SelectorExpr); isSel && sel.Sel.Name == "wrote" {
					ok = true
				}
			case *ast.AssignStmt:
				if id, isID := p.Lhs[0].(*ast.Ident); isID && wroteArgs[id.Name] {
					ok = true
				}
			}
			if !ok {
				t.Errorf("%s: sweep step %s does not give the answer of %s to wrote", pos, f.name, name)
			}
		}
	}
	if seen < 20 {
		t.Fatalf("found %d writes: the check looks at nothing", seen)
	}
}
