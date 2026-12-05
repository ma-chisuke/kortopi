package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// TestCrashOfARun stops runs with a panic of their session, at the calls
// that change what kortopi knows of the database. The run ends with status
// 1, never 2, and its standard error holds the error, the stack of the
// panic, and the line of the outcome last, which says what kortopi knows:
// a plan changed nothing, an apply changed nothing before its commit but
// the sequences that it moved, and an apply whose commit had started may
// have changed the rows (ADR-0068).
func TestCrashOfARun(t *testing.T) {
	t.Parallel()

	sequence := func() map[declaration.TableName][]plan.Sequence {
		return map[declaration.TableName][]plan.Sequence{plans: {
			{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
		}}
	}
	withSequence := strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1)
	unknown := "kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		"run kortopi plan to see the state of the database (cause: kortopi stopped on an internal error after the commit had started)\n"
	for _, tt := range []struct {
		name string
		args []string
		// at is the call after which the session panics.
		at         string
		session    *fakeSession
		wantStdout string
		wantTail   string
	}{
		{
			name: "a plan with --exit-code", args: []string{"plan", "--exit-code"}, at: "Diff app.plans",
			session:  &fakeSession{diffs: newPlan},
			wantTail: "kortopi: the plan was stopped, and the database is as it was\n",
		},
		{
			name: "an apply, at a write", args: []string{"apply"}, at: "Insert app.plans",
			session:    &fakeSession{diffs: newPlan},
			wantStdout: planOfGold,
			wantTail:   "kortopi: nothing was changed\n",
		},
		{
			name: "an apply, while it moves a sequence", args: []string{"apply"}, at: "MoveSequences app.plans",
			session:    &fakeSession{diffs: newPlan, sequences: sequence()},
			wantStdout: withSequence,
			wantTail: "kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, " +
				"so they only skip values: app.plans_id_seq, which may have moved forward\n",
		},
		{
			name: "an apply, once its commit has started", args: []string{"apply"}, at: "Commit",
			session:    &fakeSession{diffs: newPlan},
			wantStdout: planOfGold,
			wantTail:   unknown,
		},
		{
			name: "an apply, once its commit has started after a sequence moved", args: []string{"apply"}, at: "Commit",
			session:    &fakeSession{diffs: newPlan, sequences: sequence()},
			wantStdout: withSequence,
			wantTail: unknown + "kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, " +
				"which only skips values: app.plans_id_seq to next value 3\n",
		},
		{
			name: "an export", args: []string{"export", "--table", "app.plans"}, at: "Write app.plans",
			session:  &fakeSession{},
			wantTail: "kortopi: " + errExportCrashed.Error() + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeFiles(t, twoTables)
			if tt.args[0] == "export" {
				dir = t.TempDir()
			}
			tt.session.after = func(call string) {
				if call == tt.at {
					panic(stagedPanic)
				}
			}
			fd := &fakeDialect{session: tt.session}
			code, stdout, stderr := runTest(t, append(tt.args, "--dir", dir), fd.registry(t))
			if code != exitError || stdout != tt.wantStdout {
				t.Errorf("kortopi %s = %d, stdout\n%s\nwant %d, stdout\n%s", tt.args[0], code, stdout, exitError, tt.wantStdout)
			}
			head, stack, tail := crashReport(t, stderr)
			if head != internalError || tail != tt.wantTail || !strings.Contains(stack, "(*fakeSession).record(") {
				t.Errorf("stderr:\n%s\nwant\n%s<the stack of the panic>\n%s", stderr, internalError, tt.wantTail)
			}
		})
	}
}

// TestCrashOfAGoroutine panics in a goroutine that kortopi starts, which
// cannot stop the run: the report says what kortopi knows, and ends the
// process with status 1. A second panic adds no report.
func TestCrashOfAGoroutine(t *testing.T) {
	t.Parallel()

	var stderr strings.Builder
	var mu sync.Mutex
	var codes []int
	c := newCrash(&stderr, func(code int) {
		mu.Lock()
		defer mu.Unlock()
		codes = append(codes, code)
	})
	c.start("apply")
	panicIn := func() {
		var wg sync.WaitGroup
		wg.Go(func() {
			defer dialect.Recover(c.goroutine)
			panic(stagedPanic)
		})
		wg.Wait()
	}
	panicIn()
	head, stack, tail := crashReport(t, stderr.String())
	if head != internalError || tail != "kortopi: nothing was changed\n" || !strings.Contains(stack, "TestCrashOfAGoroutine.func") {
		t.Errorf("stderr:\n%s\nwant\n%s<the stack of the goroutine>\nkortopi: nothing was changed", stderr.String(), internalError)
	}
	report := stderr.String()
	panicIn()
	if stderr.String() != report || !slices.Equal(codes, []int{exitError, exitError}) {
		t.Errorf("after a second panic, stderr\n%s\nand the exits %v, want the first report alone, and two exits with %d", stderr.String(), codes, exitError)
	}
}

// TestEveryGoroutineRecovers reads the code of the binary, and checks that
// every goroutine that kortopi starts, with a go statement or with
// AfterFunc, defers dialect.Recover first, so that its panic gets the
// report of a crash and status 1, and not the status 2 of the runtime
// (ADR-0068). The package pgtest starts the servers of the tests, and the
// binary does not import it.
func TestEveryGoroutineRecovers(t *testing.T) {
	t.Parallel()

	const pgtest = "github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
	fset := token.NewFileSet()
	var files int
	for _, root := range []string{".", filepath.Join("..", "..", "internal")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == "pgtest":
				return filepath.SkipDir
			case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			for _, imp := range f.Imports {
				if p, _ := strconv.Unquote(imp.Path.Value); p == pgtest {
					t.Errorf("%s imports %s, which only the tests may import", path, pgtest)
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.GoStmt:
					if !recovers(n.Call.Fun) {
						t.Errorf("%s: a goroutine that does not defer dialect.Recover first", fset.Position(n.Pos()))
					}
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "AfterFunc" && !recovers(n.Args[len(n.Args)-1]) {
						t.Errorf("%s: a function of AfterFunc that does not defer dialect.Recover first", fset.Position(n.Pos()))
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 {
		t.Fatalf("read %d files of the binary, want all of them", files)
	}
}

// recovers reports whether fn is a function literal whose first statement
// defers dialect.Recover.
func recovers(fn ast.Expr) bool {
	lit, ok := fn.(*ast.FuncLit)
	if !ok || len(lit.Body.List) == 0 {
		return false
	}
	d, ok := lit.Body.List[0].(*ast.DeferStmt)
	if !ok {
		return false
	}
	sel, ok := d.Call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Recover" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "dialect"
}
