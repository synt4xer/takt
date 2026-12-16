package plan

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/synt4xer/takt/internal/vcs"
)

const (
	MaxContextFileBytes    = 24 * 1024
	ContextBudgetWarnLines = 800
	ContextBudgetWarnBytes = 32 * 1024
)

var (
	contextRangeRegex     = regexp.MustCompile(`^(.+):(\d+)-(\d+)$`)
	reqFileCandidateRegex = regexp.MustCompile(`(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+|[A-Za-z0-9_.-]+\.(?:go|ts|tsx|js|jsx|py|rs|sql|json|yaml|yml|md|templ|css|sh)\b`)
)

// ParseContextFileSpec parses path[:start-end] or path#Symbol specifications.
func ParseContextFileSpec(spec string) (string, int, int, bool, error) {
	relPath, startLine, endLine, symbol, hasRange, err := ParseContextSpec(spec)
	if err != nil {
		return "", 0, 0, false, err
	}
	if symbol != "" {
		return relPath + "#" + symbol, 0, 0, false, nil
	}
	return relPath, startLine, endLine, hasRange, nil
}

// ParseContextSpec parses a context_files entry into path, line range, or symbol name.
func ParseContextSpec(spec string) (string, int, int, string, bool, error) {
	trimmed := strings.TrimSpace(spec)
	if m := contextRangeRegex.FindStringSubmatch(trimmed); m != nil {
		startLine, err1 := strconv.Atoi(m[2])
		endLine, err2 := strconv.Atoi(m[3])
		if err1 != nil || err2 != nil || startLine < 1 || endLine < startLine {
			return "", 0, 0, "", false, fmt.Errorf("invalid line range in %q", spec)
		}
		return m[1], startLine, endLine, "", true, nil
	}
	if hashIdx := strings.LastIndex(trimmed, "#"); hashIdx > 0 && hashIdx < len(trimmed)-1 {
		filePart := strings.TrimSpace(trimmed[:hashIdx])
		symPart := strings.TrimSpace(trimmed[hashIdx+1:])
		if filePart != "" && symPart != "" && !strings.ContainsAny(symPart, " \t/\\") {
			return filePart, 0, 0, symPart, false, nil
		}
	}
	return trimmed, 0, 0, "", false, nil
}

// SliceContextLines extracts 1-based inclusive line range [startLine, endLine] with line numbers.
func SliceContextLines(data []byte, startLine, endLine int) (string, error) {
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if startLine > len(lines) {
		return "", fmt.Errorf("line range %d-%d out of bounds (file has %d lines)", startLine, endLine, len(lines))
	}
	end := endLine
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	for ln := startLine; ln <= end; ln++ {
		if ln > startLine {
			b.WriteByte('\n')
		}
		b.WriteString(fmt.Sprintf("%4d: %s", ln, lines[ln-1]))
	}
	return b.String(), nil
}

// NumberContextLines prefixes each line in data with "L<num>: ".
func NumberContextLines(data []byte) string {
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	if raw == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(fmt.Sprintf("L%d: %s", i+1, line))
	}
	return b.String()
}

// TruncateUTF8Safe truncates s to at most maxBytes on a UTF-8 rune and newline boundary.
func TruncateUTF8Safe(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	if maxBytes <= 0 {
		return "", true
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if nl := strings.LastIndexByte(s[:cut], '\n'); nl > 0 {
		cut = nl
	}
	return s[:cut], true
}

// ResolveSymbolLineRange locates symbol in data via Go AST or generic language regex.
func ResolveSymbolLineRange(relPath string, data []byte, symbol string) (int, int, error) {
	if strings.HasSuffix(strings.ToLower(relPath), ".go") {
		if startLine, endLine, ok := resolveGoSymbolLineRange(data, symbol); ok {
			return startLine, endLine, nil
		}
	}
	if startLine, endLine, ok := resolveGenericSymbolLineRange(data, symbol); ok {
		return startLine, endLine, nil
	}
	return 0, 0, fmt.Errorf("symbol %q not found in %s", symbol, relPath)
}

func resolveGoSymbolLineRange(data []byte, symbol string) (int, int, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", data, parser.ParseComments)
	if err != nil || file == nil {
		return 0, 0, false
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil && d.Name.Name == symbol {
				return fset.Position(d.Pos()).Line, fset.Position(d.End()).Line, true
			}
			if d.Recv != nil && len(d.Recv.List) > 0 && d.Name != nil {
				recvName := goExprBaseName(d.Recv.List[0].Type)
				if recvName != "" && recvName+"."+d.Name.Name == symbol {
					return fset.Position(d.Pos()).Line, fset.Position(d.End()).Line, true
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name != nil && s.Name.Name == symbol {
						return fset.Position(d.Pos()).Line, fset.Position(d.End()).Line, true
					}
				case *ast.ValueSpec:
					for _, id := range s.Names {
						if id.Name == symbol {
							return fset.Position(d.Pos()).Line, fset.Position(d.End()).Line, true
						}
					}
				}
			}
		}
	}
	return 0, 0, false
}

