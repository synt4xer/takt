package plan

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/synt4xer/takt/internal/vcs"
)

// DefaultNeighborhoodBudgetBytes caps prefetched neighbor context per task.
const DefaultNeighborhoodBudgetBytes = 24 * 1024

// WritableSkeletonThresholdBytes is the size above which an existing writable
// file is preloaded as a skeleton instead of in full in skeleton mode.
const WritableSkeletonThresholdBytes = 12 * 1024

// ContextPackMode selects how automatically packed context is rendered.
type ContextPackMode string

const (
	ContextPackSkeleton ContextPackMode = "skeleton"
	ContextPackFull     ContextPackMode = "full"
	ContextPackOff      ContextPackMode = "off"
)

// NormalizeContextPackMode canonicalizes a mode string; empty/unknown means skeleton.
func NormalizeContextPackMode(s string) ContextPackMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "full":
		return ContextPackFull
	case "off", "none", "disabled":
		return ContextPackOff
	default:
		return ContextPackSkeleton
	}
}

// ResolveContextPackModeFromEnv reads TAKT_CONTEXT_PACK_MODE (default skeleton).
func ResolveContextPackModeFromEnv() ContextPackMode {
	return NormalizeContextPackMode(os.Getenv("TAKT_CONTEXT_PACK_MODE"))
}

var relImportRegex = regexp.MustCompile(`(?:from\s+|import\s*\(?\s*|require\(\s*)['"](\.\.?/[^'"]+)['"]`)

type cachedContextPack struct {
	CommitSHA string   `json:"commit_sha"`
	SeedKey   string   `json:"seed_key"`
	Files     []string `json:"files"`
}

type rankedCandidate struct {
	path string
	rank int // 1=test, 2=referenced import, 3=same-dir sibling
}

// PackTaskContext discovers lightweight related-test and local-import neighbor files
// for a task within a strict byte budget, caching results per commit SHA under .takt/cache.
// It uses the mode from TAKT_CONTEXT_PACK_MODE (default skeleton); "off" disables packing.
func PackTaskContext(cacheRoot, baselineDir, commitSHA string, t Task, sharedContext []string, budgetBytes int) []string {
	return PackTaskContextWithMode(cacheRoot, baselineDir, commitSHA, t, sharedContext, budgetBytes, ResolveContextPackModeFromEnv())
}

// PackTaskContextWithMode is PackTaskContext with an explicit context_pack mode.
// Candidates are relevance-ranked (direct tests, then symbol-referenced/imported
// files, then same-directory siblings) and fitted to budgetBytes in that order;
// budget accounting uses on-disk file size (a conservative upper bound for skeletons).
func PackTaskContextWithMode(cacheRoot, baselineDir, commitSHA string, t Task, sharedContext []string, budgetBytes int, mode ContextPackMode) []string {
	if NormalizeContextPackMode(string(mode)) == ContextPackOff {
		return nil
	}
	if strings.TrimSpace(baselineDir) == "" {
		return nil
	}
	if budgetBytes <= 0 {
		budgetBytes = DefaultNeighborhoodBudgetBytes
	}

	excluded := make(map[string]bool)
	for _, s := range sharedContext {
		if rel, _, _, _, _, err := ParseContextSpec(s); err == nil {
			excluded[vcs.NormalizeRelPath(rel)] = true
		}
	}
	var seeds []string
	for _, f := range t.WritableFiles {
		norm := vcs.NormalizeRelPath(f)
		if norm != "" && !strings.Contains(norm, "*") {
			seeds = append(seeds, norm)
			excluded[norm] = true
		}
	}
	for _, c := range t.ContextFiles {
		if rel, _, _, _, _, err := ParseContextSpec(c); err == nil {
			norm := vcs.NormalizeRelPath(rel)
			if norm != "" {
				seeds = append(seeds, norm)
				excluded[norm] = true
			}
		}
	}
	if len(seeds) == 0 {
		return nil
	}
	sort.Strings(seeds)

	seedKey := strings.Join(seeds, "|") + "|" + string(NormalizeContextPackMode(string(mode)))
	var cachePath string
	if strings.TrimSpace(cacheRoot) != "" && strings.TrimSpace(commitSHA) != "" {
		sum := sha256.Sum256([]byte(commitSHA + "\n" + seedKey))
		cachePath = filepath.Join(cacheRoot, ".takt", "cache", "ctx_"+hex.EncodeToString(sum[:8])+".json")
		if data, err := os.ReadFile(cachePath); err == nil {
			var cached cachedContextPack
			if json.Unmarshal(data, &cached) == nil && cached.CommitSHA == commitSHA && cached.SeedKey == seedKey {
				return fitContextBudget(baselineDir, cached.Files, excluded, budgetBytes)
			}
		}
	}

	modulePath := readGoModulePath(baselineDir)
	bestRank := make(map[string]int)
	for _, seed := range seeds {
		for _, cand := range discoverRankedNeighborsForFile(baselineDir, seed, modulePath) {
			norm := vcs.NormalizeRelPath(cand.path)
			if norm == "" || excluded[norm] {
				continue
			}
			if cur, ok := bestRank[norm]; !ok || cand.rank < cur {
				bestRank[norm] = cand.rank
			}
		}
	}

	candidates := make([]string, 0, len(bestRank))
	for c := range bestRank {
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if bestRank[candidates[i]] != bestRank[candidates[j]] {
			return bestRank[candidates[i]] < bestRank[candidates[j]]
		}
		return candidates[i] < candidates[j]
	})

	if cachePath != "" {
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err == nil {
			payload, _ := json.Marshal(cachedContextPack{
				CommitSHA: commitSHA,
				SeedKey:   seedKey,
				Files:     candidates,
			})
			_ = os.WriteFile(cachePath, payload, 0o644)
		}
	}

	return fitContextBudget(baselineDir, candidates, excluded, budgetBytes)
}

