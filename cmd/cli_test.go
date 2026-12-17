package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/ui"
)

func TestNormalizeLegacyFlags(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "empty args",
			in:   nil,
			want: []string{},
		},
		{
			name: "legacy single dash multi-char flags",
			in:   []string{"-plan", "p.json", "-dry-run", "-concurrency=4"},
			want: []string{"--plan", "p.json", "--dry-run", "--concurrency=4"},
		},
		{
			name: "preserves double dash and single char help",
			in:   []string{"--plan", "p.json", "-h", "inspect", "t1"},
			want: []string{"--plan", "p.json", "-h", "inspect", "t1"},
		},
		{
			name: "stops normalizing after double dash terminator",
			in:   []string{"-dry-run", "--", "-not-a-flag", "-abc"},
			want: []string{"--dry-run", "--", "-not-a-flag", "-abc"},
		},
		{
			name: "preserves negative numbers and positional args",
			in:   []string{"retry", "t1", "-reset", "-1"},
			want: []string{"retry", "t1", "--reset", "-1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeLegacyFlags(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("normalizeLegacyFlags(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestResolveVersion(t *testing.T) {
	buildInfo := func(v string, ok bool) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			if !ok {
				return nil, false
			}
			return &debug.BuildInfo{Main: debug.Module{Version: v}}, true
		}
	}

	tests := []struct {
		name          string
		ldflags       string
		readBuildInfo func() (*debug.BuildInfo, bool)
		want          string
	}{
		{
			name:          "explicit ldflags version wins over build info",
			ldflags:       "v1.2.3",
			readBuildInfo: buildInfo("v9.9.9", true),
			want:          "v1.2.3",
		},
		{
			name:          "dev fallback uses module build info version",
			ldflags:       "dev",
			readBuildInfo: buildInfo("v0.5.0", true),
			want:          "v0.5.0",
		},
		{
			name:          "devel fallback uses module build info version",
			ldflags:       "(devel)",
			readBuildInfo: buildInfo("v0.6.0", true),
			want:          "v0.6.0",
		},
		{
			name:          "empty ldflags uses module build info version",
			ldflags:       "",
			readBuildInfo: buildInfo("v0.7.0", true),
			want:          "v0.7.0",
		},
		{
			name:          "dev fallback when build info unavailable",
			ldflags:       "dev",
			readBuildInfo: buildInfo("", false),
			want:          "dev",
		},
		{
			name:          "devel fallback when build info reports devel",
			ldflags:       "(devel)",
			readBuildInfo: buildInfo("(devel)", true),
			want:          "dev",
		},
		{
			name:          "dev fallback when build info version empty",
			ldflags:       "dev",
			readBuildInfo: buildInfo("", true),
			want:          "dev",
		},
		{
			name:          "explicit ldflags version when build info unavailable",
			ldflags:       "v2.0.0",
			readBuildInfo: nil,
			want:          "v2.0.0",
		},
		{
			name:    "dev fallback recovers injected package version from build settings",
			ldflags: "dev",
			readBuildInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Main: debug.Module{Version: "v0.1.0+dirty"},
					Settings: []debug.BuildSetting{{
						Key:   "-ldflags",
						Value: "-X github.com/synt4xer/takt/cmd.version=v0.1.0-test",
					}},
				}, true
			},
			want: "v0.1.0-test",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveVersion(tc.ldflags, tc.readBuildInfo)
			if got != tc.want {
				t.Fatalf("resolveVersion(%q) = %q, want %q", tc.ldflags, got, tc.want)
			}
		})
	}
}

