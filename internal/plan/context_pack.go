package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

var relImportRegex = regexp.MustCompile(`(?:from\s+|import\s*\(?\s*|require\(\s*)['"](\.\.?/[^'"]+)['"]`)

type cachedContextPack struct {
	CommitSHA string   `json:"commit_sha"`
	SeedKey   string   `json:"seed_key"`
	Files     []string `json:"files"`
}

// PackTaskContext discovers lightweight related-test and local-import neighbor files
// for a task within a strict byte budget, caching results per commit SHA under .takt/cache.
func PackTaskContext(cacheRoot, baselineDir, commitSHA string, t Task, sharedContext []string, budgetBytes int) []string {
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

	seedKey := strings.Join(seeds, "|")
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
	candidateSet := make(map[string]bool)
	for _, seed := range seeds {
		for _, cand := range discoverNeighborsForFile(baselineDir, seed, modulePath) {
			norm := vcs.NormalizeRelPath(cand)
			if norm != "" && !excluded[norm] {
				candidateSet[norm] = true
			}
		}
	}

	candidates := make([]string, 0, len(candidateSet))
	for c := range candidateSet {
		candidates = append(candidates, c)
	}
	sort.Strings(candidates)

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