func fitContextBudget(baselineDir string, candidates []string, excluded map[string]bool, budgetBytes int) []string {
	var packed []string
	used := 0
	for _, rel := range candidates {
		if excluded[rel] {
			continue
		}
		full := filepath.Join(baselineDir, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		sz := int(info.Size())
		if sz > MaxContextFileBytes {
			sz = MaxContextFileBytes
		}
		if used+sz > budgetBytes {
			continue
		}
		used += sz
		packed = append(packed, rel)
		excluded[rel] = true
	}
	return packed
}

func discoverRankedNeighborsForFile(rootDir, relPath, modulePath string) []rankedCandidate {
	var out []rankedCandidate
	add := func(p string, rank int) {
		if strings.TrimSpace(p) != "" {
			out = append(out, rankedCandidate{path: p, rank: rank})
		}
	}
	// Rank 1: direct test file for this seed.
	if strings.HasSuffix(relPath, ".go") {
		base := strings.TrimSuffix(relPath, ".go")
		if !strings.HasSuffix(base, "_test") {
			add(base+"_test.go", 1)
		}
	}
	// existing neighbors keep their finer ranks
	if strings.HasSuffix(relPath, "_test.go") {
		add(strings.TrimSuffix(relPath, "_test.go")+".go", 1)
	}
	// Rank 2: files this seed references (imports/requires, or symbols it uses).
	for _, imp := range discoverReferencedFiles(rootDir, relPath, modulePath) {
		add(imp, 2)
	}
	// Rank 3: same-directory siblings.
	for _, sib := range discoverSameDirSiblings(rootDir, relPath) {
		add(sib, 3)
	}
	return out
}

func discoverSameDirSiblings(rootDir, relPath string) []string {
	absDir := filepath.Join(rootDir, filepath.FromSlash(filepath.Dir(filepath.FromSlash(relPath))))
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !isPackedContextFile(e.Name()) {
			continue
		}
		out = append(out, filepath.Join(filepath.Dir(relPath), e.Name()))
	}
	sort.Strings(out)
	return out
}

func discoverReferencedFiles(rootDir, relPath, modulePath string) []string {
	data, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(relPath)))
	if err != nil {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(relPath))
	if ext == ".go" {
		return goReferencedFiles(data, rootDir, relPath, modulePath)
	}
	return textReferencedFiles(string(data), rootDir, relPath)
}

// goReferencedFiles maps local imports in relPath to files in those packages
// that define symbols referenced by relPath (falling back to all package files).
func goReferencedFiles(data []byte, rootDir, relPath, modulePath string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, data, parser.ImportsOnly)
	if err != nil {
		return nil
	}
	var out []string
	for _, imp := range file.Imports {
		p := strings.Trim(imp.Path.Value, "\"")
		if modulePath == "" || !strings.HasPrefix(p, modulePath+"/") {
			continue
		}
		ver := p[len(modulePath):]
		relDir := strings.TrimPrefix(ver, "/")
		out = append(out, filesDefiningReferencedSymbols(rootDir, relDir, data)...)
	}
	return out
}

