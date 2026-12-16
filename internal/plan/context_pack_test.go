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
