package game

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// personWipingOperations is every operation whose handler deletes a person's
// rows - the rows that name their Discord threads among them (expedition
// threads, abodes, battles). The bot must collect those thread ids before it
// calls one of these and delete the threads after the engine commits (v1.0.8,
// v1.7.0), and `tests/python/unit/test_a_reset_takes_the_threads_with_it.py`
// reads this literal to hold the bot's handlers to it: Python cannot call Go,
// so the twin is one list with two readers (rc.55). The test below derives
// the list from the dispatch, so an operation that starts wiping a person
// cannot be added without this list, and the bot's gate, hearing of it.
var personWipingOperations = []string{
	"admin.player.erase",
	"character.reset",
	"lifecycle.reincarnate",
}

// The wipes themselves: the erasure targets a reset and an erasure share, and
// the rebirth's one wipe of the old body's rows.
var personWipes = map[string]bool{"applyErasureTargets": true, "clearIncarnationStateTx": true}

// wipingOperationsIn reads a package's sources and answers every operation
// whose case clause calls a function that reaches a wipe. A dispatcher - a
// function holding a `case "x.y":` of its own - is left out of the call
// graph, so reaching a wipe through `Apply` does not count every operation
// it dispatches; a nested switch is left to its own clauses for the same
// reason.
func wipingOperationsIn(t *testing.T, sources map[string]string) []string {
	t.Helper()
	calls := map[string]map[string]bool{}
	var files []*ast.File
	for name, src := range sources {
		var parsed *ast.File
		var err error
		if src == "" {
			parsed, err = parser.ParseFile(token.NewFileSet(), name, nil, 0)
		} else {
			parsed, err = parser.ParseFile(token.NewFileSet(), name, src, 0)
		}
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, parsed)
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			dispatcher := false
			called := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CaseClause:
					for _, expr := range node.List {
						if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, ".") {
							dispatcher = true
						}
					}
				case *ast.CallExpr:
					if id, ok := node.Fun.(*ast.Ident); ok {
						called[id.Name] = true
					}
				}
				return true
			})
			if !dispatcher {
				calls[fn.Name.Name] = called
			}
		}
	}
	reaches := map[string]bool{}
	for wipe := range personWipes {
		reaches[wipe] = true
	}
	for changed := true; changed; {
		changed = false
		for name, called := range calls {
			if reaches[name] {
				continue
			}
			for callee := range called {
				if reaches[callee] {
					reaches[name], changed = true, true
					break
				}
			}
		}
	}
	found := map[string]bool{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			clause, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			hit := false
			for _, stmt := range clause.Body {
				ast.Inspect(stmt, func(x ast.Node) bool {
					if _, nested := x.(*ast.SwitchStmt); nested {
						return false
					}
					if call, ok := x.(*ast.CallExpr); ok {
						if id, ok := call.Fun.(*ast.Ident); ok && reaches[id.Name] {
							hit = true
						}
					}
					return true
				})
			}
			if !hit {
				return true
			}
			for _, expr := range clause.List {
				if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if op, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(op, ".") {
						found[op] = true
					}
				}
			}
			return true
		})
	}
	out := make([]string, 0, len(found))
	for op := range found {
		out = append(out, op)
	}
	sort.Strings(out)
	return out
}

func TestTheWipingOperationReaderSeesTheShapeItForbids(t *testing.T) {
	planted := "package game\n" +
		"func Apply(op string) { switch op { case \"a.wipes\": wipeHandler(); case \"a.reads\": readHandler(); case \"a.many\", \"a.more\": switch op { case \"a.many\": deepWipe(); case \"a.more\": readHandler() } } }\n" +
		"func wipeHandler() { applyErasureTargets() }\n" +
		"func deepWipe() { helper() }\n" +
		"func helper() { clearIncarnationStateTx() }\n" +
		"func readHandler() {}\n" +
		"func applyErasureTargets() {}\n" +
		"func clearIncarnationStateTx() {}\n"
	got := wipingOperationsIn(t, map[string]string{"planted.go": planted})
	if strings.Join(got, ",") != "a.many,a.wipes" {
		t.Fatalf("the reader found %v; wanted the direct wipe and the one two calls down inside a nested switch, and not the reads", got)
	}
}

func TestEveryOperationThatWipesAPersonIsNamed(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			sources[name] = ""
		}
	}
	derived := wipingOperationsIn(t, sources)
	listed := append([]string(nil), personWipingOperations...)
	sort.Strings(listed)
	if strings.Join(derived, ",") != strings.Join(listed, ",") {
		t.Fatalf("the operations whose handlers wipe a person's rows are %v, and personWipingOperations lists %v.\n"+
			"Update the list: the bot's thread gate reads it, so an operation missing from it deletes the rows that\n"+
			"name a player's threads and leaves the threads standing in Discord with nothing able to find them", derived, listed)
	}
}