func filesDefiningReferencedSymbols(rootDir, relDir string, seedData []byte) []string {
	absDir := filepath.Join(rootDir, filepath.FromSlash(relDir))
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil
	}
	seed := string(seedData)
	var hits, all []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		rel := filepath.Join(relDir, e.Name())
		all = append(all, rel)
		data, rErr := os.ReadFile(filepath.Join(absDir, e.Name()))
		if rErr != nil {
			continue
		}
		for _, sym := range definedSymbols(data) {
			if strings.Contains(seed, sym) {
				hits = append(hits, rel)
				break
			}
		}
	}
	if len(hits) > 0 {
		return hits
	}
	return all
}

func definedSymbols(data []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", data, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var syms []string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil {
				syms = append(syms, d.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name != nil {
						syms = append(syms, s.Name.Name)
					}
				case *ast.ValueSpec:
					for _, id := range s.Names {
						syms = append(syms, id.Name)
					}
				}
			}
		}
	}
	return syms
}

var importRefRegex = regexp.MustCompile(`(?:from|import|require\s*\(\s*)["'](\.[^"']+)["']`)

func textReferencedFiles(content, rootDir, relPath string) []string {
	var out []string
	baseDir := filepath.Dir(relPath)
	for _, m := range importRefRegex.FindAllStringSubmatch(content, -1) {
		target := filepath.Join(baseDir, m[1])
		for _, cand := range []string{target, target + ".ts", target + ".tsx", target + ".js", target + ".py"} {
			if fileExists(filepath.Join(rootDir, filepath.FromSlash(cand))) {
				out = append(out, cand)
				break
			}
		}
	}
	return out
}

// isPackedContextFile reports whether name has a packable source extension.
func isPackedContextFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rs", ".java", ".c", ".h", ".cpp", ".hpp", ".cs":
		return true
	}
	return false
}

func discoverNeighborsForFile(rootDir, relPath, modulePath string) []string {
	var out []string
	ext := strings.ToLower(filepath.Ext(relPath))
	baseNoExt := strings.TrimSuffix(relPath, ext)
	dir := filepath.Dir(relPath)

	// 1. Related test files
	var testCandidates []string
	switch ext {
	case ".go":
		if !strings.HasSuffix(relPath, "_test.go") {
			testCandidates = append(testCandidates, baseNoExt+"_test.go")
		}
	case ".ts", ".tsx", ".js", ".jsx":
		for _, suffix := range []string{".test" + ext, ".spec" + ext} {
			testCandidates = append(testCandidates, baseNoExt+suffix)
		}
	case ".py":
		baseName := strings.TrimSuffix(filepath.Base(relPath), ".py")
		testCandidates = append(testCandidates,
			filepath.ToSlash(filepath.Join(dir, "test_"+baseName+".py")),
			filepath.ToSlash(filepath.Join(dir, baseName+"_test.py")),
		)
	}
	for _, tc := range testCandidates {
		if fileExists(filepath.Join(rootDir, filepath.FromSlash(tc))) {
			out = append(out, tc)
		}
	}

	fullPath := filepath.Join(rootDir, filepath.FromSlash(relPath))
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return out
	}

	// 2. Local imports & same-directory Go package siblings
	if ext == ".go" {
		if entries, err := os.ReadDir(filepath.Join(rootDir, filepath.FromSlash(dir))); err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
					out = append(out, filepath.ToSlash(filepath.Join(dir, e.Name())))
				}
			}
		}
		fset := token.NewFileSet()
		if f, err := parser.ParseFile(fset, fullPath, data, parser.ImportsOnly); err == nil && modulePath != "" {
			for _, imp := range f.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				if strings.HasPrefix(impPath, modulePath+"/") {
					subDir := strings.TrimPrefix(impPath, modulePath+"/")
					if entries, err := os.ReadDir(filepath.Join(rootDir, filepath.FromSlash(subDir))); err == nil {
						added := 0
						for _, e := range entries {
							if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
								out = append(out, filepath.ToSlash(filepath.Join(subDir, e.Name())))
								added++
								if added >= 2 {
									break
								}
							}
						}
					}
				}
			}
		}
	} else {
		for _, m := range relImportRegex.FindAllSubmatch(data, -1) {
			relTarget := string(m[1])
			joined := filepath.ToSlash(filepath.Clean(filepath.Join(dir, relTarget)))
			for _, candExt := range []string{"", ext, ".ts", ".tsx", ".js", ".py"} {
				cand := joined + candExt
				if fileExists(filepath.Join(rootDir, filepath.FromSlash(cand))) {
					out = append(out, cand)
					break
				}
			}
		}
	}

	return out
}

