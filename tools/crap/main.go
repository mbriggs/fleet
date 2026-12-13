// go-crap computes per-function CRAP (Change Risk Anti-Patterns) scores for a Go module
// using only the Go standard library (go/ast + go test -coverprofile).
//
// CRAP(f) = CC(f)^2 * (1 - cov(f))^3 + CC(f)
//
// Usage:
//
//	go run go-crap.go [--config .crap.toml] [--coverprofile cover.out] [--threshold 30.0]
//	                  [--fail-above] [--uncovered-hints] [--top N] [--strict-allow]
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type config struct {
	threshold      float64
	missing        string
	uncoveredHints bool
	allow          []string
	exclude        []string
}

type covBlockKey struct {
	file      string
	startLine int
	startCol  int
	endLine   int
	endCol    int
}

type covBlock struct {
	covBlockKey
	numStmt int
	count   int64
}

type funcScore struct {
	file           string
	relPkg         string
	symbol         string
	shortName      string
	startLine      int
	startCol       int
	endLine        int
	endCol         int
	cc             int
	totalStmts     int
	coveredStmts   int
	cov            float64
	crap           float64
	allowed        bool
	uncoveredLines []string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		var exitErr exitCodeError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		fmt.Fprintf(os.Stderr, "go-crap: %v\n", err)
		os.Exit(2)
	}
}

type exitCodeError struct{ code int }

func (e exitCodeError) Error() string { return fmt.Sprintf("exit %d", e.code) }

