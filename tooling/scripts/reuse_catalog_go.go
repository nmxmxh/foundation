//go:build ignore

// reuse_catalog_go.go writes one TSV row per exported Go symbol.
//
// reuse_catalog.mjs runs it to build the Go part of the reuse catalog.
// It parses source only. It does not type-check, so it needs no module cache.
//
// Usage: go run reuse_catalog_go.go <root> <module-dir> [<module-dir>...]
//
// Columns: id, lang, kind, module, name, signature, fingerprint, summary, file, status, detail.
// detail is the whole doc comment on one line. reuse_catalog.mjs reduces it to keywords.
// Skipped: tests, generated files, package main, and internal or testdata trees.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxCell bounds one TSV cell so that one long signature cannot swamp the catalog.
const maxCell = 200

type row struct {
	id, kind, module, name, signature, fingerprint, summary, file, status, detail string
}

// includeInternal scans internal/ packages too. An app sets it: its own code lives in internal/.
var includeInternal = os.Getenv("REUSE_INCLUDE_INTERNAL") == "1"

var skipDirs = map[string]bool{
	"internal": true, "testdata": true, "vendor": true, "node_modules": true,
	"generated": true, "target": true, "dist": true,
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: reuse_catalog_go.go <root> <module-dir>...")
		os.Exit(2)
	}
	root, err := filepath.Abs(os.Args[1])
	if err != nil {
		fail(err)
	}
	seen := map[string]bool{}
	var rows []row
	for _, rel := range os.Args[2:] {
		modRows, err := scanModule(root, rel)
		if err != nil {
			fail(err)
		}
		for _, r := range modRows {
			if !seen[r.id] {
				seen[r.id] = true
				rows = append(rows, r)
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })
	out := bufio.NewWriter(os.Stdout)
	for _, r := range rows {
		fmt.Fprintln(out, strings.Join([]string{r.id, "go", r.kind, r.module, r.name,
			r.signature, r.fingerprint, r.summary, r.file, r.status, r.detail}, "\t"))
	}
	if err := out.Flush(); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "reuse_catalog_go:", err)
	os.Exit(1)
}

// modulePath reads the module line of <dir>/go.mod.
func modulePath(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("%s/go.mod has no module line", dir)
}

func scanModule(root, rel string) ([]row, error) {
	modDir := filepath.Join(root, rel)
	if _, err := os.Stat(modDir); err != nil {
		return nil, nil // A missing module is not an error: fixtures carry a subset.
	}
	modPath, err := modulePath(modDir)
	if err != nil {
		return nil, err
	}
	var rows []row
	err = filepath.WalkDir(modDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path == modDir {
				return nil
			}
			if skipDirs[name] && !(name == "internal" && includeInternal) || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			// A nested go.mod starts another module, for example the vendored foundation/ in an app.
			if _, statErr := os.Stat(filepath.Join(path, "go.mod")); statErr == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".pb.go") {
			return nil
		}
		fileRows, err := scanFile(root, modDir, modPath, path)
		rows = append(rows, fileRows...)
		return err
	})
	return rows, err
}

func scanFile(root, modDir, modPath, path string) ([]row, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, nil // The compiler owns syntax errors; skip unparseable files.
	}
	if file.Name.Name == "main" || ast.IsGenerated(file) {
		return nil, nil
	}
	relDir, err := filepath.Rel(modDir, filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	importPath := modPath
	if relDir != "." {
		importPath = modPath + "/" + filepath.ToSlash(relDir)
	}
	relFile, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	idPrefix := "go:" + filepath.ToSlash(filepath.Dir(relFile)) + "#"
	s := scanner{fset: fset, module: importPath, file: filepath.ToSlash(relFile), idPrefix: idPrefix, pkg: file.Name.Name}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			s.funcDecl(d)
		case *ast.GenDecl:
			s.genDecl(d)
		}
	}
	return s.rows, nil
}

type scanner struct {
	fset                        *token.FileSet
	module, file, idPrefix, pkg string
	rows                        []row
	// tparams holds the type parameter names of the declaration being scanned.
	tparams map[string]bool
}

