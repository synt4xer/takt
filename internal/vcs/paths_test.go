package vcs

import "testing"

func TestIsNonCodeFile_TableDriven(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"README.md", true},
		{"docs/guide.markdown", true},
		{"notes.txt", true},
		{"PLAN.json", true},
		{"config.yaml", true},
		{"config.yml", true},
		{"Cargo.toml", true},
		{"data.csv", true},
		{"main.go", false},
		{"app.ts", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsNonCodeFile(tc.path); got != tc.want {
			t.Errorf("IsNonCodeFile(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestIsCoveredByWorktreeCopies_TableDriven(t *testing.T) {
	copies := []string{"dist", "web/public"}
	cases := []struct {
		relPath string
		want    bool
	}{
		{"dist", true},
		{"dist/app.js", true},
		{"web/public/logo.png", true},
		{"dist2/app.js", false},
		{"src/main.go", false},
	}
	for _, tc := range cases {
		if got := IsCoveredByWorktreeCopies(tc.relPath, copies); got != tc.want {
			t.Errorf("IsCoveredByWorktreeCopies(%q) = %v, want %v", tc.relPath, got, tc.want)
		}
	}
}
