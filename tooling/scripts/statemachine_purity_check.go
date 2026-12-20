//go:build ignore

// statemachine_purity_check.go enforces CP-10B: the transition functions of a
// statemachine.Machine (Initial, Decide, Evolve) are pure. Replay, retries, and
// replicas run them again, so the same input must give the same output.
//
// The check is an AST gate. It finds composite literals of type Machine[...] or
// statemachine.Machine[...]. For each Initial, Decide, and Evolve field it walks
// the function body: a function literal, a same-package function, or a
// same-package method value. It then follows calls to same-package functions,
// with a visited set and a depth bound.
//
// Forbidden in a transition:
//
//  1. calls on clock, entropy, I/O, and coordination packages: time.Now and
//     the other clock functions, rand, os, net, http, sql, exec, syscall, log,
//     slog, sync, atomic, runtime, uuid, and fmt print or scan functions;
//  2. methods that reach storage or the network on any receiver: Exec, Query,
//     QueryRow, BeginTx, Publish, PublishMany, Emit, EmitEvent, Send, Dial;
//  3. go statements, select statements, channel sends, and channel receives.
//
// NOTE: The check uses syntax only. It does not see impure calls in another
// package, map iteration order, or package-level variables. Review owns those.
//
// Waiver: put `// cp:allow-impure-transition` on the offending line or on the
// field line. Record the reason in the change.
// Usage: go run statemachine_purity_check.go [target-dir]
package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const waiverToken = "cp:allow-impure-transition"

// maxFollowDepth bounds how far the check follows same-package calls.
const maxFollowDepth = 16

var transitionFields = map[string]struct{}{"Initial": {}, "Decide": {}, "Evolve": {}}

// clockFuncs are the time functions that read or wait on the wall clock.
var clockFuncs = map[string]struct{}{
	"Now": {}, "Since": {}, "Until": {}, "Sleep": {}, "After": {}, "AfterFunc": {},
	"Tick": {}, "NewTimer": {}, "NewTicker": {},
}

// forbiddenPkgs are package identifiers that every use makes impure.
var forbiddenPkgs = map[string]struct{}{
	"rand": {}, "os": {}, "net": {}, "http": {}, "sql": {}, "exec": {}, "syscall": {},
	"log": {}, "slog": {}, "sync": {}, "atomic": {}, "runtime": {}, "uuid": {}, "ioutil": {},
}

// forbiddenMethods reach storage or the network on any receiver.
var forbiddenMethods = map[string]struct{}{
	"Exec": {}, "Query": {}, "QueryRow": {}, "BeginTx": {}, "Publish": {}, "PublishMany": {},
	"Emit": {}, "EmitEvent": {}, "Send": {}, "Dial": {},
}

type finding struct {
	pos    token.Position
	field  string
	reason string
	line   string
}

// pkgFiles is one directory of Go files: one package and its tests.
type pkgFiles struct {
	files   []*ast.File
	funcs   map[string]*ast.FuncDecl
	methods map[string][]*ast.FuncDecl
}

func main() {
	target := "."
	if len(os.Args) > 1 {
		target = os.Args[1]
	}
	fset := token.NewFileSet()
	dirs, err := parseDirs(fset, target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "statemachine purity check: %v\n", err)
		os.Exit(2)
	}
	lines := map[string][]string{}
	var findings []finding
	for _, dir := range sortedKeys(dirs) {
		findings = append(findings, checkPackage(fset, dirs[dir], lines)...)
	}
	report(findings)
}

func parseDirs(fset *token.FileSet, target string) (map[string]*pkgFiles, error) {
	dirs := map[string]*pkgFiles{}
	err := filepath.Walk(target, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "node_modules", ".git", "dist", "target", "vendor", "testdata", "generated", ".cache":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".pb.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if perr != nil {
			return nil // The compiler owns syntax errors.
		}
		dir := filepath.Dir(path)
		pkg := dirs[dir]
		if pkg == nil {
			pkg = &pkgFiles{funcs: map[string]*ast.FuncDecl{}, methods: map[string][]*ast.FuncDecl{}}
			dirs[dir] = pkg
		}
		pkg.files = append(pkg.files, file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				if fn.Recv == nil {
					pkg.funcs[fn.Name.Name] = fn
				} else {
					pkg.methods[fn.Name.Name] = append(pkg.methods[fn.Name.Name], fn)
				}
			}
		}
		return nil
	})
	return dirs, err
}

func checkPackage(fset *token.FileSet, pkg *pkgFiles, lines map[string][]string) []finding {
	var out []finding
	for _, file := range pkg.files {
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isMachineType(lit.Type) {
				return true
			}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				if _, isTransition := transitionFields[key.Name]; !isTransition {
					continue
				}
				fieldLine := fset.Position(kv.Pos())
				if hasWaiver(fileLines(lines, fieldLine.Filename), fieldLine.Line) {
					continue
				}
				w := walker{fset: fset, pkg: pkg, field: key.Name, lines: lines, visited: map[ast.Node]bool{}}
				w.walkValue(kv.Value, 0)
				out = append(out, w.findings...)
			}
			return true
		})
	}
	return out
}