func readGoModulePath(rootDir string) string {
	data, err := os.ReadFile(filepath.Join(rootDir, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	return ""
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// ExtractGoSkeleton renders a Go source skeleton: package clause, imports,
// doc comments, and top-level declaration signatures with bodies stripped.
// Exported types keep their full definitions (struct fields, interface methods);
// unexported function bodies are stripped as well. It falls back to a regex
// skeleton on parse failure.
func ExtractGoSkeleton(data []byte) string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", data, parser.ParseComments)
	if err != nil || file == nil || file.Name == nil {
		return ExtractTextSkeleton(string(data))
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "// package %s\n", file.Name.Name)
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name != "" {
			fmt.Fprintf(&buf, "// import %s %s\n", imp.Name.Name, imp.Path.Value)
		} else {
			fmt.Fprintf(&buf, "// import %s\n", imp.Path.Value)
		}
	}
	for _, decl := range file.Decls {
		writeDocComment(&buf, decl)
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sig := cloneFuncDeclSkeleton(d)
			_ = format.Node(&buf, fset, sig)
			buf.WriteString("\n")
		case *ast.GenDecl:
			if d.Tok == token.TYPE {
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						writeDocComment(&buf, ts)
						_ = format.Node(&buf, fset, spec)
						buf.WriteString("\n")
					}
				}
			} else {
				// const/var blocks: keep names and types, drop initializers' bodies of literals? keep spec as-is minus func literals is overkill; keep names.
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						writeDocComment(&buf, vs)
						fmt.Fprintf(&buf, "%s %s", d.Tok.String(), joinNames(vs.Names))
						if vs.Type != nil {
							var tb bytes.Buffer
							_ = format.Node(&tb, fset, vs.Type)
							fmt.Fprintf(&buf, " %s", tb.String())
						}
						buf.WriteString("\n")
					}
				}
			}
		}
	}
	return buf.String()
}

func cloneFuncDeclSkeleton(d *ast.FuncDecl) *ast.FuncDecl {
	cp := *d
	cp.Body = nil
	cp.Doc = nil
	if cp.Type != nil {
		t := *cp.Type
		cp.Type = &t
	}
	return &cp
}

func writeDocComment(buf *bytes.Buffer, node any) {
	var cg *ast.CommentGroup
	switch n := node.(type) {
	case *ast.FuncDecl:
		cg = n.Doc
	case *ast.GenDecl:
		cg = n.Doc
	case *ast.TypeSpec:
		cg = n.Doc
	case *ast.ValueSpec:
		cg = n.Doc
	}
	if cg != nil {
		buf.WriteString(cg.Text())
		if !strings.HasSuffix(buf.String(), "\n") {
			buf.WriteString("\n")
		}
	}
}

func joinNames(ids []*ast.Ident) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, id.Name)
	}
	return strings.Join(parts, ", ")
}

var (
	textDeclRegex   = regexp.MustCompile(`^\s{0,4}(?:export\s+)?(?:default\s+)?(?:async\s+)?(?:function|class|interface|type|const|let|var|def|fn|struct|enum|trait|impl)\b.*$`)
	textImportRegex = regexp.MustCompile(`^\s*(?:import|from|pub use|use)\b.*$`)
)

