package plan

import (
	"go/ast"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackTaskContextDiscoveryBudgetAndCache(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module example.com/demo\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "pkg", "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "pkg", "types"), 0o755); err != nil {
		t.Fatal(err)
	}

	svcCode := "package svc\n\nimport \"example.com/demo/pkg/types\"\n\nfunc Run() types.ID { return \"1\" }\n"
	if err := os.WriteFile(filepath.Join(tmp, "pkg", "svc", "svc.go"), []byte(svcCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "pkg", "svc", "svc_test.go"), []byte("package svc\n// test file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "pkg", "svc", "helper.go"), []byte("package svc\n// helper sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "pkg", "types", "model.go"), []byte("package types\ntype ID string\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Oversized file should be skipped under tight budget
	if err := os.WriteFile(filepath.Join(tmp, "pkg", "svc", "huge.go"), []byte(strings.Repeat("// huge\n", 400)), 0o644); err != nil {
		t.Fatal(err)
	}

	task := Task{
		ID:            "T1",
		Wave:          1,
		Title:         "Pack context",
		WritableFiles: []string{"pkg/svc/svc.go"},
		ContextFiles:  []string{"pkg/svc/helper.go"}, // already preloaded -> must not duplicate
	}

	packed := PackTaskContext(tmp, tmp, "abc1234", task, nil, 150)
	joined := strings.Join(packed, ",")
	if !strings.Contains(joined, "pkg/svc/svc_test.go") || !strings.Contains(joined, "pkg/types/model.go") {
		t.Fatalf("expected related test and local import neighbor, got %v", packed)
	}
	if strings.Contains(joined, "pkg/svc/helper.go") {
		t.Fatalf("expected already-preloaded ContextFiles to be excluded, got %v", packed)
	}
	if strings.Contains(joined, "pkg/svc/huge.go") {
		t.Fatalf("expected oversized file to be excluded by budget, got %v", packed)
	}

	// Verify cache file was written under .takt/cache and reused on second call
	cacheMatches, err := filepath.Glob(filepath.Join(tmp, ".takt", "cache", "ctx_*.json"))
	if err != nil || len(cacheMatches) != 1 {
		t.Fatalf("expected 1 context cache file, got %v (err=%v)", cacheMatches, err)
	}

	prompt, err := BuildWorkerPromptPacked(task, nil, tmp, tmp, tmp, "abc1234", "", "")
	if err != nil {
		t.Fatalf("BuildWorkerPromptPacked failed: %v", err)
	}
	if !strings.Contains(prompt, "## Prefetched Neighborhood Context") || !strings.Contains(prompt, "pkg/types/model.go") {
		t.Fatalf("expected Prefetched Neighborhood Context in prompt, got:\n%s", prompt)
	}
}

func TestGoExprBaseName(t *testing.T) {
	ident := &ast.Ident{Name: "Box"}
	cases := []struct {
		name string
		expr ast.Expr
		want string
	}{
		{name: "ident", expr: ident, want: "Box"},
		{name: "pointer", expr: &ast.StarExpr{X: ident}, want: "Box"},
		{name: "single type arg", expr: &ast.IndexExpr{X: ident, Index: &ast.Ident{Name: "T"}}, want: "Box"},
		{name: "multi type args", expr: &ast.IndexListExpr{X: ident, Indices: []ast.Expr{&ast.Ident{Name: "K"}, &ast.Ident{Name: "V"}}}, want: "Box"},
		{name: "unsupported selector", expr: &ast.SelectorExpr{X: ident, Sel: &ast.Ident{Name: "Sub"}}, want: ""},
		{name: "nil expr", expr: nil, want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := goExprBaseName(tc.expr); got != tc.want {
				t.Fatalf("goExprBaseName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveGoSymbolLineRange(t *testing.T) {
	src := []byte(`package demo

const Version = "1.0"

type Box[T any] struct {
	Val T
}

func TopFunc() {}

func (b *Box[T]) Get() T {
	return b.Val
}
`)

	cases := []struct {
		name   string
		data   []byte
		symbol string
		wantOK bool
		start  int
		end    int
	}{
		{name: "const value spec", data: src, symbol: "Version", wantOK: true, start: 3, end: 3},
		{name: "generic type spec", data: src, symbol: "Box", wantOK: true, start: 5, end: 7},
		{name: "top-level func", data: src, symbol: "TopFunc", wantOK: true, start: 9, end: 9},
		{name: "method by Receiver.Method", data: src, symbol: "Box.Get", wantOK: true, start: 11, end: 13},
		{name: "method by bare name", data: src, symbol: "Get", wantOK: true, start: 11, end: 13},
		{name: "missing symbol", data: src, symbol: "Missing", wantOK: false},
		{name: "invalid go source", data: []byte("package ???"), symbol: "TopFunc", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := resolveGoSymbolLineRange(tc.data, tc.symbol)
			if ok != tc.wantOK {
				t.Fatalf("resolveGoSymbolLineRange(%q) ok = %v, want %v", tc.symbol, ok, tc.wantOK)
			}
			if ok && (start != tc.start || end != tc.end) {
				t.Fatalf("resolveGoSymbolLineRange(%q) = (%d, %d), want (%d, %d)", tc.symbol, start, end, tc.start, tc.end)
			}
		})
	}
}

func TestGoSkeletonStripsBodiesKeepsSignaturesAndDocs(t *testing.T) {
	src := []byte("package demo\n\nimport \"fmt\"\n\n// Greeter greets things.\ntype Greeter struct {\n\tName string\n\tage int\n}\n\n// Hello says hello.\nfunc (g *Greeter) Hello() string {\n\tsecretBodyMarker := \"do-not-leak\"\n\tfmt.Println(secretBodyMarker)\n\treturn \"hi \" + g.Name\n}\n\nfunc unexported(x int) int {\n\thiddenBody := x + 1\n\treturn hiddenBody\n}\n")
	skel := ExtractGoSkeleton(src)
	for _, want := range []string{"package demo", "Greeter struct", "Name string", "age  int", "func (g *Greeter) Hello() string", "Greeter greets things", "Hello says hello", "func unexported(x int) int", `"fmt"`} {
		if !strings.Contains(skel, want) {
			t.Fatalf("skeleton missing %q:\n%s", want, skel)
		}
	}
	for _, banned := range []string{"do-not-leak", "secretBodyMarker", "hiddenBody", "return \"hi"} {
		if strings.Contains(skel, banned) {
			t.Fatalf("skeleton leaked body token %q:\n%s", banned, skel)
		}
	}
	// Interface methods preserved.
	src2 := []byte("package p\n\n// Doer does.\ntype Doer interface {\n\tDo() error\n\tName() string\n}\n")
	if skel2 := ExtractGoSkeleton(src2); !strings.Contains(skel2, "Do() error") || !strings.Contains(skel2, "Name() string") {
		t.Fatalf("interface skeleton incomplete:\n%s", skel2)
	}
}

func TestTextSkeletonTSAndPython(t *testing.T) {
	ts := "import { x } from \"./x\";\nexport function foo(a: string): number {\n  const secret = 1;\n  return a.length + secret;\n}\nexport const bar = () => { return 42; };\n"
	skel := ExtractTextSkeleton(ts)
	if !strings.Contains(skel, "export function foo") || !strings.Contains(skel, "./x") {
		t.Fatalf("ts skeleton missing decl/import:\n%s", skel)
	}
	if strings.Contains(skel, "const secret") || strings.Contains(skel, "return a.length") {
		t.Fatalf("ts skeleton leaked body:\n%s", skel)
	}
	py := "import os\ndef foo(x):\n    secret_local = x + 1\n    return secret_local\nclass Bar:\n    def method(self):\n        return 1\n"
	skel = ExtractSkeleton("a.py", []byte(py))
	if !strings.Contains(skel, "def foo(x):") || !strings.Contains(skel, "class Bar:") {
		t.Fatalf("py skeleton missing decls:\n%s", skel)
	}
	if strings.Contains(skel, "secret_local") {
		t.Fatalf("py skeleton leaked body:\n%s", skel)
	}
}

func TestNormalizeContextPackMode(t *testing.T) {
	cases := map[string]ContextPackMode{"": ContextPackSkeleton, "FULL": ContextPackFull, "off": ContextPackOff, "bogus": ContextPackSkeleton, " skeleton ": ContextPackSkeleton}
	for in, want := range cases {
		if got := NormalizeContextPackMode(in); got != want {
			t.Fatalf("NormalizeContextPackMode(%q)=%q want %q", in, got, want)
		}
	}
}

func TestRelevanceRankingTestBeforeReferenceBeforeSibling(t *testing.T) {
	tmp := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/demo\n\ngo 1.22\n")
	write("pkg/a/a.go", "package a\n\nimport \"example.com/demo/pkg/b\"\n\nfunc Use() b.ID { return \"1\" }\n")
	write("pkg/a/a_test.go", "package a\n")
	write("pkg/a/z_sibling.go", "package a\n// sibling\n")
	write("pkg/a/m_sibling.go", "package a\n// sibling\n")
	write("pkg/b/model.go", "package b\ntype ID string\n")
	write("pkg/b/unused.go", "package b\ntype Unused string\n")

	task := Task{ID: "T1", Wave: 1, Title: "rank", WritableFiles: []string{"pkg/a/a.go"}}
	packed := PackTaskContextWithMode(tmp, tmp, "sha-r1", task, nil, 24*1024, ContextPackSkeleton)
	idx := func(s string) int {
		for i, p := range packed {
			if p == s {
				return i
			}
		}
		return -1
	}
	iTest, iRef, iSib, iUnused := idx("pkg/a/a_test.go"), idx("pkg/b/model.go"), idx("pkg/a/m_sibling.go"), idx("pkg/b/unused.go")
	if iTest < 0 || iRef < 0 || iSib < 0 {
		t.Fatalf("expected test/ref/sibling packed, got %v", packed)
	}
	if !(iTest < iRef && iRef < iSib) {
		t.Fatalf("expected ranking test<ref<sibling, got %v (test=%d ref=%d sib=%d)", packed, iTest, iRef, iSib)
	}
	// The referenced symbol file outranks even alphabetically-earlier sibling, and unused import-package file is not a rank-2 hit.
	if iUnused >= 0 && iUnused < iSib {
		t.Fatalf("unused file in import package should not outrank sibling via reference rank: %v", packed)
	}
	// Siblings remain alphabetical within rank 3.
	if idx("pkg/a/z_sibling.go") >= 0 && idx("pkg/a/z_sibling.go") < iSib {
		t.Fatalf("siblings should be alphabetical within rank: %v", packed)
	}
	// Off mode disables packing entirely (no cache dependence).
	if got := PackTaskContextWithMode(tmp, tmp, "sha-r1", task, nil, 24*1024, ContextPackOff); len(got) != 0 {
		t.Fatalf("off mode expected no packed files, got %v", got)
	}
}

func TestPreloadExistingWritableFilesThreshold(t *testing.T) {
	tmp := t.TempDir()
	small := "package p\nfunc A() int { return 1 }\n"
	write := func(rel, content string) {
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pkg/p/small.go", small)
	big := "package p\n\n// Big does big things.\nfunc Big() string {\n\tmarker := \"BIG_BODY_SECRET\"\n\t_ = marker\n\ttmp := \"x\"\n\t_ = tmp\n\treturn \"b\"\n}\n" + strings.Repeat("// filler filler filler\n", 700)
	write("pkg/p/big.go", big)

	entries := PreloadExistingWritableFiles(tmp, []string{"pkg/p/small.go", "pkg/p/big.go", "pkg/p/missing.go", "pkg/p/*.go"}, ContextPackSkeleton)
	if len(entries) != 2 {
		t.Fatalf("expected 2 preload entries, got %+v", entries)
	}
	if entries[0].IsSkeleton || !strings.Contains(entries[0].Content, "func A()") {
		t.Fatalf("small writable should be full: %+v", entries[0])
	}
	if !entries[1].IsSkeleton || strings.Contains(entries[1].Content, "BIG_BODY_SECRET") || !strings.Contains(entries[1].Content, "func Big() string") {
		t.Fatalf("big writable should be skeleton without body: %+v", entries[1])
	}
	// Full mode: big file full.
	fullEntries := PreloadExistingWritableFiles(tmp, []string{"pkg/p/big.go"}, ContextPackFull)
	if len(fullEntries) != 1 || fullEntries[0].IsSkeleton || !strings.Contains(fullEntries[0].Content, "BIG_BODY_SECRET") {
		t.Fatalf("full mode should preload full content: %+v", fullEntries)
	}
	// Off mode: none.
	if got := PreloadExistingWritableFiles(tmp, []string{"pkg/p/small.go"}, ContextPackOff); len(got) != 0 {
		t.Fatalf("off mode expected no preload, got %+v", got)
	}
}

func TestWorkerPromptSkeletonAndWritablePreload(t *testing.T) {
	tmp := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/demo\n\ngo 1.22\n")
	big := "package svc\n\n// Run executes.\nfunc Run() string {\n\tsecret := \"PROMPT_BODY_SECRET\"\n\t_ = secret\n\treturn \"ok\"\n}\n" + strings.Repeat("// pad pad pad pad\n", 800)
	write("pkg/svc/svc.go", big)

	task := Task{ID: "T1", Wave: 1, Title: "prompt test", WritableFiles: []string{"pkg/svc/svc.go"}}
	prompt, err := BuildWorkerPromptPacked(task, nil, tmp, tmp, tmp, "sha-p1", "", "")
	if err != nil {
		t.Fatalf("BuildWorkerPromptPacked: %v", err)
	}
	if !strings.Contains(prompt, "## Writable Files (Existing)") || !strings.Contains(prompt, "pkg/svc/svc.go") {
		t.Fatalf("expected writable preload section, got:\n%s", prompt[:min(len(prompt), 3000)])
	}
	if strings.Contains(prompt, "PROMPT_BODY_SECRET") {
		t.Fatalf("prompt leaked large writable body in skeleton mode")
	}
	if !strings.Contains(prompt, "func Run() string") {
		t.Fatalf("prompt missing skeleton signature")
	}
}