// isMachineType reports a Machine[...] or pkg.Machine[...] type expression.
func isMachineType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.IndexListExpr:
		return isMachineName(t.X)
	case *ast.IndexExpr:
		return isMachineName(t.X)
	}
	return false
}

func isMachineName(expr ast.Expr) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name == "Machine"
	case *ast.SelectorExpr:
		return x.Sel.Name == "Machine"
	}
	return false
}

type walker struct {
	fset     *token.FileSet
	pkg      *pkgFiles
	field    string
	lines    map[string][]string
	visited  map[ast.Node]bool
	findings []finding
}

// walkValue checks the function that a transition field names.
func (w *walker) walkValue(value ast.Expr, depth int) {
	switch v := value.(type) {
	case *ast.FuncLit:
		w.walkBody(v.Body, depth)
	case *ast.Ident:
		if fn := w.pkg.funcs[v.Name]; fn != nil {
			w.walkBody(fn.Body, depth+1)
		}
	case *ast.SelectorExpr:
		for _, fn := range w.pkg.methods[v.Sel.Name] {
			w.walkBody(fn.Body, depth+1)
		}
	case *ast.CallExpr:
		// A factory such as Decide: newDecider(cfg). Check the factory body too.
		w.walkValue(v.Fun, depth)
	}
}

func (w *walker) walkBody(body *ast.BlockStmt, depth int) {
	if body == nil || depth > maxFollowDepth || w.visited[body] {
		return
	}
	w.visited[body] = true
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.GoStmt:
			w.flag(node.Pos(), "go statement")
		case *ast.SelectStmt:
			w.flag(node.Pos(), "select statement")
		case *ast.SendStmt:
			w.flag(node.Pos(), "channel send")
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				w.flag(node.Pos(), "channel receive")
			}
		case *ast.SelectorExpr:
			if reason, bad := forbiddenSelector(node); bad {
				w.flag(node.Pos(), reason)
			}
		case *ast.CallExpr:
			if ident, ok := node.Fun.(*ast.Ident); ok {
				if fn := w.pkg.funcs[ident.Name]; fn != nil {
					w.walkBody(fn.Body, depth+1)
				}
			}
		}
		return true
	})
}

// forbiddenSelector reports a clock, entropy, I/O, or coordination reference.
func forbiddenSelector(sel *ast.SelectorExpr) (string, bool) {
	name := sel.Sel.Name
	if pkg, ok := sel.X.(*ast.Ident); ok {
		switch pkg.Name {
		case "time":
			if _, bad := clockFuncs[name]; bad {
				return "time." + name, true
			}
			return "", false
		case "fmt":
			if strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fprint") || strings.HasPrefix(name, "Scan") ||
				strings.HasPrefix(name, "Fscan") || strings.HasPrefix(name, "Sscan") {
				return "fmt." + name, true
			}
			return "", false
		}
		if _, bad := forbiddenPkgs[pkg.Name]; bad {
			return pkg.Name + "." + name, true
		}
	}
	if _, bad := forbiddenMethods[name]; bad {
		return "method " + name, true
	}
	return "", false
}

func (w *walker) flag(pos token.Pos, reason string) {
	p := w.fset.Position(pos)
	lines := fileLines(w.lines, p.Filename)
	if hasWaiver(lines, p.Line) {
		return
	}
	w.findings = append(w.findings, finding{pos: p, field: w.field, reason: reason, line: lineText(lines, p.Line)})
}

func report(findings []finding) {
	label := "CP-10B statemachine transitions are pure"
	if len(findings) == 0 {
		fmt.Printf("[OK] %s\n", label)
		return
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].pos.Filename != findings[j].pos.Filename {
			return findings[i].pos.Filename < findings[j].pos.Filename
		}
		return findings[i].pos.Line < findings[j].pos.Line
	})
	fmt.Printf("[FAIL] %s\n", label)
	for _, f := range findings {
		fmt.Printf("  %s:%d: %s in %s\n", f.pos.Filename, f.pos.Line, f.reason, f.field)
		if f.line != "" {
			fmt.Printf("      %s\n", strings.TrimSpace(f.line))
		}
	}
	fmt.Printf("  CP-10B: replay and retries run transitions again. Move clock, entropy, and I/O\n")
	fmt.Printf("  into the command or the Runner options, or annotate the line with // %s\n", waiverToken)
	os.Exit(1)
}

func sortedKeys(m map[string]*pkgFiles) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func fileLines(cache map[string][]string, path string) []string {
	if lines, ok := cache[path]; ok {
		return lines
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if sc.Err() != nil {
		// A partial read only weakens waiver detection. The AST findings stay complete.
		return lines
	}
	cache[path] = lines
	return lines
}

func lineText(lines []string, n int) string {
	if n >= 1 && n <= len(lines) {
		return lines[n-1]
	}
	return ""
}

func hasWaiver(lines []string, n int) bool {
	return strings.Contains(lineText(lines, n), waiverToken)
}