func run(args []string) error {
	fsFlags := flag.NewFlagSet("go-crap", flag.ContinueOnError)
	cfgPath := fsFlags.String("config", ".crap.toml", "path to CRAP config file (optional)")
	coverPath := fsFlags.String("coverprofile", "", "existing go test -coverprofile output (runs go test if omitted)")
	thresholdFlag := fsFlags.Float64("threshold", -1, "CRAP threshold override (default 30.0 or config value)")
	failAbove := fsFlags.Bool("fail-above", false, "exit 1 if any non-allowlisted function exceeds threshold")
	uncoveredHints := fsFlags.Bool("uncovered-hints", false, "show uncovered line spans for failing functions")
	strictAllow := fsFlags.Bool("strict-allow", false, "exit 1 if any allowlist entry no longer exceeds threshold or does not match")
	topN := fsFlags.Int("top", 0, "limit printed rows (0 prints all failing functions or top 25 in report mode)")
	testFlags := fsFlags.String("test-flags", "-race -count=1", "extra flags passed to go test when generating coverage")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	root, modPath, err := findModuleRoot()
	if err != nil {
		return err
	}

	cfg := config{
		threshold: 30.0,
		missing:   "pessimistic",
	}
	resolvedCfgPath := *cfgPath
	if !filepath.IsAbs(resolvedCfgPath) {
		resolvedCfgPath = filepath.Join(root, resolvedCfgPath)
	}
	if _, err := os.Stat(resolvedCfgPath); err == nil {
		loaded, loadErr := parseConfigFile(resolvedCfgPath)
		if loadErr != nil {
			return fmt.Errorf("parsing %s: %w", resolvedCfgPath, loadErr)
		}
		cfg = loaded
	}
	if *thresholdFlag >= 0 {
		cfg.threshold = *thresholdFlag
	}
	if *uncoveredHints {
		cfg.uncoveredHints = true
	}

	profileFile := *coverPath
	if profileFile == "" {
		tmp, err := os.CreateTemp("", "go-crap-cover-*.out")
		if err != nil {
			return err
		}
		profileFile = tmp.Name()
		_ = tmp.Close()
		defer func() { _ = os.Remove(profileFile) }()

		if err := generateCoverage(root, profileFile, *testFlags); err != nil {
			return err
		}
	}

	blocksByFile, err := parseCoverProfile(profileFile, modPath)
	if err != nil {
		return err
	}

	funcs, err := scanModuleFuncs(root, cfg.exclude)
	if err != nil {
		return err
	}

	allowMatched := make(map[string]bool, len(cfg.allow))
	allowExceeded := make(map[string]bool, len(cfg.allow))

	for i := range funcs {
		scoreFunc(&funcs[i], blocksByFile[funcs[i].file], cfg.missing)
		if key, ok := matchAllow(funcs[i], cfg.allow); ok {
			allowMatched[key] = true
			funcs[i].allowed = true
			if funcs[i].crap > cfg.threshold {
				allowExceeded[key] = true
			}
		}
	}

	sort.Slice(funcs, func(i, j int) bool {
		if funcs[i].crap != funcs[j].crap {
			return funcs[i].crap > funcs[j].crap
		}
		if funcs[i].cc != funcs[j].cc {
			return funcs[i].cc > funcs[j].cc
		}
		if funcs[i].file != funcs[j].file {
			return funcs[i].file < funcs[j].file
		}
		return funcs[i].startLine < funcs[j].startLine
	})

	var violations []funcScore
	var allowlisted []funcScore
	crapLoad := 0.0
	maxCrap := 0.0
	for _, fn := range funcs {
		if fn.crap > maxCrap {
			maxCrap = fn.crap
		}
		if fn.crap > cfg.threshold {
			if fn.allowed {
				allowlisted = append(allowlisted, fn)
			} else {
				violations = append(violations, fn)
				crapLoad += fn.crap - cfg.threshold
			}
		}
	}

	var staleAllow []string
	for _, entry := range cfg.allow {
		if !allowMatched[entry] || !allowExceeded[entry] {
			staleAllow = append(staleAllow, entry)
		}
	}

	rowsToPrint := violations
	if !*failAbove {
		limit := *topN
		if limit <= 0 {
			limit = 25
		}
		if len(funcs) < limit {
			limit = len(funcs)
		}
		rowsToPrint = funcs[:limit]
	} else if *topN > 0 && len(rowsToPrint) > *topN {
		rowsToPrint = rowsToPrint[:*topN]
	}

	if len(rowsToPrint) > 0 {
		fmt.Printf("%8s  %4s  %6s  %-44s  %s\n", "CRAP", "CC", "COV", "FUNCTION", "LOCATION")
		for _, fn := range rowsToPrint {
			tag := ""
			if fn.allowed && fn.crap > cfg.threshold {
				tag = " [allowed]"
			}
			fmt.Printf("%8.1f  %4d  %5.1f%%  %-44s  %s:%d%s\n",
				fn.crap, fn.cc, fn.cov*100.0, fn.symbol, fn.file, fn.startLine, tag)
			if cfg.uncoveredHints && fn.crap > cfg.threshold && len(fn.uncoveredLines) > 0 {
				fmt.Printf("          uncovered lines: %s\n", strings.Join(fn.uncoveredLines, ", "))
			}
		}
	}

	fmt.Printf("go-crap: %d functions, %d over %.1f (%d allowlisted), max %.1f, CRAP load %.1f\n",
		len(funcs), len(violations), cfg.threshold, len(allowlisted), maxCrap, crapLoad)

	if len(staleAllow) > 0 {
		fmt.Fprintf(os.Stderr, "go-crap: stale allowlist entries (under threshold or missing): %s\n", strings.Join(staleAllow, ", "))
		if *strictAllow {
			return exitCodeError{code: 1}
		}
	}
	if *failAbove && len(violations) > 0 {
		return exitCodeError{code: 1}
	}
	return nil
}

func findModuleRoot() (string, string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	for {
		modFile := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(modFile); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				trimmed := strings.TrimSpace(line)
				if rest, ok := strings.CutPrefix(trimmed, "module "); ok {
					return dir, strings.TrimSpace(rest), nil
				}
			}
			return "", "", fmt.Errorf("module directive not found in %s", modFile)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", errors.New("could not find go.mod in current or parent directories")
		}
		dir = parent
	}
}