func TestRootCmdVersionFlags(t *testing.T) {
	origVersion := version
	version = "v1.2.3-test"
	t.Cleanup(func() { version = origVersion })

	tests := []struct {
		name       string
		args       []string
		normalize  bool
		wantSubstr string
	}{
		{
			name:       "long version flag",
			args:       []string{"--version"},
			wantSubstr: "v1.2.3-test",
		},
		{
			name:       "legacy single dash version flag",
			args:       []string{"-version"},
			normalize:  true,
			wantSubstr: "v1.2.3-test",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, _ Config) error {
				t.Fatal("run callback should not execute for version flag")
				return nil
			})
			var outBuf, errBuf bytes.Buffer
			cmd.SetOut(&outBuf)
			cmd.SetErr(&errBuf)
			args := tc.args
			if tc.normalize {
				args = normalizeLegacyFlags(args)
			}
			cmd.SetArgs(args)

			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute() error: %v (stderr=%s)", err, errBuf.String())
			}
			if !strings.Contains(outBuf.String(), tc.wantSubstr) {
				t.Fatalf("version output %q does not contain %q", outBuf.String(), tc.wantSubstr)
			}
		})
	}
}

func TestRootCmdFlagParsing(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantCheck func(t *testing.T, cfg Config)
		wantErr   bool
	}{
		{
			name: "defaults",
			args: []string{},
			wantCheck: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.PlanPath != ".agents/PLAN.json" {
					t.Errorf("PlanPath = %q, want .agents/PLAN.json", cfg.PlanPath)
				}
				if cfg.Concurrency != 3 {
					t.Errorf("Concurrency = %d, want 3", cfg.Concurrency)
				}
				if cfg.Timeout != 6*time.Minute {
					t.Errorf("Timeout = %v, want 6m", cfg.Timeout)
				}
				if cfg.Runner != "" {
					t.Errorf("Runner = %q, want empty for auto-detect", cfg.Runner)
				}
				if cfg.Events != ui.EventFormatText {
					t.Errorf("Events = %q, want %q", cfg.Events, ui.EventFormatText)
				}
			},
		},
		{
			name: "cobra double-dash flags",
			args: []string{
				"--plan", "custom.json",
				"--concurrency", "5",
				"--timeout", "2m",
				"--idle-timeout", "30s",
				"--dry-run",
				"--sandbox",
				"--runner", "opencode",
				"--events", "json",
			},
			wantCheck: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.PlanPath != "custom.json" || cfg.Concurrency != 5 || cfg.Timeout != 2*time.Minute ||
					cfg.IdleTimeout != 30*time.Second || !cfg.DryRun || !cfg.Sandbox ||
					cfg.Runner != "opencode" || cfg.Events != "json" {
					t.Fatalf("unexpected parsed config: %+v", cfg)
				}
			},
		},
		{
			name: "legacy single-dash flags via Execute normalization",
			args: normalizeLegacyFlags([]string{"-plan", "legacy.json", "-concurrency", "2", "-auto-clean", "-watch"}),
			wantCheck: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.PlanPath != "legacy.json" || cfg.Concurrency != 2 || !cfg.AutoClean || !cfg.Watch {
					t.Fatalf("unexpected parsed config: %+v", cfg)
				}
			},
		},
		{
			name:    "unknown flag returns error",
			args:    []string{"--does-not-exist"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got Config
			cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, cfg Config) error {
				got = cfg
				return nil
			})
			var outBuf, errBuf bytes.Buffer
			cmd.SetOut(&outBuf)
			cmd.SetErr(&errBuf)
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantCheck != nil {
				tc.wantCheck(t, got)
			}
		})
	}
}