// ExtractTextSkeleton keeps import/export and declaration signature lines for
// TS/JS/Python-style sources, dropping function bodies heuristically.
// It is brace-depth aware for brace languages; for Python (no braces) it
// keeps def/class lines and stops bodies at the next dedent to col 0.
func ExtractTextSkeleton(content string) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	depth := 0
	inBraceBody := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inBraceBody {
			depth += strings.Count(line, "{") - strings.Count(line, "}")
			if depth <= 0 {
				inBraceBody = false
				depth = 0
			}
			continue
		}
		if textImportRegex.MatchString(line) {
			out = append(out, strings.TrimSpace(line))
			continue
		}
		if isTextDeclLine(line) {
			// Emit signature up to opening brace (if any) on this line.
			sig := line
			if idx := strings.Index(sig, "{"); idx >= 0 {
				sig = strings.TrimSpace(sig[:idx])
				body := line[idx:]
				d := strings.Count(body, "{") - strings.Count(body, "}")
				if d > 0 {
					depth = d
					inBraceBody = true
				}
			}
			out = append(out, sig)
			continue
		}
		_ = trimmed
	}
	if len(out) == 0 {
		return content // fallback: unknown shape, keep as-is (caller budget truncates)
	}
	return strings.Join(out, "\n") + "\n"
}

func isTextDeclLine(line string) bool {
	if textDeclRegex.MatchString(line) {
		return true
	}
	// Python def/class at any indent handled by regex above (allows leading spaces <4? extend)
	if strings.HasPrefix(strings.TrimSpace(line), "def ") || strings.HasPrefix(strings.TrimSpace(line), "class ") {
		return true
	}
	// TS interface/type alias shorthand
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "interface ") || strings.HasPrefix(t, "type ") {
		return true
	}
	return false
}

// ExtractSkeleton returns a skeleton rendering for data based on relPath ext.
// Unknown extensions return data unchanged.
func ExtractSkeleton(relPath string, data []byte) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".go":
		return ExtractGoSkeleton(data)
	case ".ts", ".tsx", ".js", ".jsx", ".py":
		return ExtractTextSkeleton(string(data))
	default:
		return string(data)
	}
}

// RenderPackedContent renders data per mode for relPath. In skeleton mode,
// files over thresholdBytes are skeletonized; smaller files render full.
// In full mode data renders unchanged; off mode returns empty.
func RenderPackedContent(relPath string, data []byte, mode ContextPackMode, thresholdBytes int) string {
	switch NormalizeContextPackMode(string(mode)) {
	case ContextPackOff:
		return ""
	case ContextPackFull:
		return string(data)
	default: // skeleton
		if thresholdBytes <= 0 {
			thresholdBytes = WritableSkeletonThresholdBytes
		}
		if len(data) > thresholdBytes {
			return ExtractSkeleton(relPath, data)
		}
		return string(data)
	}
}

// PackedContentForFile renders one packed file for prompting. Packed neighbor
// files always use the skeleton for known code extensions in skeleton mode
// (they are previews), while small files stay full.
func PackedContentForFile(relPath string, data []byte, mode ContextPackMode) string {
	switch NormalizeContextPackMode(string(mode)) {
	case ContextPackOff:
		return ""
	case ContextPackFull:
		return string(data)
	default:
		ext := strings.ToLower(filepath.Ext(relPath))
		switch ext {
		case ".go", ".ts", ".tsx", ".js", ".jsx", ".py":
			return ExtractSkeleton(relPath, data)
		default:
			return string(data)
		}
	}
}

// PreloadWritableEntry is one existing writable file preloaded into the prompt.
type PreloadWritableEntry struct {
	Path       string
	Content    string
	IsSkeleton bool
}

// PreloadExistingWritableFiles reads existing writable files from baselineDir.
// In skeleton mode files >12KB are skeletonized; in full mode they are full;
// in off mode none are returned. Glob patterns and missing files are skipped.
func PreloadExistingWritableFiles(baselineDir string, writableFiles []string, mode ContextPackMode) []PreloadWritableEntry {
	m := NormalizeContextPackMode(string(mode))
	if m == ContextPackOff || strings.TrimSpace(baselineDir) == "" {
		return nil
	}
	var out []PreloadWritableEntry
	seen := map[string]bool{}
	for _, wf := range writableFiles {
		norm := vcs.NormalizeRelPath(wf)
		if norm == "" || strings.ContainsAny(norm, "*?[") || seen[norm] {
			continue
		}
		seen[norm] = true
		data, err := os.ReadFile(filepath.Join(baselineDir, filepath.FromSlash(norm)))
		if err != nil {
			continue
		}
		isSkel := m == ContextPackSkeleton && len(data) > WritableSkeletonThresholdBytes
		content := string(data)
		if isSkel {
			content = ExtractSkeleton(norm, data)
		}
		out = append(out, PreloadWritableEntry{Path: norm, Content: content, IsSkeleton: isSkel})
	}
	return out
}