func generateCoverage(root, profileFile, extraFlags string) error {
	args := []string{"test"}
	args = append(args, strings.Fields(extraFlags)...)
	args = append(args, "-covermode=atomic", "-coverpkg=./...", "-coverprofile="+profileFile, "./...")
	cmd := exec.CommandContext(context.Background(), "go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func parseCoverProfile(profilePath, modPath string) (map[string][]covBlock, error) {
	f, err := os.Open(profilePath)
	if err != nil {
		return nil, fmt.Errorf("opening coverprofile %s: %w", profilePath, err)
	}
	defer func() { _ = f.Close() }()

	dedup := make(map[covBlockKey]*covBlock)
	prefix := modPath + "/"

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if first && strings.HasPrefix(line, "mode:") {
			first = false
			continue
		}
		first = false

		blk, ok := parseCoverLine(line, prefix)
		if !ok {
			continue
		}
		if prev, exists := dedup[blk.covBlockKey]; exists {
			if blk.count > prev.count {
				prev.count = blk.count
			}
		} else {
			b := blk
			dedup[blk.covBlockKey] = &b
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading coverprofile: %w", err)
	}

	byFile := make(map[string][]covBlock)
	for _, b := range dedup {
		byFile[b.file] = append(byFile[b.file], *b)
	}
	for file := range byFile {
		sort.Slice(byFile[file], func(i, j int) bool {
			if byFile[file][i].startLine != byFile[file][j].startLine {
				return byFile[file][i].startLine < byFile[file][j].startLine
			}
			return byFile[file][i].startCol < byFile[file][j].startCol
		})
	}
	return byFile, nil
}

func parseCoverLine(line, modPrefix string) (covBlock, bool) {
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return covBlock{}, false
	}
	colon := strings.LastIndexByte(fields[0], ':')
	if colon <= 0 {
		return covBlock{}, false
	}
	rawFile := fields[0][:colon]
	if !strings.HasPrefix(rawFile, modPrefix) {
		return covBlock{}, false
	}
	relFile := strings.TrimPrefix(rawFile, modPrefix)

	spanParts := strings.Split(fields[0][colon+1:], ",")
	if len(spanParts) != 2 {
		return covBlock{}, false
	}
	sLine, sCol, ok1 := parseLineCol(spanParts[0])
	eLine, eCol, ok2 := parseLineCol(spanParts[1])
	if !ok1 || !ok2 {
		return covBlock{}, false
	}
	numStmt, err1 := strconv.Atoi(fields[1])
	count, err2 := strconv.ParseInt(fields[2], 10, 64)
	if err1 != nil || err2 != nil {
		return covBlock{}, false
	}
	return covBlock{
		covBlockKey: covBlockKey{
			file:      relFile,
			startLine: sLine,
			startCol:  sCol,
			endLine:   eLine,
			endCol:    eCol,
		},
		numStmt: numStmt,
		count:   count,
	}, true
}

func parseLineCol(s string) (int, int, bool) {
	a, b, ok := strings.Cut(s, ".")
	if !ok {
		return 0, 0, false
	}
	l, err1 := strconv.Atoi(a)
	c, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return l, c, true
}

func scanModuleFuncs(root string, excludes []string) ([]funcScore, error) {
	var out []funcScore
	skipDirs := map[string]bool{
		".git": true, "vendor": true, "node_modules": true, "target": true,
		"tmp": true, ".claude": true, "testdata": true,
	}

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if isExcluded(slashRel, excludes) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		if matched, _ := build.Default.MatchFile(filepath.Dir(p), d.Name()); !matched {
			return nil
		}
		if isExcluded(slashRel, excludes) {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if isGeneratedFile(src) {
			return nil
		}
		fset := token.NewFileSet()
		fileAST, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", slashRel, err)
		}
		pkgDir := path.Dir(slashRel)
		for _, decl := range fileAST.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			start := fset.Position(fn.Pos())
			end := fset.Position(fn.End())
			short := formatFuncName(fn)
			symbol := pkgDir + "." + short
			if pkgDir == "." {
				symbol = short
			}
			out = append(out, funcScore{
				file:       slashRel,
				relPkg:     pkgDir,
				symbol:     symbol,
				shortName:  short,
				startLine:  start.Line,
				startCol:   start.Column,
				endLine:    end.Line,
				endCol:     end.Column,
				cc:         cyclomaticComplexity(fn.Body),
				totalStmts: 0,
			})
		}
		return nil
	})
	return out, err
}

func isGeneratedFile(src []byte) bool {
	limit := len(src)
	if limit > 2048 {
		limit = 2048
	}
	for _, line := range strings.Split(string(src[:limit]), "\n") {
		if strings.HasPrefix(line, "// Code generated ") && strings.HasSuffix(strings.TrimSpace(line), " DO NOT EDIT.") {
			return true
		}
	}
	return false
}

func isExcluded(slashRel string, excludes []string) bool {
	for _, pat := range excludes {
		clean := strings.TrimSuffix(strings.TrimSpace(pat), "/")
		if clean == "" {
			continue
		}
		if slashRel == clean || strings.HasPrefix(slashRel, clean+"/") {
			return true
		}
		if matched, _ := path.Match(clean, slashRel); matched {
			return true
		}
	}
	return false
}

func formatFuncName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := formatExpr(fn.Recv.List[0].Type)
	return "(" + recv + ")." + fn.Name.Name
}