// qualify prefixes this package's exported type names with the package name.
// Two packages can each declare Manager; *adapter.Manager and *connector.Manager must not match.
// Type parameters such as T stay bare.
func (s *scanner) qualify(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		c := text[i]
		if !isIdentStart(c) {
			b.WriteByte(c)
			i++
			continue
		}
		j := i
		for j < len(text) && isIdentPart(text[j]) {
			j++
		}
		word := text[i:j]
		prev := byte(0)
		if i > 0 {
			prev = text[i-1]
		}
		if prev != '.' && word[0] >= 'A' && word[0] <= 'Z' && !s.tparams[word] {
			b.WriteString(s.pkg)
			b.WriteByte('.')
		}
		b.WriteString(word)
		i = j
	}
	return b.String()
}

func isIdentStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isIdentPart(c byte) bool { return isIdentStart(c) || c >= '0' && c <= '9' }

// typeParamNames collects declared type parameters, and the names in a generic receiver such as Set[T].
func typeParamNames(lists []*ast.FieldList, recv ast.Expr) map[string]bool {
	names := map[string]bool{}
	for _, fl := range lists {
		if fl == nil {
			continue
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				names[n.Name] = true
			}
		}
	}
	if recv == nil {
		return names
	}
	ast.Inspect(recv, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.IndexExpr:
			if id, ok := t.Index.(*ast.Ident); ok {
				names[id.Name] = true
			}
		case *ast.IndexListExpr:
			for _, ix := range t.Indices {
				if id, ok := ix.(*ast.Ident); ok {
					names[id.Name] = true
				}
			}
		}
		return true
	})
	return names
}

func (s *scanner) add(kind, name, signature, fingerprint string, docText string) {
	status := "built"
	if strings.Contains(docText, "Deprecated:") {
		status = "deprecated"
	}
	s.rows = append(s.rows, row{
		id: s.idPrefix + name, kind: kind, module: s.module, name: name,
		signature: cell(signature), fingerprint: cell(fingerprint), summary: cell(synopsis(docText)),
		file: s.file, status: status, detail: strings.Join(strings.Fields(docText), " "),
	})
}

func (s *scanner) funcDecl(d *ast.FuncDecl) {
	if !d.Name.IsExported() {
		return
	}
	name, kind, recvText := d.Name.Name, "func", ""
	var recvExpr ast.Expr
	if d.Recv != nil && len(d.Recv.List) > 0 {
		recvExpr = d.Recv.List[0].Type
	}
	s.tparams = typeParamNames([]*ast.FieldList{d.Type.TypeParams}, recvExpr)
	if d.Recv != nil && len(d.Recv.List) > 0 {
		recv := receiverName(d.Recv.List[0].Type)
		if recv == "" || !ast.IsExported(recv) {
			return
		}
		name, kind = recv+"."+d.Name.Name, "method"
		recvText = "(" + s.render(d.Recv.List[0].Type) + ") "
	}
	sig := "func " + recvText + d.Name.Name + strings.TrimPrefix(s.render(d.Type), "func")
	s.add(kind, name, sig, funcFingerprint(s, d.Type), d.Doc.Text())
}

func (s *scanner) genDecl(d *ast.GenDecl) {
	for _, spec := range d.Specs {
		docText := d.Doc.Text()
		switch sp := spec.(type) {
		case *ast.TypeSpec:
			if !sp.Name.IsExported() {
				continue
			}
			if sp.Doc != nil {
				docText = sp.Doc.Text()
			}
			s.tparams = typeParamNames([]*ast.FieldList{sp.TypeParams}, nil)
			kind, fp := typeShape(s, sp.Type)
			s.add(kind, sp.Name.Name, "type "+sp.Name.Name+" "+headline(s.render(sp.Type)), fp, docText)
		case *ast.ValueSpec:
			if sp.Doc != nil {
				docText = sp.Doc.Text()
			}
			kind := "var"
			if d.Tok == token.CONST {
				kind = "const"
			}
			typ := ""
			if sp.Type != nil {
				typ = s.render(sp.Type)
			}
			for _, n := range sp.Names {
				if n.IsExported() {
					s.add(kind, n.Name, strings.TrimSpace(kind+" "+n.Name+" "+typ), typ, docText)
				}
			}
		}
	}
}

