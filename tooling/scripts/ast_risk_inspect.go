//go:build ignore

// ast_risk_inspect.go inspects Go files with go/parser to derive risk tiers.
// It resolves AST imports, unsafe usage, CGO, and SIMD build tags.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type graphFile struct {
	Capabilities []capabilityNode `json:"capabilities"`
}

type capabilityNode struct {
	Capability string   `json:"capability"`
	Risk       string   `json:"risk"`
	GoPackages []string `json:"goPackages"`
}

type fileReport struct {
	Path                string   `json:"path"`
	Package             string   `json:"package,omitempty"`
	Exists              bool     `json:"exists"`
	Imports             []string `json:"imports,omitempty"`
	Signals             []string `json:"signals,omitempty"`
	MatchedCapabilities []string `json:"matchedCapabilities,omitempty"`
	AstRisk             string   `json:"astRisk,omitempty"`
	Reasons             []string `json:"reasons,omitempty"`
}

type inspectOutput struct {
	Files               []fileReport `json:"files"`
	MaxRisk             string       `json:"maxRisk,omitempty"`
	MatchedCapabilities []string     `json:"matchedCapabilities"`
}

func main() {
	rootFlag := flag.String("root", ".", "repository root path")
	graphFlag := flag.String("graph", "", "path to agent_architecture_graph.json")
	flag.Parse()

	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve root: %v\n", err)
		os.Exit(1)
	}

	graph, err := loadGraph(root, *graphFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load graph: %v\n", err)
		os.Exit(1)
	}

	out := inspectFiles(root, flag.Args(), graph)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "encode output: %v\n", err)
		os.Exit(1)
	}
}

func loadGraph(root, explicit string) (graphFile, error) {
	candidates := []string{}
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	candidates = append(candidates,
		filepath.Join(root, "tooling", "agent_architecture_graph.json"),
		filepath.Join(root, "foundation", "tooling", "agent_architecture_graph.json"),
	)
	for _, candidate := range candidates {
		data, err := os.ReadFile(candidate)
		if err != nil {
			continue
		}
		var parsed graphFile
		if err := json.Unmarshal(data, &parsed); err != nil {
			return graphFile{}, fmt.Errorf("parse %s: %w", candidate, err)
		}
		return parsed, nil
	}
	return graphFile{}, nil
}

func inspectFiles(root string, paths []string, graph graphFile) inspectOutput {
	out := inspectOutput{
		Files:               make([]fileReport, 0, len(paths)),
		MatchedCapabilities: []string{},
	}
	capSet := map[string]struct{}{}
	for _, raw := range paths {
		if !strings.HasSuffix(raw, ".go") {
			continue
		}
		report := inspectGoFile(root, raw, graph)
		out.Files = append(out.Files, report)
		out.MaxRisk = higherRisk(out.MaxRisk, report.AstRisk)
		for _, capName := range report.MatchedCapabilities {
			capSet[capName] = struct{}{}
		}
	}
	for capName := range capSet {
		out.MatchedCapabilities = append(out.MatchedCapabilities, capName)
	}
	sort.Strings(out.MatchedCapabilities)
	return out
}

func inspectGoFile(root, rawPath string, graph graphFile) fileReport {
	absPath := rawPath
	if !filepath.IsAbs(absPath) {
		absPath = filepath.Join(root, rawPath)
	}
	report := fileReport{Path: rawPath}
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return report
	}
	report.Exists = true

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, absPath, nil, parser.ParseComments)
	if err != nil {
		report.AstRisk = "tier1"
		report.Signals = []string{"go:parse-error"}
		report.Reasons = []string{"Go parse failure requires conservative tier1 review"}
		return report
	}

	report.Package = file.Name.Name
	report.Imports = collectImports(file)
	report.Signals = collectSignals(file, report.Imports)

	capMatches := map[string]struct{}{}
	for _, imp := range report.Imports {
		classifyImport(imp, graph, &report, capMatches)
	}
	applySignalRisk(&report)

	for capName := range capMatches {
		report.MatchedCapabilities = append(report.MatchedCapabilities, capName)
	}
	sort.Strings(report.MatchedCapabilities)
	return report
}

func collectImports(file *ast.File) []string {
	seen := map[string]struct{}{}
	imports := make([]string, 0, len(file.Imports))
	for _, spec := range file.Imports {
		val := strings.Trim(spec.Path.Value, "\"")
		if _, ok := seen[val]; ok {
			continue
		}
		seen[val] = struct{}{}
		imports = append(imports, val)
	}
	sort.Strings(imports)
	return imports
}

func collectSignals(file *ast.File, imports []string) []string {
	signals := []string{}
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if strings.Contains(comment.Text, "goexperiment.simd") {
				signals = append(signals, "go:simd-build-tag")
			}
		}
	}
	for _, imp := range imports {
		if imp == "unsafe" {
			signals = append(signals, "go:unsafe")
		} else if imp == "C" {
			signals = append(signals, "go:cgo")
		} else if imp == "sync/atomic" {
			signals = append(signals, "go:atomic")
		} else if imp == "database/sql" {
			signals = append(signals, "go:sql")
		} else if imp == "crypto" || strings.HasPrefix(imp, "crypto/") {
			signals = append(signals, "go:crypto")
		}
	}
	sort.Strings(signals)
	return dedupeStrings(signals)
}

func classifyImport(imp string, graph graphFile, report *fileReport, capMatches map[string]struct{}) {
	for _, node := range graph.Capabilities {
		if packageMatchesNode(imp, node.GoPackages) {
			capMatches[node.Capability] = struct{}{}
			report.AstRisk = higherRisk(report.AstRisk, node.Risk)
			report.Reasons = append(report.Reasons, fmt.Sprintf("imports %s (%s: %s)", imp, node.Capability, node.Risk))
		}
	}
}

func packageMatchesNode(imp string, goPackages []string) bool {
	for _, pkg := range goPackages {
		if imp == pkg || strings.HasPrefix(imp, pkg+"/") {
			return true
		}
		suffix := extractModuleSuffix(pkg)
		if suffix != "" && (strings.HasSuffix(imp, suffix) || strings.Contains(imp, suffix+"/")) {
			return true
		}
	}
	return false
}

func extractModuleSuffix(pkg string) string {
	markers := []string{"/server-kit/go/", "/runtime-sdk/go/", "/runtime-transport/go/", "/config-contracts/go/"}
	for _, marker := range markers {
		idx := strings.Index(pkg, marker)
		if idx >= 0 {
			return pkg[idx:]
		}
	}
	return ""
}

func applySignalRisk(report *fileReport) {
	for _, sig := range report.Signals {
		switch sig {
		case "go:unsafe", "go:cgo", "go:crypto", "go:sql", "go:atomic", "go:simd-build-tag":
			report.AstRisk = higherRisk(report.AstRisk, "tier1")
			report.Reasons = append(report.Reasons, fmt.Sprintf("AST signal %s requires tier1", sig))
		}
	}
	report.Reasons = dedupeStrings(report.Reasons)
}

func higherRisk(a, b string) string {
	rank := map[string]int{"": 0, "tier3": 1, "tier2": 2, "tier1": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func dedupeStrings(items []string) []string {
	if len(items) == 0 {
		return items
	}
	out := make([]string, 0, len(items))
	prev := ""
	for _, item := range items {
		if item != prev {
			out = append(out, item)
			prev = item
		}
	}
	return out
}
