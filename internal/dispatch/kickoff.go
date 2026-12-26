package dispatch

import (
	"errors"
	"fmt"
	"strings"
)

var (
	errKickoffRoleRequired      = errors.New("kickoff role is required")
	errKickoffTaskIDRequired    = errors.New("kickoff task card id is required")
	errKickoffWorkspaceRequired = errors.New("kickoff workspace dir is required")
)

// implementerContract is the shared tail of every implementer prompt: how to
// record findings and how to submit. Implementers never claim, never touch
// review cards or verdict labels, and never merge or close.
func implementerContract(taskID string) []string {
	return append([]string{
		"Record substantive findings as you go with `bdd note " + taskID + " \"...\"`.",
		"Verify your changes and commit on the current branch.",
		fmt.Sprintf("When the work is verified and committed, submit it by running `bdd update %s --status awaiting_review`. That status change is your only lifecycle action.", taskID),
	}, implementerParkingRules(taskID)...)
}

func implementerParkingRules(taskID string) []string {
	return []string{
		"Parking is a last resort. Important decisions normally come from upstream and are recorded on the card. Check the card, notes, runes, docs, and code, and try to fix the blocker within scope. For an ordinary implementation choice, pick the best option within scope, record it with `bdd note`, and continue.",
		"Park only if completion still requires a human decision outside your authority, such as a required scope change or contradictory requirements. Uncertainty, a failing test, a preference between valid options, and wanting confirmation do not justify parking.",
		fmt.Sprintf("To park, commit work in progress, run `bdd human %s \"<question, what was tried, options, recommendation>\"` as the last note, then end the turn without setting awaiting_review.", taskID),
		fmt.Sprintf("If the human answers in this window, run `bdd update %s --remove-label human` before continuing. Remove the label only after an answer. When resuming, read the card notes for the decision.", taskID),
		"These parking commands are your only label actions. The daemon owns claims, review-card creation and reopening, closure, and merging into the primary branch.",
	}
}

// rolePreamble is the shared head of every agent prompt: load the role and
// conventions runes before doing anything else.
func rolePreamble(role, workspaceDir string) []string {
	return []string{
		fmt.Sprintf("You are the [%s] agent for this orcha project.", role),
		"",
		"Before doing anything else, load your standing instructions:",
		fmt.Sprintf("1. bdd rune get role/%s", role),
		"2. bdd rune get conventions/main",
		"",
		"Treat the role rune as your system prompt and the conventions rune as the shared team ground rules.",
		fmt.Sprintf("Your current directory is a dedicated git worktree outside the project directory (%s). BDD_WORKSPACE is already exported in this window's environment, so plain `bdd` commands resolve to the project workspace from here — do not add a workspace flag.", workspaceDir),
	}
}

func checkKickoffArgs(role, taskID, workspaceDir string) (string, string, string, error) {
	role = strings.TrimSpace(role)
	if role == "" {
		return "", "", "", errKickoffRoleRequired
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", "", "", errKickoffTaskIDRequired
	}
	workspaceDir = strings.TrimSpace(workspaceDir)
	if workspaceDir == "" {
		return "", "", "", errKickoffWorkspaceRequired
	}
	return role, taskID, workspaceDir, nil
}

// BuildImplementerKickoffPrompt is the prompt sent to a fresh implementer
// window for a newly claimed implementation card. The daemon has already
// claimed the card and created the worktree the window runs in.
func BuildImplementerKickoffPrompt(role, taskID, workspaceDir string) (string, error) {
	role, taskID, workspaceDir, err := checkKickoffArgs(role, taskID, workspaceDir)
	if err != nil {
		return "", err
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("Then read your task: `bdd show %s`. The daemon has already claimed it for you — do not claim it yourself.", taskID),
		fmt.Sprintf("Work only on %s, only inside the current directory (your dedicated git worktree), and stay within the [%s] role; record out-of-scope follow-up in a note on the assigned card so the project's routing authority can decide whether to create another card.", taskID, role),
		"Do not ask orientation questions; the runes and the card are the full brief unless a command fails or the card text is contradictory.",
	)
	lines = append(lines, implementerContract(taskID)...)
	return strings.Join(lines, "\n"), nil
}

