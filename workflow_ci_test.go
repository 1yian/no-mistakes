package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCIWorkflowHostedFallbackRunsTestsOnAllSupportedDesktopPlatforms(t *testing.T) {
	job := ciTestJob(t)
	got := make(map[string]int)
	for _, row := range job.Strategy.Matrix.Include {
		got[row["os"]]++
	}

	want := map[string]int{
		"ubuntu-latest":  1,
		"macos-latest":   1,
		"windows-latest": 12,
	}
	if len(got) != len(want) {
		t.Fatalf("test matrix operating systems = %v, want %v", got, want)
	}
	for osName, count := range want {
		if got[osName] != count {
			t.Errorf("test matrix rows for %q = %d, want %d", osName, got[osName], count)
		}
	}
}

func TestCIWorkflowSelectsPRRunners(t *testing.T) {
	ci := loadCIWorkflowDoc(t)
	jobs := map[string]*wfJob{
		"check": ci.Jobs["check"],
		"e2e":   ci.Jobs["e2e"],
	}
	for file, job := range map[string]string{
		"docs": "build", "guard-generated-files": "check", "no-mistakes-required": "check",
	} {
		raw, err := os.ReadFile(".github/workflows/" + file + ".yml")
		if err != nil {
			t.Fatal(err)
		}
		var wf wfDoc
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatal(err)
		}
		jobs[file] = wf.Jobs[job]
	}
	const ownerRepo = "1yian/no-mistakes"
	for _, tc := range []struct {
		name, event, repo, head string
		p620                    bool
	}{
		{"same repo PR", "pull_request", ownerRepo, ownerRepo, true},
		{"fork PR", "pull_request", ownerRepo, "contributor/no-mistakes", false},
		{"missing head repository", "pull_request", ownerRepo, "", false},
		{"another repository", "pull_request", "other/no-mistakes", "other/no-mistakes", false},
		{"docs push", "push", ownerRepo, "", false},
		{"docs dispatch", "workflow_dispatch", ownerRepo, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := workflowConditionContext{EventName: tc.event, Repository: tc.repo, PRHeadRepo: tc.head}
			want := []string{"ubuntu-latest"}
			if tc.p620 {
				want = []string{"self-hosted", "p620-ci"}
			}
			for name, job := range jobs {
				if tc.event != "pull_request" && name != "docs" {
					continue
				}
				if got := ciRunnerLabels(t, job, ctx); !slices.Equal(got, want) {
					t.Errorf("%s runner = %v, want %v", name, got, want)
				}
			}
			if tc.event != "pull_request" {
				return
			}
			for id, enabled := range map[string]bool{"test": !tc.p620, "test-p620": tc.p620} {
				job := ci.Jobs[id]
				if job == nil {
					t.Errorf("CI has no %s job", id)
					continue
				}
				active := true
				if job.If != "" {
					var err error
					active, err = evaluateWorkflowCondition(job.If, ctx)
					if err != nil {
						t.Fatal(err)
					}
				}
				if active != enabled {
					t.Errorf("%s scheduled = %t, want %t", id, active, enabled)
				}
				if !active || active != enabled {
					continue
				}
				if id == "test" {
					for _, row := range job.Strategy.Matrix.Include {
						rowCtx := ctx
						rowCtx.MatrixOS = row["os"]
						if got := ciRunnerLabels(t, job, rowCtx); !slices.Equal(got, []string{row["os"]}) {
							t.Errorf("%s runner = %v, want %s", row["name"], got, row["os"])
						}
					}
				} else {
					if got := ciRunnerLabels(t, job, ctx); !slices.Equal(got, want) {
						t.Errorf("%s runner = %v, want %v", id, got, want)
					}
				}
			}
		})
	}
}

func ciRunnerLabels(t *testing.T, job *wfJob, ctx workflowConditionContext) []string {
	t.Helper()
	switch runner := job.RunsOn.(type) {
	case []any:
		var labels []string
		for _, label := range runner {
			value, ok := label.(string)
			if !ok {
				t.Fatalf("non-string runner label: %v", label)
			}
			labels = append(labels, value)
		}
		return labels
	case string:
		if !strings.HasPrefix(runner, "${{") {
			return []string{runner}
		}
		expression := normalizeWorkflowCondition(runner)
		fallback, conditional, err := splitWorkflowCondition(expression, "||")
		if err == nil && !conditional {
			value, err := workflowConditionValue(expression, ctx)
			if err != nil {
				t.Fatal(err)
			}
			return []string{value}
		}
		if err != nil || len(fallback) != 2 {
			t.Fatalf("invalid runner choice %q: %v", expression, err)
		}
		parts, _, err := splitWorkflowCondition(fallback[0], "&&")
		if err != nil || len(parts) < 2 {
			t.Fatalf("invalid runner condition %q: %v", fallback[0], err)
		}
		selected, err := evaluateWorkflowCondition(strings.Join(parts[:len(parts)-1], " && "), ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !selected {
			value, err := workflowConditionValue(fallback[1], ctx)
			if err != nil {
				t.Fatal(err)
			}
			return []string{value}
		}
		value := parts[len(parts)-1]
		if !strings.HasPrefix(value, "fromJSON('") || !strings.HasSuffix(value, "')") {
			t.Fatalf("invalid runner labels %q", value)
		}
		var labels []string
		if err := json.Unmarshal([]byte(value[len("fromJSON('"):len(value)-2]), &labels); err != nil {
			t.Fatal(err)
		}
		return labels
	default:
		t.Fatalf("unsupported runs-on value %v", runner)
		return nil
	}
}

func TestCIWorkflowUsesRaceTestsOnUnixRunners(t *testing.T) {
	ci := loadCIWorkflowDoc(t)
	for _, id := range []string{"test", "test-p620"} {
		job := ci.Jobs[id]
		if job == nil {
			t.Fatalf("CI has no %s job", id)
		}
		commands := workflowCommandsMatching(job.Steps, func(step wfStep) bool {
			if id == "test-p620" {
				return step.If == ""
			}
			return exactRunnerOSCondition(step.If, "!=", "Windows")
		})

		var raceTests int
		for _, command := range commands {
			if command.name == "go" && slices.Equal(command.args, []string{"test", "-race", "-timeout=20m", "./..."}) {
				raceTests++
			}
		}
		if raceTests != 1 {
			t.Errorf("%s Unix-only go test -race -timeout=20m ./... commands = %d, want 1; normalized commands: %#v", id, raceTests, commands)
		}
	}
}
