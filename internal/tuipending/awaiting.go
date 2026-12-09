package tuipending

import "orcha/internal/agentruntime"

// AwaitingInput reports whether an agent pane shows a dialog that is waiting
// on a human. It is the single definition shared by the dashboard's "input"
// status and the stuck-pane watchdog, so the two cannot disagree. OpenCode
// detection needs a styled capture; claude and codex take a plain one. An
// unknown runtime reports false. Claude's usage-limit menu (PaneClassQuota)
// is not human input.
func AwaitingInput(runtimeName agentruntime.Name, pane string) bool {
	switch runtimeName {
	case agentruntime.Claude:
		// The usage-limit menu waits on quota, not on a human.
		class := Classify(pane)
		return class != PaneClassNone && class != PaneClassQuota
	case agentruntime.Codex:
		return DetectCodex(pane) != nil || DetectCodexQuestionForm(pane)
	case agentruntime.Opencode:
		return DetectOpencode(pane) != nil
	}
	return false
}