// BuildReviewerKickoffPrompt is the prompt sent to a fresh reviewer window
// for a claimed review card.
func BuildReviewerKickoffPrompt(role, reviewID, implID, workspaceDir string) (string, error) {
	role = strings.TrimSpace(role)
	if role == "" {
		return "", errKickoffRoleRequired
	}
	reviewID = strings.TrimSpace(reviewID)
	implID = strings.TrimSpace(implID)
	if reviewID == "" || implID == "" {
		return "", errKickoffTaskIDRequired
	}
	workspaceDir = strings.TrimSpace(workspaceDir)
	if workspaceDir == "" {
		return "", errKickoffWorkspaceRequired
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("You are reviewing implementation card %s. Your review card is %s.", implID, reviewID),
		fmt.Sprintf("Read both: `bdd show %s` and `bdd show %s`. The current directory is the implementer's git worktree; inspect the branch's diff against the primary branch like a coworker's change.", implID, reviewID),
		fmt.Sprintf("Append actionable feedback to the review card with `bdd note %s \"...\"`.", reviewID),
		fmt.Sprintf("When done, apply exactly ONE verdict label and nothing else: `bdd label add %s %s` if the change is ready to merge, or `bdd label add %s %s` if the implementer must address feedback first.", reviewID, verdictApprovedLabel, reviewID, verdictChangesNeededLabel),
		"Do NOT claim or close the review card, change any card status, touch the implementation card's labels, or commit changes — the orcha daemon owns the lifecycle.",
	)
	return strings.Join(lines, "\n"), nil
}

// BuildResumePrompt is the prompt sent to a fresh implementer window when a
// changes-needed verdict sends an implementation back into work in its
// existing worktree.
func BuildResumePrompt(role, taskID, reviewID, workspaceDir string) (string, error) {
	role, taskID, workspaceDir, err := checkKickoffArgs(role, taskID, workspaceDir)
	if err != nil {
		return "", err
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("Implementation card %s came back from review with a changes-needed verdict. The current directory is your existing worktree with the work so far.", taskID),
		fmt.Sprintf("Read the task with `bdd show %s`.", taskID),
	)
	if reviewID = strings.TrimSpace(reviewID); reviewID != "" {
		lines = append(lines, fmt.Sprintf("Read the reviewer's feedback notes with `bdd show %s`, and address every point.", reviewID))
	} else {
		lines = append(lines, "Read the reviewer's feedback in the linked review card's notes, and address every point.")
	}
	lines = append(lines, implementerContract(taskID)...)
	return strings.Join(lines, "\n"), nil
}

// BuildMergeRepairPrompt is the prompt sent to a fresh implementer window
// when an approved branch no longer fast-forwards onto the local primary
// branch and must be rebased.
func BuildMergeRepairPrompt(role, taskID, primaryBranch, workspaceDir string) (string, error) {
	role, taskID, workspaceDir, err := checkKickoffArgs(role, taskID, workspaceDir)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(primaryBranch) == "" {
		primaryBranch = "main"
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("Implementation card %s was approved, but its branch no longer fast-forwards onto local %s. The current directory is your existing worktree.", taskID, primaryBranch),
		fmt.Sprintf("Rebase the branch onto local %s, resolve any conflicts, and re-run the relevant verification. Keep commits signed.", primaryBranch),
		fmt.Sprintf("Then resubmit with `bdd update %s --status awaiting_review`. The existing approval stands; no re-review is needed.", taskID),
	)
	lines = append(lines, implementerParkingRules(taskID)...)
	return strings.Join(lines, "\n"), nil
}

// BuildOpencodeContinuePrompt is the prompt sent into an OpenCode session the
// daemon is continuing after the previous turn ended normally (finish reason
// "stop") on an incomplete card. attempt is the continuation count for this
// card, included so each attempt has a distinct last line and therefore a
// distinct paste-verification needle (conversation.PasteNeedle takes the last
// non-empty line).
func BuildOpencodeContinuePrompt(role, taskID, workspaceDir string, attempt int) (string, error) {
	role, taskID, workspaceDir, err := checkKickoffArgs(role, taskID, workspaceDir)
	if err != nil {
		return "", err
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("Your previous turn on task %s stopped normally before the card was complete — you described a next action but did not issue the tool call for it. The current directory is your existing worktree with the work so far.", taskID),
		"Continue the work now: issue the tool call you were describing rather than narrating it and stopping. Do not just re-explain the plan.",
		fmt.Sprintf("Read the task and its notes with `bdd show %s` if you need to reorient, then continue the work.", taskID),
	)
	lines = append(lines, implementerContract(taskID)...)
	lines = append(lines, fmt.Sprintf("Continuation attempt: %d", attempt))
	return strings.Join(lines, "\n"), nil
}

// BuildRespawnPrompt is the prompt sent when the daemon recovers an
// in-progress implementation whose window died but whose worktree still holds
// work: a fresh agent resumes in the same worktree.
func BuildRespawnPrompt(role, taskID, workspaceDir string) (string, error) {
	role, taskID, workspaceDir, err := checkKickoffArgs(role, taskID, workspaceDir)
	if err != nil {
		return "", err
	}

	lines := rolePreamble(role, workspaceDir)
	lines = append(lines,
		fmt.Sprintf("You are resuming implementation card %s after its previous agent session was interrupted. The current directory is the existing worktree with the work so far.", taskID),
		fmt.Sprintf("Read the task and its notes with `bdd show %s`, inspect the worktree state (`git status`, `git log`), and continue the work from where it stopped.", taskID),
	)
	lines = append(lines, implementerContract(taskID)...)
	return strings.Join(lines, "\n"), nil
}
