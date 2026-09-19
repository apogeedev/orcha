package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"orcha/internal/agentruntime"
)

func TestParseRuntimeFlag(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want agentruntime.Name
		err  bool
	}{
		{name: "blank means no hint", raw: "", want: ""},
		{name: "codex", raw: "codex", want: agentruntime.Codex},
		{name: "invalid", raw: "cursor", err: true},
		{name: "opencode", raw: "opencode", want: agentruntime.Opencode},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseRuntimeFlag(tc.raw)
			if tc.err {
				if err == nil {
					t.Fatal("parseRuntimeFlag() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRuntimeFlag() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("parseRuntimeFlag() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSelftestLabels(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		runtime agentruntime.Name
		want    []string
	}{
		{
			name:    "no runtime leaves selection to the registry default",
			runtime: "",
			want:    []string{"orcha-selftest", "role:programmer"},
		},
		{
			name:    "codex",
			runtime: agentruntime.Codex,
			want:    []string{"orcha-selftest", "role:programmer", "runtime:codex"},
		},
		{
			name:    "claude",
			runtime: agentruntime.Claude,
			want:    []string{"orcha-selftest", "role:programmer", "runtime:claude"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := selftestLabels(tc.runtime)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("selftestLabels() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Card titles are plain prose in 2.0: role and runtime come from labels, and
// nothing is parsed out of a bracket tag.
func TestTaskTitleIsPlainProse(t *testing.T) {
	t.Parallel()

	if strings.ContainsAny(taskTitle, "[]") {
		t.Errorf("taskTitle %q carries a bracket tag; role and runtime are labels", taskTitle)
	}
}

// The payload must drive the 2.0 tracker CLI and nothing else. The pre-2.0
// binary name is derived from defaultTrackerCLI rather than spelled out, so
// this package contains no reference to the retired tooling.
func TestTaskBodyDrivesTheCurrentTrackerCLI(t *testing.T) {
	t.Parallel()

	legacy := regexp.MustCompile(`(^|[^\w-])` + strings.TrimSuffix(defaultTrackerCLI, "d") + `\s`)
	for name, text := range map[string]string{"taskTitle": taskTitle, "taskBody": taskBody} {
		if legacy.MatchString(text) {
			t.Errorf("%s invokes the pre-2.0 tracker CLI", name)
		}
	}
	if !strings.Contains(taskBody, defaultTrackerCLI+" update") {
		t.Errorf("taskBody does not tell the agent to submit with %q", defaultTrackerCLI+" update")
	}
}

// Submission is the implementer's only lifecycle action: a status change to
// awaiting_review, with no label, close, or merge instruction anywhere.
func TestTaskBodyStatesTheSubmissionContract(t *testing.T) {
	t.Parallel()

	if !strings.Contains(taskBody, "--status awaiting_review") {
		t.Error("taskBody does not tell the agent how to submit (--status awaiting_review)")
	}
	if strings.Contains(taskBody, "--add-label") || strings.Contains(taskBody, "label add") {
		t.Error("taskBody tells the agent to apply labels; only the reviewer and daemon do that")
	}
	if !strings.Contains(strings.ToLower(taskBody), "do not close the card") {
		t.Error("taskBody does not tell the agent to leave closing to the daemon")
	}
}

// The harness must never operate outside /tmp: an instance directory anywhere
// else would put the developer's real workspace at risk.
func TestNewInstanceIsIsolatedUnderTempDir(t *testing.T) {
	inst, err := newInstance()
	if err != nil {
		t.Fatalf("newInstance() error = %v", err)
	}
	t.Cleanup(inst.cleanup)

	if parent := filepath.Dir(inst.dir); parent != tmpRoot {
		t.Fatalf("instance dir %q is not directly under %q", inst.dir, tmpRoot)
	}
	if !strings.HasPrefix(filepath.Base(inst.dir), "orcha_selftest_") {
		t.Fatalf("instance dir %q does not use the orcha_selftest_ prefix", inst.dir)
	}
	if inst.name != filepath.Base(inst.dir) {
		t.Fatalf("tmux session name %q does not match the project dir name %q", inst.name, filepath.Base(inst.dir))
	}
	wantWorktreeRoot := filepath.Join(filepath.Dir(inst.dir), ".orcha", "worktrees", inst.name)
	if got := inst.worktreeRoot(); got != wantWorktreeRoot {
		t.Fatalf("worktreeRoot() = %q, want %q", got, wantWorktreeRoot)
	}
}

// bdd invocations must always be scoped to the throwaway workspace, never to
// whatever workspace the harness happens to be started from.
func TestBddArgsAlwaysScopeTheWorkspace(t *testing.T) {
	t.Parallel()

	inst := &instance{name: "orcha_selftest_x", dir: "/tmp/orcha_selftest_x"}
	got := inst.bddArgs([]string{"show", "abc", "--json"})
	want := []string{"-C", "/tmp/orcha_selftest_x", "show", "abc", "--json"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("bddArgs() = %v, want %v", got, want)
	}
}