func goExprBaseName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return goExprBaseName(e.X)
	case *ast.IndexExpr:
		return goExprBaseName(e.X)
	case *ast.IndexListExpr:
		return goExprBaseName(e.X)
	default:
		return ""
	}
}

func resolveGenericSymbolLineRange(data []byte, symbol string) (int, int, bool) {
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	quoted := regexp.QuoteMeta(symbol)
	declRe := regexp.MustCompile(`(?m)^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?(?:pub\s+)?(?:function|class|interface|type|const|let|var|def|fn|struct|impl|enum)\s+` + quoted + `\b`)
	startIdx := -1
	for i, line := range lines {
		if declRe.MatchString(line) {
			startIdx = i
			break
		}
	}
	if startIdx == -1 {
		return 0, 0, false
	}

	braceDepth := 0
	sawBrace := false
	endIdx := startIdx
	for i := startIdx; i < len(lines) && i < startIdx+200; i++ {
		line := lines[i]
		opens := strings.Count(line, "{")
		closes := strings.Count(line, "}")
		if opens > 0 {
			sawBrace = true
		}
		braceDepth += opens - closes
		endIdx = i
		if sawBrace && braceDepth <= 0 {
			break
		}
		if !sawBrace && i > startIdx {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
				endIdx = i - 1
				break
			}
		}
	}
	return startIdx + 1, endIdx + 1, true
}

// MeasureContextFileSpec returns line count, byte size, and whether spec is sliced.
func MeasureContextFileSpec(baseDir, spec string) (int, int, bool, error) {
	relPath, startLine, endLine, symbol, hasRange, specErr := ParseContextSpec(spec)
	if specErr != nil {
		return 0, 0, false, specErr
	}
	norm := vcs.NormalizeRelPath(relPath)
	fullPath := filepath.Join(baseDir, filepath.FromSlash(norm))
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return 0, 0, hasRange || symbol != "", err
	}
	content := string(data)
	isSliced := hasRange || symbol != ""
	if symbol != "" {
		sStart, sEnd, symErr := ResolveSymbolLineRange(norm, data, symbol)
		if symErr != nil {
			return 0, 0, true, symErr
		}
		sliced, sliceErr := SliceContextLines(data, sStart, sEnd)
		if sliceErr != nil {
			return 0, 0, true, sliceErr
		}
		content = sliced
	} else if hasRange {
		sliced, sliceErr := SliceContextLines(data, startLine, endLine)
		if sliceErr != nil {
			return 0, 0, true, sliceErr
		}
		content = sliced
	}
	if content == "" {
		return 0, 0, isSliced, nil
	}
	lines := strings.Count(content, "\n") + 1
	if strings.HasSuffix(content, "\n") {
		lines--
	}
	return lines, len(content), isSliced, nil
}