func formatExpr(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + formatExpr(t.X)
	case *ast.IndexExpr:
		return formatExpr(t.X)
	case *ast.IndexListExpr:
		return formatExpr(t.X)
	default:
		return "_"
	}
}

func cyclomaticComplexity(body *ast.BlockStmt) int {
	cc := 1
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			cc++
		case *ast.CaseClause:
			if len(node.List) > 0 {
				cc++
			}
		case *ast.CommClause:
			if node.Comm != nil {
				cc++
			}
		case *ast.BinaryExpr:
			if node.Op == token.LAND || node.Op == token.LOR {
				cc++
			}
		}
		return true
	})
	return cc
}

func scoreFunc(fn *funcScore, fileBlocks []covBlock, missingMode string) {
	total := 0
	covered := 0
	var uncovered []string
	for _, b := range fileBlocks {
		if !posInSpan(b.startLine, b.startCol, fn.startLine, fn.startCol, fn.endLine, fn.endCol) {
			continue
		}
		total += b.numStmt
		if b.count > 0 {
			covered += b.numStmt
		} else if len(uncovered) < 6 {
			if b.startLine == b.endLine {
				uncovered = append(uncovered, fmt.Sprintf("L%d", b.startLine))
			} else {
				uncovered = append(uncovered, fmt.Sprintf("L%d-%d", b.startLine, b.endLine))
			}
		}
	}
	fn.totalStmts = total
	fn.coveredStmts = covered
	fn.uncoveredLines = uncovered

	switch {
	case total > 0:
		fn.cov = float64(covered) / float64(total)
	case len(fileBlocks) == 0 && missingMode != "optimistic":
		fn.cov = 0.0
	default:
		fn.cov = 1.0
	}
	uncov := 1.0 - fn.cov
	fn.crap = float64(fn.cc*fn.cc)*uncov*uncov*uncov + float64(fn.cc)
}

func posInSpan(line, col, sLine, sCol, eLine, eCol int) bool {
	if line < sLine || line > eLine {
		return false
	}
	if line == sLine && col < sCol {
		return false
	}
	if line == eLine && col > eCol {
		return false
	}
	return true
}

func matchAllow(fn funcScore, allow []string) (string, bool) {
	bareMethod := fn.shortName
	if dot := strings.LastIndexByte(bareMethod, '.'); dot >= 0 {
		bareMethod = bareMethod[dot+1:]
	}
	for _, entry := range allow {
		if entry == fn.symbol || entry == fn.shortName || entry == bareMethod || entry == fn.file+":"+fn.shortName {
			return entry, true
		}
	}
	return "", false
}

func parseConfigFile(cfgPath string) (config, error) {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return config{}, err
	}
	cfg := config{
		threshold: 30.0,
		missing:   "pessimistic",
	}
	lines := strings.Split(string(data), "\n")
	var currentList string
	for i := 0; i < len(lines); i++ {
		line := stripTOMLComment(lines[i])
		if line == "" {
			continue
		}
		if currentList != "" {
			items, done := parseTOMLArrayFragment(line)
			appendConfigList(&cfg, currentList, items)
			if done {
				currentList = ""
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "threshold":
			v, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return config{}, fmt.Errorf("invalid threshold %q: %w", val, err)
			}
			cfg.threshold = v
		case "missing":
			cfg.missing = strings.Trim(val, `"'`)
		case "uncovered-hints", "uncovered_hints":
			cfg.uncoveredHints = val == "true"
		case "allow", "exclude":
			if rest, ok := strings.CutPrefix(val, "["); ok {
				items, done := parseTOMLArrayFragment(rest)
				appendConfigList(&cfg, key, items)
				if !done {
					currentList = key
				}
			}
		}
	}
	return cfg, nil
}

func stripTOMLComment(line string) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		if line[i] == '"' && (i == 0 || line[i-1] != '\\') {
			inQuote = !inQuote
		} else if line[i] == '#' && !inQuote {
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

func parseTOMLArrayFragment(s string) ([]string, bool) {
	done := false
	if idx := strings.IndexByte(s, ']'); idx >= 0 {
		s = s[:idx]
		done = true
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		out = append(out, strings.Trim(p, `"'`))
	}
	return out, done
}

func appendConfigList(cfg *config, name string, items []string) {
	switch name {
	case "allow":
		cfg.allow = append(cfg.allow, items...)
	case "exclude":
		cfg.exclude = append(cfg.exclude, items...)
	}
}