func TestCobraSubcommandsDispatch(t *testing.T) {
	setupPlan := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		planPath := filepath.Join(dir, ".agents", "PLAN.json")
		if err := os.MkdirAll(filepath.Join(dir, ".agents", "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
		p := &plan.Plan{
			FeatureBranch: "feat/cobra-cli",
			BaseCommit:    "abc123",
			Model:         plan.DefaultModel,
			Tasks: []plan.Task{
				{
					ID:                 "t1",
					Wave:               1,
					Title:              "First task",
					Status:             plan.StatusBlocked,
					Attempts:           2,
					Thinking:           "medium",
					CommitMessage:      "feat: first task",
					WritableFiles:      []string{"a.go"},
					TargetedChecks:     []string{"go test ./..."},
					LastError:          "NEED_FILE: b.go",
					CommitHash:         "deadbeef",
					Requirements:       []string{"Implement a.go"},
					AcceptanceCriteria: []string{"Tests pass"},
				},
				{
					ID:                 "t2",
					Wave:               3,
					Title:              "Second task",
					Status:             plan.StatusTodo,
					Thinking:           "low",
					CommitMessage:      "feat: second task",
					WritableFiles:      []string{"b.go"},
					TargetedChecks:     []string{"go test ./..."},
					Requirements:       []string{"Implement b.go"},
					AcceptanceCriteria: []string{"Tests pass"},
				},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".agents", "logs", "t1.log"), []byte("log-line-1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir, planPath
	}

	tests := []struct {
		name      string
		buildArgs func(planPath string) []string
		wantErr   bool
		errSubstr string
		verify    func(t *testing.T, dir, planPath, stdout string)
	}{
		{
			name: "approve-scope adds writable file and resets status",
			buildArgs: func(planPath string) []string {
				return []string{"approve-scope", "--plan", planPath, "t1", "./c.go"}
			},
			verify: func(t *testing.T, dir, planPath, _ string) {
				t.Helper()
				loaded, err := plan.LoadPlanForRepo(dir, planPath)
				if err != nil {
					t.Fatal(err)
				}
				if loaded.Tasks[0].Status != plan.StatusTodo || loaded.Tasks[0].LastError != "" {
					t.Fatalf("expected TODO with cleared LastError, got status=%s err=%q", loaded.Tasks[0].Status, loaded.Tasks[0].LastError)
				}
				if len(loaded.Tasks[0].WritableFiles) != 2 || loaded.Tasks[0].WritableFiles[1] != "c.go" {
					t.Fatalf("expected [a.go c.go], got %v", loaded.Tasks[0].WritableFiles)
				}
			},
		},
		{
			name: "approve-scope missing args fails",
			buildArgs: func(planPath string) []string {
				return []string{"approve-scope", "--plan", planPath, "t1"}
			},
			wantErr:   true,
			errSubstr: "accepts 2 arg(s)",
		},
		{
			name: "retry with --reset clears attempts and commit hash",
			buildArgs: func(planPath string) []string {
				return []string{"retry", "-plan", planPath, "--reset", "t1"}
			},
			verify: func(t *testing.T, dir, planPath, _ string) {
				t.Helper()
				loaded, err := plan.LoadPlanForRepo(dir, planPath)
				if err != nil {
					t.Fatal(err)
				}
				if loaded.Tasks[0].Status != plan.StatusTodo || loaded.Tasks[0].Attempts != 0 || loaded.Tasks[0].CommitHash != "" {
					t.Fatalf("expected reset task, got %+v", loaded.Tasks[0])
				}
			},
		},
		{
			name: "retry missing task arg fails",
			buildArgs: func(planPath string) []string {
				return []string{"retry", "--plan", planPath}
			},
			wantErr:   true,
			errSubstr: "accepts 1 arg(s)",
		},
		{
			name: "inspect succeeds for valid task",
			buildArgs: func(planPath string) []string {
				return []string{"inspect", "--plan", planPath, "t1"}
			},
		},
		{
			name: "inspect unknown task fails",
			buildArgs: func(planPath string) []string {
				return []string{"inspect", "--plan", planPath, "missing-id"}
			},
			wantErr:   true,
			errSubstr: "not found",
		},
		{
			name: "lint --json emits valid lint report",
			buildArgs: func(planPath string) []string {
				return []string{"lint", "--plan", planPath, "--json"}
			},
			verify: func(t *testing.T, _, _, stdout string) {
				t.Helper()
				var report plan.LintReport
				if err := json.Unmarshal([]byte(stdout), &report); err != nil {
					t.Fatalf("invalid lint json: %v\nstdout=%s", err, stdout)
				}
				if !report.Valid || report.Metrics.TotalTasks != 2 {
					t.Fatalf("unexpected lint report: %+v", report)
				}
			},
		},
		{
			name: "plan-optimize --write compacts wave",
			buildArgs: func(planPath string) []string {
				return []string{"plan-optimize", "-plan", planPath, "-write", "-json"}
			},
			verify: func(t *testing.T, dir, planPath, stdout string) {
				t.Helper()
				var res plan.OptimizeResult
				if err := json.Unmarshal([]byte(stdout), &res); err != nil {
					t.Fatalf("invalid optimize json: %v\nstdout=%s", err, stdout)
				}
				if !res.Modified {
					t.Fatalf("expected plan to be modified")
				}
				loaded, err := plan.LoadPlanForRepo(dir, planPath)
				if err != nil {
					t.Fatal(err)
				}
				if loaded.Tasks[1].Wave != 1 {
					t.Fatalf("expected t2 wave compacted to 1, got %d", loaded.Tasks[1].Wave)
				}
			},
		},
		{
			name: "help subcommand succeeds",
			buildArgs: func(_ string) []string {
				return []string{"help"}
			},
			verify: func(t *testing.T, _, _, stdout string) {
				t.Helper()
				if !strings.Contains(stdout, "doctor") || !strings.Contains(stdout, "plan-optimize") {
					t.Fatalf("expected help output to list subcommands, got:\n%s", stdout)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, planPath := setupPlan(t)
			origWD, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWD) })

			var outBuf, errBuf bytes.Buffer
			cmd := NewRootCmd(context.Background())
			cmd.SetOut(&outBuf)
			cmd.SetErr(&errBuf)
			cmd.SetArgs(normalizeLegacyFlags(tc.buildArgs(planPath)))

			err = cmd.Execute()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.errSubstr != "" && !strings.Contains(err.Error(), tc.errSubstr) {
					t.Fatalf("expected error containing %q, got %v", tc.errSubstr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v (stderr=%s)", err, errBuf.String())
			}
			if tc.verify != nil {
				tc.verify(t, dir, planPath, outBuf.String())
			}
		})
	}
}

func TestDoctorCmdCobra(t *testing.T) {
	tests := []struct {
		name      string
		gitignore string
		runner    string
		withFake  bool
		wantErr   bool
		healthy   bool
	}{
		{
			name:      "healthy repo with fake pi runner",
			gitignore: ".worktrees/\n",
			runner:    "pi",
			withFake:  true,
			wantErr:   false,
			healthy:   true,
		},
		{
			name:      "unhealthy repo missing gitignore and runner",
			gitignore: "",
			runner:    "opencode",
			withFake:  false,
			wantErr:   true,
			healthy:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initDoctorTestRepo(t, tc.gitignore)
			binDir := t.TempDir()
			if tc.withFake {
				fakeBin := filepath.Join(binDir, tc.runner)
				if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho \"pi 1.0.0-test\"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			} else {
				gitBin, err := exec.LookPath("git")
				if err != nil {
					gitBin = "/usr/bin/git"
				}
				if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err == nil {
					t.Setenv("PATH", binDir)
				}
			}

			origWD, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(repo); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWD) })

			var outBuf, errBuf bytes.Buffer
			cmd := NewRootCmd(context.Background())
			cmd.SetOut(&outBuf)
			cmd.SetErr(&errBuf)
			cmd.SetArgs([]string{"doctor", "--runner", tc.runner, "--json"})

			err = cmd.Execute()
			if (err != nil) != tc.wantErr {
				t.Fatalf("doctor Execute() err=%v, wantErr=%v (stderr=%s)", err, tc.wantErr, errBuf.String())
			}

			var report DoctorReport
			if jsonErr := json.Unmarshal(outBuf.Bytes(), &report); jsonErr != nil {
				t.Fatalf("invalid doctor json: %v\nstdout=%s", jsonErr, outBuf.String())
			}
			if report.Healthy != tc.healthy {
				t.Fatalf("report.Healthy = %v, want %v", report.Healthy, tc.healthy)
			}
		})
	}
}
