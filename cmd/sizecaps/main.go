// Command sizecaps checks the hard size caps of DEVELOPMENT.md §2.6 on Go
// sources: function body lines, parameters, cyclomatic complexity, nesting
// depth, struct fields, interface methods and file lines. Test files are
// skipped. Exceptions are listed in a file (one "<check> <file>:<name>
// <reason>" per line); an exception that no longer matches is an error too,
// so the list can't go stale.
//
// Usage: sizecaps [-exceptions file] [-report] <dir>...
//
// Exit status 1 when a cap is exceeded without an exception.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Caps: DEVELOPMENT.md §2.6 hard caps.
var Caps = map[string]int{
	"func-lines": 60,
	"params":     5,
	"complexity": 12,
	"nesting":    4,
	"fields":     15,
	"methods":    6,
	"file-lines": 600,
}

// Finding is one exceeded cap.
type Finding struct {
	Check, File, Name string
	Value, Cap        int
}

func (f Finding) key() string { return f.Check + " " + f.File + ":" + f.Name }

func main() {
	exc := flag.String("exceptions", "", "file listing accepted exceptions")
	report := flag.Bool("report", false, "print every finding, also excepted ones")
	flag.Parse()
	var all []Finding
	for _, dir := range flag.Args() {
		fs, err := scanDir(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		all = append(all, fs...)
	}
	ok, err := evaluate(all, *exc, *report, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

// evaluate prints findings not covered by an exception and exceptions that
// match nothing; false if any.
func evaluate(all []Finding, excFile string, report bool, w *os.File) (bool, error) {
	exc, err := readExceptions(excFile)
	if err != nil {
		return false, err
	}
	sort.Slice(all, func(i, j int) bool { return all[i].key() < all[j].key() })
	ok, used := true, map[string]bool{}
	for _, f := range all {
		why, excepted := exc[f.key()]
		if excepted {
			used[f.key()] = true
		}
		if excepted && !report {
			continue
		}
		tag := "FAIL"
		if excepted {
			tag = "except (" + why + ")"
		} else {
			ok = false
		}
		fmt.Fprintf(w, "%s %s %s:%s = %d (cap %d)\n", tag, f.Check, f.File, f.Name, f.Value, f.Cap)
	}
	for k := range exc {
		if !used[k] {
			fmt.Fprintf(w, "STALE exception %q matches nothing; remove it\n", k)
			ok = false
		}
	}
	return ok, nil
}

func readExceptions(path string) (map[string]string, error) {
	out := map[string]string{}
	if path == "" {
		return out, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s: %q: want \"<check> <file>:<name> <reason>\"", path, line)
		}
		out[parts[0]+" "+parts[1]] = parts[2]
	}
	return out, sc.Err()
}

func scanDir(root string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		fs, err := scanFile(p)
		out = append(out, fs...)
		return err
	})
	return out, err
}

func scanFile(path string) ([]Finding, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []Finding
	add := func(check, name string, v int) {
		if v > Caps[check] {
			out = append(out, Finding{Check: check, File: filepath.ToSlash(path), Name: name, Value: v, Cap: Caps[check]})
		}
	}
	add("file-lines", "-", fset.File(f.Pos()).LineCount())
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			checkFunc(fset, funcName(d), d.Type, d.Body, add)
		case *ast.GenDecl:
			checkTypes(d, add)
		}
	}
	return out, nil
}

func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	t := d.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if g, ok := t.(*ast.IndexExpr); ok {
		t = g.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

func checkFunc(fset *token.FileSet, name string, typ *ast.FuncType, body *ast.BlockStmt, add func(string, string, int)) {
	if body == nil {
		return
	}
	lines := fset.Position(body.Rbrace).Line - fset.Position(body.Lbrace).Line - 1
	add("func-lines", name, lines)
	add("params", name, countFields(typ.Params))
	add("complexity", name, complexity(body))
	add("nesting", name, nesting(body))
}

func checkTypes(d *ast.GenDecl, add func(string, string, int)) {
	for _, s := range d.Specs {
		ts, ok := s.(*ast.TypeSpec)
		if !ok {
			continue
		}
		switch t := ts.Type.(type) {
		case *ast.StructType:
			add("fields", ts.Name.Name, countFields(t.Fields))
		case *ast.InterfaceType:
			add("methods", ts.Name.Name, countMethods(t))
		}
	}
}

// countFields counts names (a, b int = 2); embedded = 1.
func countFields(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		if len(f.Names) == 0 {
			n++
		}
		n += len(f.Names)
	}
	return n
}

func countMethods(t *ast.InterfaceType) int {
	n := 0
	for _, m := range t.Methods.List {
		if _, ok := m.Type.(*ast.FuncType); ok {
			n += max(1, len(m.Names))
		}
	}
	return n
}

// complexity: 1 + decision points (if, for, range, case, comm clause, && ||).
// Function literals count toward the enclosing function, like gocyclo.
func complexity(body *ast.BlockStmt) int {
	c := 1
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			c++
		case *ast.CaseClause:
			if x.List != nil { // default doesn't count
				c++
			}
		case *ast.CommClause:
			if x.Comm != nil {
				c++
			}
		case *ast.BinaryExpr:
			if x.Op == token.LAND || x.Op == token.LOR {
				c++
			}
		}
		return true
	})
	return c
}

// nesting: deepest stack of control blocks (if/for/range/switch/select/
// func literal). else-if chains don't add depth.
func nesting(body *ast.BlockStmt) int {
	deepest := 0
	var walk func(n ast.Node, depth int)
	walk = func(n ast.Node, depth int) {
		ast.Inspect(n, func(c ast.Node) bool {
			if c == n {
				return true
			}
			switch x := c.(type) {
			case *ast.IfStmt:
				walkIf(x, depth+1, walk, &deepest)
				return false
			case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.FuncLit:
				deepest = max(deepest, depth+1)
				walk(c, depth+1)
				return false
			}
			return true
		})
	}
	walk(body, 0)
	return deepest
}

func walkIf(x *ast.IfStmt, depth int, walk func(ast.Node, int), deepest *int) {
	*deepest = max(*deepest, depth)
	if x.Init != nil {
		walk(x.Init, depth-1)
	}
	walk(x.Body, depth)
	switch e := x.Else.(type) {
	case *ast.IfStmt: // else if: same level
		walkIf(e, depth, walk, deepest)
	case *ast.BlockStmt:
		walk(e, depth)
	}
}