// CheckContextBudgets emits [BUDGET] warnings for tasks exceeding line or byte thresholds.
func CheckContextBudgets(repoRoot string, p *Plan) []string {
	if p == nil {
		return nil
	}
	sharedLines, sharedBytes := 0, 0
	var sharedLargeUnsliced []string
	for _, cf := range p.SharedContext {
		lines, sizeBytes, hasRange, err := MeasureContextFileSpec(repoRoot, cf)
		if err != nil {
			continue
		}
		sharedLines += lines
		sharedBytes += sizeBytes
		if !hasRange && (lines > 400 || sizeBytes > 16*1024) {
			sharedLargeUnsliced = append(sharedLargeUnsliced, cf)
		}
	}

	var warnings []string
	for _, t := range p.Tasks {
		if t.Status == StatusDone {
			continue
		}
		totalLines := sharedLines
		totalBytes := sharedBytes
		var largeUnsliced []string
		largeUnsliced = append(largeUnsliced, sharedLargeUnsliced...)

		for _, cf := range t.ContextFiles {
			lines, sizeBytes, hasRange, err := MeasureContextFileSpec(repoRoot, cf)
			if err != nil {
				continue
			}
			totalLines += lines
			totalBytes += sizeBytes
			if !hasRange && (lines > 400 || sizeBytes > 16*1024) {
				largeUnsliced = append(largeUnsliced, cf)
			}
		}

		if totalLines > ContextBudgetWarnLines || totalBytes > ContextBudgetWarnBytes {
			msg := fmt.Sprintf("[BUDGET] %s: preloaded context is %d lines (%.1fKB) [threshold %d lines / %.0fKB]",
				t.ID, totalLines, float64(totalBytes)/1024.0, ContextBudgetWarnLines, float64(ContextBudgetWarnBytes)/1024.0)
			if len(largeUnsliced) > 0 {
				msg += fmt.Sprintf("; consider :start-end ranges for: %s", strings.Join(largeUnsliced, ", "))
			}
			warnings = append(warnings, msg)
		}
	}
	return warnings
}

// PromoteSharedContext promotes read-only context_files used by >= 2 tasks into Plan.SharedContext.
func PromoteSharedContext(p *Plan) {
	if p == nil || len(p.Tasks) < 2 {
		return
	}
	existingShared := make(map[string]bool, len(p.SharedContext))
	for _, sc := range p.SharedContext {
		existingShared[strings.TrimSpace(sc)] = true
	}

	counts := make(map[string]int)
	for _, t := range p.Tasks {
		if t.Status == StatusDone {
			continue
		}
		seenTask := make(map[string]bool, len(t.ContextFiles))
		for _, cf := range t.ContextFiles {
			trimmed := strings.TrimSpace(cf)
			if trimmed == "" || seenTask[trimmed] {
				continue
			}
			seenTask[trimmed] = true
			rel, _, _, _, _, err := ParseContextSpec(trimmed)
			if err != nil {
				continue
			}
			norm := vcs.NormalizeRelPath(rel)
			isWritable := false
			for _, other := range p.Tasks {
				if vcs.MatchesAllowlist(norm, other.WritableFiles) {
					isWritable = true
					break
				}
			}
			if !isWritable {
				counts[trimmed]++
			}
		}
	}

	promoted := make(map[string]bool)
	var added []string
	for spec, c := range counts {
		if c >= 2 {
			promoted[spec] = true
			if !existingShared[spec] {
				existingShared[spec] = true
				added = append(added, spec)
			}
		}
	}
	if len(added) == 0 && len(promoted) == 0 {
		return
	}
	sort.Strings(added)
	p.SharedContext = append(p.SharedContext, added...)

	for i := range p.Tasks {
		if p.Tasks[i].Status == StatusDone || len(p.Tasks[i].ContextFiles) == 0 {
			continue
		}
		filtered := make([]string, 0, len(p.Tasks[i].ContextFiles))
		for _, cf := range p.Tasks[i].ContextFiles {
			if !promoted[strings.TrimSpace(cf)] {
				filtered = append(filtered, cf)
			}
		}
		p.Tasks[i].ContextFiles = filtered
	}
}

// CheckRequirementsReferences warns when requirements mention existing repo files missing from writable_files/context_files.
func CheckRequirementsReferences(repoRoot string, t Task, sharedContext []string) []string {
	var warnings []string
	seen := make(map[string]bool)
	for _, req := range t.Requirements {
		for _, tok := range reqFileCandidateRegex.FindAllString(req, -1) {
			norm := vcs.NormalizeRelPath(strings.Trim(tok, ".,:;`'\"()[]"))
			if norm == "" || seen[norm] {
				continue
			}
			if vcs.MatchesAllowlist(norm, t.WritableFiles) {
				continue
			}
			covered := false
			for _, cf := range append(append([]string(nil), t.ContextFiles...), sharedContext...) {
				rel, _, _, _, _, err := ParseContextSpec(cf)
				if err == nil && vcs.NormalizeRelPath(rel) == norm {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			if info, statErr := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(norm))); statErr == nil && !info.IsDir() {
				seen[norm] = true
				warnings = append(warnings, fmt.Sprintf("[WARN] %s: requirement references %q which is not in writable_files or context_files", t.ID, norm))
			}
		}
	}
	return warnings
}
