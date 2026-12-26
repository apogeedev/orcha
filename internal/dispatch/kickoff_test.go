package dispatch

import (
	"strings"
	"testing"
)

// TestKickoffPromptsUseBDDWorkspaceEnv covers bd orcha-zx6f4a: agent windows
// run inside per-card git worktrees that sit outside the project directory
// tree, so bdd's upward-walking workspace discovery never finds
// .bdd/bdd.sqlite from there. The daemon now exports BDD_WORKSPACE in the
// agent window's environment (see Dispatcher.launchOptions), so kickoff
// prompts must no longer embed an explicit --workspace/-C flag, and must
// instead tell the agent BDD_WORKSPACE is already set and name the
// workspace directory.
func TestKickoffPromptsUseBDDWorkspaceEnv(t *testing.T) {
	const ws = "/projects/orcha"

	cases := []struct {
		name   string
		build  func() (string, error)
		bddCmd int // minimum number of `bdd ` occurrences expected
	}{
		{
			name:   "implementer",
			build:  func() (string, error) { return BuildImplementerKickoffPrompt("programmer", "orcha-1", ws) },
			bddCmd: 4, // 2 rune gets, show, update
		},
		{
			name:   "reviewer",
			build:  func() (string, error) { return BuildReviewerKickoffPrompt("qa", "orcha-2", "orcha-1", ws) },
			bddCmd: 5, // 2 rune gets, 2 shows, note, 2 labels (>=5)
		},
		{
			name:   "resume",
			build:  func() (string, error) { return BuildResumePrompt("programmer", "orcha-1", "orcha-2", ws) },
			bddCmd: 5,
		},
		{
			name:   "resume without review id",
			build:  func() (string, error) { return BuildResumePrompt("programmer", "orcha-1", "", ws) },
			bddCmd: 4,
		},
		{
			name:   "merge repair",
			build:  func() (string, error) { return BuildMergeRepairPrompt("programmer", "orcha-1", "main", ws) },
			bddCmd: 3, // 2 rune gets, update
		},
		{
			name:   "respawn",
			build:  func() (string, error) { return BuildRespawnPrompt("programmer", "orcha-1", ws) },
			bddCmd: 4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt, err := tc.build()
			if err != nil {
				t.Fatalf("build error = %v", err)
			}
			bddCount := strings.Count(prompt, "bdd ")
			if bddCount < tc.bddCmd {
				t.Fatalf("prompt has %d `bdd ` occurrences, want at least %d:\n%s", bddCount, tc.bddCmd, prompt)
			}
			if strings.Contains(prompt, "--workspace") {
				t.Errorf("prompt still contains --workspace:\n%s", prompt)
			}
			if strings.Contains(prompt, "-C ") {
				t.Errorf("prompt still contains -C flag:\n%s", prompt)
			}
			if !strings.Contains(prompt, "BDD_WORKSPACE") {
				t.Errorf("prompt does not mention BDD_WORKSPACE:\n%s", prompt)
			}
			if !strings.Contains(prompt, ws) {
				t.Errorf("prompt does not name the workspace directory %q:\n%s", ws, prompt)
			}
		})
	}
}

func TestImplementerKickoffDoesNotOverrideRoleCardCreationAuthority(t *testing.T) {
	prompt, err := BuildImplementerKickoffPrompt("advisor", "orcha-1", "/projects/orcha")
	if err != nil {
		t.Fatalf("build error = %v", err)
	}
	if strings.Contains(prompt, "file a new bdd card") {
		t.Fatalf("prompt tells every role to create follow-up cards:\n%s", prompt)
	}
	if !strings.Contains(prompt, "record out-of-scope follow-up in a note") {
		t.Fatalf("prompt does not preserve out-of-scope findings for project-specific routing:\n%s", prompt)
	}
}

// TestKickoffBuildersRequireWorkspaceDir covers the same bug from the other
// direction: a caller that forgets to pass the workspace dir must fail loudly
// rather than silently emitting a prompt that never tells the agent where
// its workspace is.
func TestKickoffBuildersRequireWorkspaceDir(t *testing.T) {
	cases := []struct {
		name  string
		build func() (string, error)
	}{
		{"implementer", func() (string, error) { return BuildImplementerKickoffPrompt("programmer", "orcha-1", "") }},
		{"reviewer", func() (string, error) { return BuildReviewerKickoffPrompt("qa", "orcha-2", "orcha-1", "") }},
		{"resume", func() (string, error) { return BuildResumePrompt("programmer", "orcha-1", "orcha-2", "") }},
		{"merge repair", func() (string, error) { return BuildMergeRepairPrompt("programmer", "orcha-1", "main", "") }},
		{"respawn", func() (string, error) { return BuildRespawnPrompt("programmer", "orcha-1", "") }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.build(); err == nil {
				t.Fatal("build error = nil, want error for empty workspace dir")
			}
		})
	}
}

func TestImplementerPromptsExplainParking(t *testing.T) {
	const ws = "/projects/orcha"
	cases := []struct {
		name  string
		build func() (string, error)
	}{
		{"kickoff", func() (string, error) { return BuildImplementerKickoffPrompt("programmer", "orcha-1", ws) }},
		{"resume", func() (string, error) { return BuildResumePrompt("programmer", "orcha-1", "orcha-2", ws) }},
		{"respawn", func() (string, error) { return BuildRespawnPrompt("programmer", "orcha-1", ws) }},
		{"continue", func() (string, error) { return BuildOpencodeContinuePrompt("programmer", "orcha-1", ws, 1) }},
		{"merge repair", func() (string, error) { return BuildMergeRepairPrompt("programmer", "orcha-1", "main", ws) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt, err := tc.build()
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"bdd human orcha-1 ",
				"last resort",
				"ordinary implementation choice",
				"record it with `bdd note`, and continue",
				"bdd update orcha-1 --remove-label human",
				"end the turn without setting awaiting_review",
				"only label actions",
			} {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt missing %q", want)
				}
			}
		})
	}
}