func receiverName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return receiverName(t.X)
	case *ast.IndexListExpr:
		return receiverName(t.X)
	}
	return ""
}

func (s *scanner) render(node ast.Node) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, s.fset, node); err != nil {
		return ""
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

// funcFingerprint drops parameter names and keeps parameter order.
// For example, func(ctx context.Context, a, b Money) (Money, error) becomes (ctx,Money,Money)->(Money,error).
func funcFingerprint(s *scanner, ft *ast.FuncType) string {
	return "(" + strings.Join(fieldTypes(s, ft.Params), ",") + ")->(" + strings.Join(fieldTypes(s, ft.Results), ",") + ")"
}

func fieldTypes(s *scanner, fl *ast.FieldList) []string {
	if fl == nil {
		return nil
	}
	var out []string
	for _, f := range fl.List {
		t := s.render(f.Type)
		if t == "context.Context" {
			t = "ctx"
		} else {
			t = s.qualify(t)
		}
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for i := 0; i < n; i++ {
			out = append(out, t)
		}
	}
	return out
}

// typeShape returns the kind and a name-free fingerprint of a type.
// Struct and interface members are sorted, so that member order does not matter.
func typeShape(s *scanner, expr ast.Expr) (string, string) {
	switch t := expr.(type) {
	case *ast.StructType:
		var fields []string
		for _, f := range t.Fields.List {
			for _, n := range f.Names {
				if n.IsExported() {
					fields = append(fields, s.qualify(s.render(f.Type)))
				}
			}
			if len(f.Names) == 0 {
				fields = append(fields, "embed:"+s.render(f.Type))
			}
		}
		sort.Strings(fields)
		return "struct", "struct{" + strings.Join(fields, ",") + "}"
	case *ast.InterfaceType:
		var methods []string
		for _, m := range t.Methods.List {
			for _, n := range m.Names {
				methods = append(methods, n.Name)
			}
		}
		sort.Strings(methods)
		return "interface", "interface{" + strings.Join(methods, ",") + "}"
	case *ast.FuncType:
		return "functype", funcFingerprint(s, t)
	}
	return "type", s.render(expr)
}

// headline keeps the first line of a long type body, for example "struct {".
func headline(text string) string {
	if i := strings.Index(text, "{"); i >= 0 && len(text) > 60 {
		return text[:i+1] + " ... }"
	}
	return text
}

// synopsis returns the first sentence of the first paragraph.
// go/doc Synopsis is for package docs: it returns "" for some ordinary sentences, for example one with "O(1)".
func synopsis(text string) string {
	para, _, _ := strings.Cut(strings.TrimSpace(text), "\n\n")
	flat := strings.Join(strings.Fields(para), " ")
	if strings.HasPrefix(flat, "Deprecated:") {
		return ""
	}
	for i := 0; i+1 < len(flat); i++ {
		if (flat[i] == '.' || flat[i] == '!' || flat[i] == '?') && flat[i+1] == ' ' && !abbreviationEnd(flat[:i+1]) {
			return flat[:i+1]
		}
	}
	return flat
}

// abbreviationEnd reports whether text ends in an abbreviation, not a sentence: "e.g.", "i.e.", "etc.", "vs.".
func abbreviationEnd(text string) bool {
	lower := strings.ToLower(text)
	for _, abbr := range []string{"e.g.", "i.e.", "etc.", "vs."} {
		if strings.HasSuffix(lower, " "+abbr) || lower == abbr || strings.HasSuffix(lower, "("+abbr) {
			return true
		}
	}
	return false
}

func cell(text string) string {
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "\t", " ")), " ")
	if len(text) > maxCell {
		text = text[:maxCell-3] + "..."
	}
	return text
}
