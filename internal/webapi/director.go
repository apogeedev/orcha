package webapi

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"orcha/internal/agentcfg"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/llm"
	"orcha/internal/projecthook"
	"orcha/internal/prompts"
	"orcha/internal/runtime/workingstatus"
	"orcha/internal/tuipending"
)

// WorkingMonitor exposes the current working status per tmux window name.
// It is satisfied by *workmonitor.Monitor.
type WorkingMonitor interface {
	Status(window string) workingstatus.Status
}

// askUserQuestionToolUseEnv is the shape of a tool_call PayloadJSON line for
// an AskUserQuestion block, as stored by the conversation capture pipeline.
type askUserQuestionToolUseEnv struct {
	Message struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content"`
	} `json:"message"`
}

// askUserQuestionToolResultEnv is the shape of a tool_result PayloadJSON line,
// used to determine which tool_use_ids have already been answered and whether
// the result was an error.
type askUserQuestionToolResultEnv struct {
	Message struct {
		Content []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	} `json:"message"`
	// ToolUseResult carries the structured, version-stable answers map Claude
	// Code writes alongside the human-facing prose in message.content[].content.
	// Prefer this over prose parsing whenever it is present — the prose has
	// changed wording at least twice (see parseAUQAnswers), but this map keyed
	// by exact question text has not.
	ToolUseResult struct {
		Answers map[string]string `json:"answers"`
		// Annotations carries per-question notes/preview metadata Claude Code
		// writes alongside Answers. The "n to add notes" affordance records a
		// custom-text answer here (notes) while leaving the corresponding
		// Answers entry as the literal sentinel "(notes only)" rather than the
		// user's text — see resolveAUQAnswersFromToolUseResult. Only Notes is
		// consumed today; Preview is decoded for shape completeness.
		Annotations map[string]auqAnnotation `json:"annotations"`
	} `json:"toolUseResult"`
}

// auqAnnotation is one entry of toolUseResult.annotations, keyed by exact
// question text.
type auqAnnotation struct {
	Notes   string `json:"notes"`
	Preview string `json:"preview"`
}

// auqNotesOnlySentinel is the literal string Claude Code writes into
// toolUseResult.answers[question] when the user answered via the "n to add
// notes" affordance without selecting any option. The actual note text is
// recorded separately in toolUseResult.annotations[question].notes. This
// sentinel is matched only when resolving notes — it is not a general option
// label and must not be added to auqContainsOption matching.
const auqNotesOnlySentinel = "(notes only)"

// toolResultText extracts the plain-text body of a tool_result content block.
// Claude Code writes the "content" field as either a bare string or an array
// of {"type":"text","text":"..."} blocks; both shapes are concatenated here so
// callers can run text-based parsing regardless of which shape was captured.
func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		return sb.String()
	}
	return ""
}

// auqParsedAnswer mirrors the shape produced by parseAUQAnswers in
// web_ui/dashboard/conversation/parse-auq-answers.js: the reconstructed
// selections for one question from a persisted tool_result content string.
// Decoded reports whether this answer was actually recognized by a parser
// (structured map lookup, formatted-prose regex match, or an unambiguous
// bare segment) as opposed to being left as a zero value because the input
// could not be confidently mapped to this question. Callers MUST NOT treat
// an undecoded answer as a confirmed mismatch — see directorAnswerQuestionHandler.
type auqParsedAnswer struct {
	SelectedOptions []string
	CustomText      string
	Decoded         bool
}

// auqFormattedMarkers are the human-facing prose prefixes Claude Code has
// used to introduce the AskUserQuestion answer summary. This wording has
// changed at least once (Claude Code 2.1.217 switched "Your questions have
// been answered:" to "The user answered:") and may change again, which is
// why toolUseResult.answers (a stable structured map) is preferred whenever
// it is present — see resolveAUQAnswersFromToolUseResult.
var auqFormattedMarkers = []string{
	"Your questions have been answered:",
	"The user answered:",
}

// auqSplitParts splits a comma-separated multi-select answer into trimmed,
// non-empty parts.
func auqSplitParts(s string) []string {
	var parts []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func auqContainsOption(options []string, v string) bool {
	for _, o := range options {
		if o == v {
			return true
		}
	}
	return false
}

// auqSplitAnswer classifies a single decoded answer string against a
// question's option list, separating recognized option labels from free
// text. It does not set Decoded — callers set that once they've established
// how confidently the answerText itself was extracted from the source.
func auqSplitAnswer(spec directorsess.QuestionSpec, answerText string) auqParsedAnswer {
	if !spec.MultiSelect {
		if auqContainsOption(spec.Options, answerText) {
			return auqParsedAnswer{SelectedOptions: []string{answerText}}
		}
		return auqParsedAnswer{CustomText: answerText}
	}
	var selected, custom []string
	for _, p := range auqSplitParts(answerText) {
		if auqContainsOption(spec.Options, p) {
			selected = append(selected, p)
		} else {
			custom = append(custom, p)
		}
	}
	return auqParsedAnswer{SelectedOptions: selected, CustomText: strings.Join(custom, ", ")}
}

// resolveAUQAnswersFromToolUseResult resolves answers from the structured
// toolUseResult.answers map (question text -> answer string), which Claude
// Code writes alongside the version-dependent prose summary. This is the
// preferred source: it is keyed by exact question text and has not changed
// shape across the prose wording changes that made parseAUQAnswers' prose
// fallback unreliable.
//
// Unlike the prose fallback, every question is marked Decoded here — once
// this map is present it is authoritative for the whole tool result, so a
// question whose exact text is absent from it means Claude recorded no
// answer for that question, not "format unrecognized". That must surface as
// a mismatch when the caller requested a selection or custom text for it,
// so callers MUST NOT skip verification for these entries.
//
// annotations carries the "n to add notes" affordance's per-question notes.
// When answers[question] is the literal sentinel auqNotesOnlySentinel, that
// text is not a custom-text answer — it means "no option was selected" and
// the actual note (if any) lives in annotations[question].Notes. If Claude
// ever records both a selected option in answers and a note in annotations
// (option-plus-notes), both are preserved: the option in SelectedOptions and
// the note in CustomText.
func resolveAUQAnswersFromToolUseResult(specs []directorsess.QuestionSpec, answers map[string]string, annotations map[string]auqAnnotation) []auqParsedAnswer {
	out := make([]auqParsedAnswer, len(specs))
	for i, spec := range specs {
		// text is "" when spec.Question has no entry in the map — an absent
		// key is a recorded omission, not an undecodable format, so this is
		// still auqSplitAnswer'd and marked Decoded like any other answer.
		text := answers[spec.Question]
		notesOnly := text == auqNotesOnlySentinel
		if notesOnly {
			text = ""
		}
		parsed := auqSplitAnswer(spec, text)
		if notes := annotations[spec.Question].Notes; notes != "" {
			parsed.CustomText = notes
		}
		parsed.Decoded = true
		out[i] = parsed
	}
	return out
}

// parseAUQAnswers reconstructs per-question AskUserQuestion selections from
// the persisted tool_result content string written by Claude Code into the
// JSONL transcript. This is a Go port of parseAUQAnswers in
// web_ui/dashboard/conversation/parse-auq-answers.js — keep the two in sync.
//
// This is a compatibility fallback for payloads that lack a structured
// toolUseResult.answers map (older transcripts, synthetic/test fixtures).
// Prefer resolveAUQAnswersFromToolUseResult when that map is available.
//
// Two content shapes are handled:
//  1. Formatted (Claude's AUQ tool output), recognized by either marker in
//     auqFormattedMarkers:
//     `Your questions have been answered: "Q1"="A1", "Q2"="A2", ...`
//     `The user answered: "Q1"="A1", "Q2"="A2", ...`
//     Multi-select values are comma-separated within the quoted answer.
//  2. Bare (direct tmux-pane answers and unit-test fixtures): single-question
//     content is just the selected label(s); multi-question content is
//     newline-separated, one segment per question.
//
// Precedence: the formatted parser runs first; if the content contains a
// formatted-output marker, only the formatted parser runs (a question-text
// mismatch yields an undecoded answer for that question rather than falling
// through to the bare parser).
//
// Each returned answer's Decoded field is only set true when the parser
// actually mapped source text to that specific question with confidence.
// A single line of content paired with more than one question is inherently
// ambiguous (which question does it belong to?) and is left undecoded for
// every question rather than guessed — this is what protects an unrecognized
// future prose format from being silently misread as a bare answer and then
// reported as a confident (and false) selection mismatch.
func parseAUQAnswers(specs []directorsess.QuestionSpec, resultContent string) []auqParsedAnswer {
	out := make([]auqParsedAnswer, len(specs))
	if resultContent == "" {
		return out
	}

	for _, marker := range auqFormattedMarkers {
		if !strings.Contains(resultContent, marker) {
			continue
		}
		for i, spec := range specs {
			escaped := regexp.QuoteMeta(spec.Question)
			re, err := regexp.Compile(`"` + escaped + `"="([^"]*)"`)
			if err != nil {
				continue
			}
			m := re.FindStringSubmatch(resultContent)
			if m == nil {
				continue
			}
			out[i] = auqSplitAnswer(spec, m[1])
			out[i].Decoded = true
		}
		return out
	}

	segments := strings.Split(resultContent, "\n")
	singleSegment := len(segments) <= 1
	if singleSegment && len(specs) > 1 {
		// A single line of content cannot be confidently attributed to any
		// one of several questions; leave everything undecoded rather than
		// (as earlier code did) applying the whole blob to every question.
		return out
	}
	for i, spec := range specs {
		var seg string
		if singleSegment {
			seg = resultContent
		} else if i < len(segments) {
			seg = segments[i]
		}
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		out[i] = auqSplitAnswer(spec, seg)
		out[i].Decoded = true
	}
	return out
}

// stringSetsEqual reports whether a and b contain the same labels, ignoring
// order and duplicate count. AskUserQuestion selections have no defined
// canonical order requirement for comparison purposes here — the tmux driver
// selects in spec.Options order, but Claude's own formatted tool output may
// reorder them, so set equality (not slice equality) is the correct check.
func stringSetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, v := range a {
		counts[v]++
	}
	for _, v := range b {
		counts[v]--
	}
	for _, c := range counts {
		if c != 0 {
			return false
		}
	}
	return true
}

// auqMismatchQuestion reports, for one question, what the caller requested
// versus what was actually recorded in the transcript. Used in the response
// body when a genuine recorded-but-mismatched answer is detected.
type auqMismatchQuestion struct {
	Question            string   `json:"question"`
	RequestedOptions    []string `json:"requestedOptions,omitempty"`
	RequestedCustomText string   `json:"requestedCustomText,omitempty"`
	RecordedOptions     []string `json:"recordedOptions,omitempty"`
	RecordedCustomText  string   `json:"recordedCustomText,omitempty"`
}

// writeAUQMismatchResponse reports a recorded-but-mismatched AskUserQuestion
// answer. By the time this fires the tool call is already resolved (Claude
// may have continued past it), so the message deliberately does not tell the
// caller to retry the same AUQ — that retry is impossible. It instead reports
// what was requested vs. what got recorded so the caller can decide what to
// do next (e.g. send a follow-up message).
func writeAUQMismatchResponse(w http.ResponseWriter, mismatches []auqMismatchQuestion) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(struct {
		Error      string                `json:"error"`
		Mismatches []auqMismatchQuestion `json:"mismatches"`
	}{
		Error:      "answer was recorded but differs from what was requested",
		Mismatches: mismatches,
	})
}

// DirectorRuntime is the subset of directorsess.Runtime the director handlers need.
type DirectorRuntime interface {
	Spawn(ctx context.Context, session directorsess.Session, initialPrompt string, planMode bool) error
	SendPrompt(ctx context.Context, sessionID, text string, planMode bool) error
	SetPlanMode(ctx context.Context, sessionID string, enabled bool) error
	RespondPermission(ctx context.Context, sessionID, requestID, decision string) error
	AnswerPlan(ctx context.Context, sessionID, decision, toolUseID string) error
	RetryPostApproval(ctx context.Context, sessionID string) error
	AnswerQuestion(ctx context.Context, sessionID string, specs []directorsess.QuestionSpec, answers []directorsess.AnswerEntry) error
	DetectPendingPrompt(ctx context.Context, sessionID string) (*tuipending.PendingPrompt, error)
	DetectAskUserQuestionForm(ctx context.Context, sessionID string) (bool, error)
	DetectPendingAskUserQuestion(ctx context.Context, sessionID string) (bool, error)
	AnswerPrompt(ctx context.Context, sessionID, key, promptID string) error
	ReconcileAttention(ctx context.Context, sessionID string) error
	Interrupt(ctx context.Context, sessionID string) error
	Close(ctx context.Context, sessionID string) error
	EndSession(ctx context.Context, sessionID string) error
}

// BuildInfo carries the binary's build identity so handlers can embed the
// running version and commit in rendered content (e.g. bug-report kickoff
// prompts). cmd/orcha populates it from the package main vars the build
// injects via -X main.Commit=... so it always matches GET /api/version.
type BuildInfo struct {
	Version string
	Commit  string
}

// DirectorHandlers registers all /api/director/* routes on mux.
// If registry, store, or rt are nil, the routes are not registered.
// convStore is optional; when provided, assistant responses captured via
// conversation.Store (the JSONL ingest path) are merged into the messages
// endpoint response so the Director tab shows the full conversation.
// tmuxClient and tmuxSession are optional; when both are set, the messages
// endpoint includes a "working" field from the session's tmux pane.
// llmClient is optional; when nil, background title generation is skipped.
// projectDir is the project directory whose .claude/settings.json is checked
// for a valid PreToolUse hook before a new director session is spawned; when
// empty, the pre-spawn hook check is skipped.
// buildInfo is the running binary's build identity; it is embedded in
// rendered bug-report kickoff prompts.
func DirectorHandlers(mux *http.ServeMux, registry *agentcfg.Registry, store *directorsess.Store, convStore *conversation.Store, rt DirectorRuntime, mon WorkingMonitor, logger *slog.Logger, llmClient *llm.Client, projectDir string, buildInfo BuildInfo) {
	if registry == nil || store == nil || rt == nil {
		return
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	mux.Handle("GET /api/director/configs", directorConfigsHandler(registry, logger))
	mux.Handle("POST /api/director/sessions", directorCreateSessionHandler(registry, store, rt, llmClient, logger, projectDir, buildInfo))
	mux.Handle("GET /api/director/sessions", directorListSessionsHandler(store, convStore, rt, mon, logger))
	mux.Handle("GET /api/director/sessions/{id}", directorGetSessionHandler(store, convStore, rt, mon, logger))
	mux.Handle("GET /api/director/sessions/{id}/messages", directorGetMessagesHandler(store, convStore, mon, logger))
	mux.Handle("POST /api/director/sessions/{id}/messages", directorSendMessageHandler(store, rt, logger, projectDir))
	mux.Handle("POST /api/director/sessions/{id}/plan-mode", directorSetPlanModeHandler(store, rt, logger))
	mux.Handle("POST /api/director/uploads", directorStagingUploadHandler(logger, projectDir))
	mux.Handle("POST /api/director/sessions/{id}/approve", directorApproveHandler(store, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/approve-plan", directorApprovePlanHandler(store, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/retry-post-approval", directorRetryPostApprovalHandler(store, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/answer-question", directorAnswerQuestionHandler(store, convStore, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/answer-prompt", directorAnswerPromptHandler(store, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/interrupt", directorInterruptHandler(store, rt, logger))
	mux.Handle("PATCH /api/director/sessions/{id}", directorUpdateSessionHandler(store, logger))
	mux.Handle("DELETE /api/director/sessions/{id}", directorDeleteSessionHandler(store, rt, logger))
	mux.Handle("POST /api/director/sessions/{id}/end", directorEndSessionHandler(store, rt, logger))
	mux.Handle("POST /api/director/hook/pretooluse", directorPreToolUseHookHandler(store, convStore, logger))
}

// configJSON is the JSON shape for GET /api/director/configs entries.
type configJSON struct {
	Name    string `json:"name"`
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

// directorSessionJSON is the camelCase JSON shape for a director session.
type directorSessionJSON struct {
	ID                        string                    `json:"id"`
	Label                     string                    `json:"label"`
	AgentName                 string                    `json:"agentName"`
	PlanMode                  bool                      `json:"planMode"`
	Status                    string                    `json:"status"`
	WindowStatus              string                    `json:"windowStatus"`
	TmuxWindow                string                    `json:"tmuxWindow"`
	StartedAt                 string                    `json:"startedAt"`
	LastActivityAt            string                    `json:"lastActivityAt"`
	Kind                      string                    `json:"kind"`
	PendingPrompt             *tuipending.PendingPrompt `json:"pendingPrompt,omitempty"`
	AskUserQuestionDiagnostic string                    `json:"askUserQuestionDiagnostic,omitempty"`
	UserEmail                 string                    `json:"userEmail,omitempty"`
	UsageLimit                *directorUsageLimitJSON   `json:"usageLimit,omitempty"`
}

// directorUsageLimitJSON describes the provider usage-limit failure a session
// is stopped on. ID is stable for one failure and differs for the next.
type directorUsageLimitJSON struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Message  string `json:"message"`
}

// askUserQuestionDiagnosticMessage is returned in
// directorSessionJSON.AskUserQuestionDiagnostic when the pane shows an active
// AskUserQuestion form but no unresolved AskUserQuestion tool_call row exists
// for the session — i.e. the managed PreToolUse hook did not deliver the
// structured event the dashboard's AUQ widget depends on.
const codexQuestionDiagnosticMessage = "Codex is asking a question, but its details have not been received yet. If they do not appear, answer in the terminal."

// codexSessionChecker is the optional runtime surface that lets messages name
// the right agent.
type codexSessionChecker interface {
	IsCodexSession(ctx context.Context, sessionID string) bool
}

func isCodexSession(ctx context.Context, rt any, sessionID string) bool {
	c, ok := rt.(codexSessionChecker)
	return ok && c.IsCodexSession(ctx, sessionID)
}

const askUserQuestionDiagnosticMessage = "AskUserQuestion is visible, but its structured PreToolUse event was not received. Check the managed hook with `orcha doctor`."

// directorMessageJSON is the JSON shape for a session message.
type directorMessageJSON struct {
	Seq       int64           `json:"seq"`
	RowID     string          `json:"rowId"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt string          `json:"createdAt"`
}

func toDirectorSessionJSON(s directorsess.Session) directorSessionJSON {
	return directorSessionJSON{
		ID:             s.ID,
		Label:          s.Label,
		AgentName:      s.AgentName,
		PlanMode:       s.PlanMode,
		Status:         s.Status,
		TmuxWindow:     s.TmuxWindow,
		StartedAt:      s.StartedAt.UTC().Format(time.RFC3339Nano),
		LastActivityAt: s.LastActivityAt.UTC().Format(time.RFC3339Nano),
		Kind:           s.Kind,
		UserEmail:      s.UserEmail,
	}
}

func familyToString(f agentcfg.Family) string {
	switch f {
	case agentcfg.FamilyClaude:
		return "claude"
	case agentcfg.FamilyCodex:
		return "codex"
	case agentcfg.FamilyOpencode:
		return "opencode"
	default:
		return "claude"
	}
}

func directorConfigsHandler(registry *agentcfg.Registry, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents := registry.All()
		out := make([]configJSON, 0, len(agents))
		for _, a := range agents {
			// OpenCode is worker-only for this release: directorsess.Runtime.Spawn
			// rejects any non-Claude/Codex family with ErrRuntimeUnsupported, so
			// advertising OpenCode agents here would offer a selection that fails
			// after session creation. Family is derived from the agent's name
			// (not the stored Agent.Family field) so this boundary holds even for
			// a registry entry whose Family disagrees with its name.
			fam, err := agentcfg.ParseFamily(a.Name)
			if err != nil {
				// Impossible: Registry construction already enforces the name
				// pattern ParseFamily checks. Fail closed rather than advertise
				// an agent whose family cannot be determined.
				continue
			}
			if fam == agentcfg.FamilyOpencode {
				continue
			}
			out = append(out, configJSON{
				Name:    a.Name,
				Runtime: familyToString(a.Family),
				Model:   a.Model,
				Effort:  a.Effort,
			})
		}
		builtinRank := map[string]int{"claude-director": 0, "codex-director": 1, "claude": 2, "codex": 3}
		sort.SliceStable(out, func(i, j int) bool {
			ri, iBuiltin := builtinRank[out[i].Name]
			rj, jBuiltin := builtinRank[out[j].Name]
			if iBuiltin && jBuiltin {
				return ri < rj
			}
			if iBuiltin {
				return true
			}
			if jBuiltin {
				return false
			}
			return out[i].Name < out[j].Name
		})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	})
}

// checkPreToolUseHookForSpawn refuses to allow a director session to spawn
// when the project's PreToolUse hook (which is the only source of the
// dashboard's live AskUserQuestion widget) is missing or points at a stale
// orcha executable path. HookBareOrcha and HookCustom are left alone: the
// former generally still works, and the latter is a hook the user
// deliberately configured. Auto-repair is intentionally not attempted here;
// `orcha doctor --fix` (or `orcha init`) is the explicit repair path.
func checkPreToolUseHookForSpawn(projectDir string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve current orcha executable: %w", err)
	}
	settingsPath := filepath.Join(projectDir, ".claude", "settings.json")
	status, err := projecthook.InspectAskUserQuestionHook(settingsPath, exe)
	if err != nil {
		return fmt.Errorf("inspect PreToolUse hook at %s: %w", settingsPath, err)
	}
	switch status {
	case projecthook.HookMissing:
		return fmt.Errorf("PreToolUse hook is not configured in %s (expected orcha executable %s); run `orcha doctor --fix` to repair it before starting a director session", settingsPath, exe)
	case projecthook.HookStale:
		stalePath := "unknown"
		if cmd, ferr := projecthook.FirstHookCommand(settingsPath, "AskUserQuestion"); ferr == nil && cmd != "" {
			stalePath = cmd
		}
		return fmt.Errorf("PreToolUse hook in %s points at a stale orcha path (%q); expected the current executable %s; run `orcha doctor --fix` to repoint it before starting a director session", settingsPath, stalePath, exe)
	default:
		return nil
	}
}

// bugReportPromptData carries the substitutions for the bug_report kickoff
// prompt template (see prompts/bug_report.md).
type bugReportPromptData struct {
	PageURL     string
	Version     string
	Commit      string
	Description string
}

// renderBugReportPrompt renders prompts.BugReport with the given data. The
// embedded template is static and its fields are plain strings, so execution
// can only fail if the template itself is malformed.
func renderBugReportPrompt(data bugReportPromptData) (string, error) {
	tmpl, err := template.New("bug_report").Parse(prompts.BugReport)
	if err != nil {
		return "", fmt.Errorf("parse bug report prompt template: %w", err)
	}
	var sb strings.Builder
	if err := tmpl.Execute(&sb, data); err != nil {
		return "", fmt.Errorf("render bug report prompt: %w", err)
	}
	return sb.String(), nil
}

func directorCreateSessionHandler(registry *agentcfg.Registry, store *directorsess.Store, rt DirectorRuntime, llmClient *llm.Client, logger *slog.Logger, projectDir string, buildInfo BuildInfo) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentName   string          `json:"agent_name"`
			Label       string          `json:"label"`
			PlanMode    bool            `json:"plan_mode"`
			Prompt      string          `json:"prompt"`
			UserEmail   string          `json:"user_email"`
			Kind        json.RawMessage `json:"kind"`
			ContextURL  string          `json:"context_url"`
			Attachments []string        `json:"attachments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		// kind selects which kickoff prompt this handler renders. An omitted
		// kind means the ordinary director kind; when the field is spelled
		// explicitly it must name a recognized kind, so a literal "" and the
		// JSON null literal are rejected instead of silently treated as
		// absent. (json.Unmarshal of null into a string is a no-op, which
		// would otherwise leave the default director kind in place.) This
		// must run before anything is created so a bad kind leaves zero
		// residue.
		kind := directorsess.KindDirector
		if len(body.Kind) > 0 {
			raw := bytes.TrimSpace(body.Kind)
			if bytes.Equal(raw, []byte("null")) {
				writeJSONError(w, http.StatusBadRequest, errors.New("kind must be a string"))
				return
			}
			if err := json.Unmarshal(raw, &kind); err != nil {
				writeJSONError(w, http.StatusBadRequest, errors.New("kind must be a string"))
				return
			}
			switch kind {
			case directorsess.KindDirector, directorsess.KindBugReport:
			default:
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("unknown kind %q (must be %q or %q)", kind, directorsess.KindDirector, directorsess.KindBugReport))
				return
			}
		}

		agent, ok := registry.Get(body.AgentName)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, errors.New("unknown agent_name"))
			return
		}

		// OpenCode is worker-only for this release. directorsess.Runtime.Spawn
		// rejects it too (ErrRuntimeUnsupported), but that guard fires after
		// uploads/session state/tmux spawn have already started; reject here
		// first so a rejected request leaves zero residue. Family is derived
		// from the agent's name (not the stored Agent.Family field) so this
		// boundary holds even for a registry entry whose Family disagrees with
		// its name.
		fam, err := agentcfg.ParseFamily(agent.Name)
		if err != nil {
			// Impossible: Registry construction already enforces the name
			// pattern ParseFamily checks. Fail closed rather than let an agent
			// whose family cannot be determined create a session.
			writeJSONError(w, http.StatusBadRequest, fmt.Errorf("agent %q has an unrecognized name pattern", body.AgentName))
			return
		}
		if fam == agentcfg.FamilyOpencode {
			writeJSONError(w, http.StatusBadRequest, fmt.Errorf("agent %q is opencode-family, which is worker-only in this release and not supported for director sessions", body.AgentName))
			return
		}

		// The PreToolUse hook is a Claude Code mechanism: it is how the dashboard
		// learns about a pending AskUserQuestion. Non-Claude-family directors
		// (e.g. Codex) never emit that tool call, so the hook invariant does not
		// apply to them and must not block their spawn.
		if projectDir != "" && agent.Family == agentcfg.FamilyClaude {
			if err := checkPreToolUseHookForSpawn(projectDir); err != nil {
				logger.Warn("api.director.create.hook_check_failed", "err", err)
				writeJSONError(w, http.StatusConflict, err)
				return
			}
		}

		if strings.TrimSpace(body.Prompt) == "" && len(body.Attachments) == 0 {
			writeJSONError(w, http.StatusBadRequest, errors.New("prompt or attachments must be provided"))
			return
		}
		userEmail := strings.TrimSpace(body.UserEmail)
		if userEmail != "" {
			if _, err := mail.ParseAddress(userEmail); err != nil {
				writeJSONError(w, http.StatusBadRequest, errors.New("user_email is not a valid email address"))
				return
			}
		}

		// Every attachment id must resolve to a staged upload before the session
		// is created — an id that doesn't is a 400 and no session is created, no
		// tmux window spawned. Duplicate ids are rejected too: MoveStagedUpload
		// moves (not copies) the file, so a repeated id would fail to resolve on
		// its second move and there is no valid outcome for "attach the same
		// staged file twice".
		seenAttachments := make(map[string]bool, len(body.Attachments))
		for _, attachmentID := range body.Attachments {
			if seenAttachments[attachmentID] {
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("duplicate attachment %q", attachmentID))
				return
			}
			seenAttachments[attachmentID] = true
			if _, err := directorsess.ResolveStagingUpload(projectDir, attachmentID); err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("unresolved attachment %q", attachmentID))
				return
			}
		}

		// The bug-report kickoff prompt is rendered server-side from the
		// embedded template. This runs before the session row is created so a
		// render failure can never leave a half-created session behind. Only
		// the ordinary prompt path keeps the caller's raw text verbatim.
		kickoffPromptBody := body.Prompt
		if kind == directorsess.KindBugReport {
			// A missing page URL must never block a bug report: someone filing
			// one is already having a bad time, so substitute a literal
			// placeholder instead of failing validation.
			pageURL := strings.TrimSpace(body.ContextURL)
			if pageURL == "" {
				pageURL = "<unknown>"
			}
			rendered, err := renderBugReportPrompt(bugReportPromptData{
				PageURL:     pageURL,
				Version:     buildInfo.Version,
				Commit:      buildInfo.Commit,
				Description: body.Prompt,
			})
			if err != nil {
				logger.Warn("api.director.create.bug_report_render_error", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			kickoffPromptBody = rendered
		}

		sess, err := store.CreateKind(r.Context(), kind, body.AgentName, body.PlanMode, body.Label, "")
		if err != nil {
			logger.Warn("api.director.create.store_error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		sess.UserEmail = userEmail
		if userEmail != "" {
			if err := store.SetUserEmail(r.Context(), sess.ID, userEmail); err != nil {
				logger.Warn("api.director.create.set_email_error", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
		}

		// The session id now exists, so the staged files can move into its
		// upload directory (same filesystem, os.Rename — RemoveUploads on
		// close/end already covers them once they belong to the session).
		var attachments []directorsess.Attachment
		for _, attachmentID := range body.Attachments {
			path, err := directorsess.MoveStagedUpload(projectDir, sess.ID, attachmentID)
			if err != nil {
				directorsess.RemoveUploads(projectDir, sess.ID)
				_ = store.Close(r.Context(), sess.ID)
				logger.Warn("api.director.create.move_attachment_error", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			attachments = append(attachments, directorsess.Attachment{Path: path, Kind: directorsess.AttachmentKindForPath(path)})
		}
		kickoffPrompt := directorsess.FormatAttachmentMarkers(kickoffPromptBody, attachments)

		if err := rt.Spawn(r.Context(), sess, kickoffPrompt, body.PlanMode); err != nil {
			directorsess.RemoveUploads(projectDir, sess.ID)
			_ = store.Close(r.Context(), sess.ID)
			logger.Warn("api.director.create.spawn_error", "err", err)
			status := http.StatusInternalServerError
			if errors.Is(err, directorsess.ErrClaudeWorkspaceTrustRequired) {
				status = http.StatusConflict
			}
			// Startup failures carry client-ready text; drop the internal
			// wrapping prefixes.
			var startupErr *directorsess.StartupError
			if errors.As(err, &startupErr) {
				err = startupErr
			}
			writeJSONError(w, status, err)
			return
		}

		// Re-fetch after spawn to get the updated tmux window.
		sess, err = store.Get(r.Context(), sess.ID)
		if err != nil {
			logger.Warn("api.director.create.get_error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if llmClient != nil && strings.TrimSpace(body.Prompt) != "" {
			sessID := sess.ID
			startedAt := sess.StartedAt
			prompt := body.Prompt
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				raw, err := llmClient.ChatOnce(ctx, prompts.DirectorTitle, prompt, llm.WithMaxTokens(24), llm.WithTemperature(0.2))
				if err != nil {
					logger.Debug("api.director.create.title_gen_error", "err", err)
					return
				}
				title := sanitizeTitle(raw)
				if title == "" {
					return
				}
				current, err := store.Get(ctx, sessID)
				if err != nil {
					logger.Debug("api.director.create.title_gen_get_error", "err", err)
					return
				}
				want := directorsess.DefaultLabel(startedAt.Local())
				if current.Label != want {
					return
				}
				if err := store.UpdateLabel(ctx, sessID, title); err != nil {
					logger.Debug("api.director.create.title_gen_update_error", "err", err)
				}
			}()
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(toDirectorSessionJSON(sess))
	})
}

// sanitizeTitle cleans an LLM-generated title string to a safe tab label of at
// most 20 runes. Returns "" if nothing meaningful remains after cleaning.
func sanitizeTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip surrounding quote characters (single, double, backtick).
	for len(s) >= 2 {
		first := rune(s[0])
		last := rune(s[len(s)-1])
		if (first == '"' && last == '"') ||
			(first == '\'' && last == '\'') ||
			(first == '`' && last == '`') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		} else {
			break
		}
	}
	// Drop a leading "Title:" or "Title: " prefix the model may add.
	if after, ok := strings.CutPrefix(s, "Title:"); ok {
		s = strings.TrimSpace(after)
	}
	// Collapse internal whitespace runs.
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	// Truncate to 20 runes.
	runes := []rune(s)
	if len(runes) > 20 {
		runes = runes[:20]
		s = string(runes)
	}
	return s
}

// computeWindowStatus derives the windowStatus for a session at read time.
// It returns "attention", "running", or "" by checking (in order):
//  1. persisted session.Status == "attention"
//  2. unresolved ExitPlanMode in conversation store
//  3. unresolved AskUserQuestion in conversation store
//  4. an AskUserQuestion form visible in the TUI pane (independent of whether
//     the structured PreToolUse row landed — see askUserQuestionDiagnosticMessage)
//  5. DetectPendingPrompt (TUI pending prompt)
//  6. latest turn failed on a provider usage limit
//  7. working tmux pane → "running"
//
// It also returns that usage-limit failure (nil when there is none), whichever
// check decided the status.
//
// It returns the derived windowStatus alongside the session as read after any
// self-heal, since a successful reconcile changes the persisted status field
// that callers also serialize — they must build their JSON from this
// returned session, not the one passed in, or the response would report
// windowStatus "active" while status still says "attention".
func computeWindowStatus(ctx context.Context, store *directorsess.Store, sess directorsess.Session, convStore *conversation.Store, rt DirectorRuntime, mon WorkingMonitor) (string, directorsess.Session, *directorUsageLimitJSON) {
	if sess.Status == "attention" && rt != nil {
		// Self-heal a stale flag before honouring it: a question, plan, or
		// permission prompt answered directly in the tmux pane never touches
		// this persisted field otherwise. Errors and a nil rt degrade to the
		// pre-existing behaviour of trusting the persisted status.
		if err := rt.ReconcileAttention(ctx, sess.ID); err == nil {
			if fresh, gErr := store.Get(ctx, sess.ID); gErr == nil {
				sess = fresh
			}
		}
	}
	usageLimit := directorUsageLimit(ctx, sess, convStore)
	if sess.Status == "attention" {
		return "attention", sess, usageLimit
	}
	if convStore != nil {
		convKey := "director:" + sess.ID
		if _, pending, err := convStore.FindPendingExitPlanModeID(ctx, convKey); err == nil && pending {
			return "attention", sess, usageLimit
		}
		if _, pending, err := convStore.FindPendingAskUserQuestionID(ctx, convKey); err == nil && pending {
			return "attention", sess, usageLimit
		}
	}
	if rt != nil {
		// A visible AskUserQuestion form always means the session is blocked
		// on the user, even when the structured hook row never arrived — a
		// hook failure must never make the session look idle.
		if active, err := rt.DetectAskUserQuestionForm(ctx, sess.ID); err == nil && active {
			return "attention", sess, usageLimit
		}
		if prompt, err := rt.DetectPendingPrompt(ctx, sess.ID); err == nil && prompt != nil {
			return "attention", sess, usageLimit
		}
	}
	if usageLimit != nil {
		return "attention", sess, usageLimit
	}
	if directorWorkingStatus(sess, mon).Working {
		return "running", sess, usageLimit
	}
	return "", sess, usageLimit
}

// directorUsageLimit returns the usage-limit failure sess is stopped on, or
// nil. It is derived from the transcript on every read and never persisted:
// ReconcileAttention would clear a stored status. Closed sessions never report
// one.
func directorUsageLimit(ctx context.Context, sess directorsess.Session, convStore *conversation.Store) *directorUsageLimitJSON {
	if convStore == nil || sess.Status == "closed" {
		return nil
	}
	limit, err := convStore.ActiveUsageLimit(ctx, "director:"+sess.ID)
	if err != nil || limit == nil {
		return nil
	}
	return &directorUsageLimitJSON{
		ID:       strconv.FormatInt(limit.Seq, 10),
		Provider: limit.Provider,
		Message:  limit.Message,
	}
}

func directorListSessionsHandler(store *directorsess.Store, convStore *conversation.Store, rt DirectorRuntime, mon WorkingMonitor, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions, err := store.List(r.Context(), false)
		if err != nil {
			logger.Warn("api.director.list.error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		out := make([]directorSessionJSON, 0, len(sessions))
		for _, s := range sessions {
			windowStatus, resolved, usageLimit := computeWindowStatus(r.Context(), store, s, convStore, rt, mon)
			j := toDirectorSessionJSON(resolved)
			j.WindowStatus = windowStatus
			j.UsageLimit = usageLimit
			out = append(out, j)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": out})
	})
}

func directorGetSessionHandler(store *directorsess.Store, convStore *conversation.Store, rt DirectorRuntime, mon WorkingMonitor, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		sess, err := store.Get(r.Context(), id)
		if errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		if err != nil {
			logger.Warn("api.director.get.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		windowStatus, resolved, usageLimit := computeWindowStatus(r.Context(), store, sess, convStore, rt, mon)
		out := toDirectorSessionJSON(resolved)
		out.WindowStatus = windowStatus
		out.UsageLimit = usageLimit
		if prompt, pErr := rt.DetectPendingPrompt(r.Context(), id); pErr == nil {
			out.PendingPrompt = prompt
		}
		// An AskUserQuestion form on screen with no unresolved structured row
		// means the managed PreToolUse hook did not deliver it — surface a
		// diagnostic instead of leaving the dashboard with no explanation.
		if formActive, fErr := rt.DetectAskUserQuestionForm(r.Context(), id); fErr == nil && formActive {
			hasRow := false
			if convStore != nil {
				if _, pending, rErr := convStore.FindPendingAskUserQuestionID(r.Context(), "director:"+id); rErr == nil {
					hasRow = pending
				}
			}
			if !hasRow {
				out.AskUserQuestionDiagnostic = askUserQuestionDiagnosticMessage
				if isCodexSession(r.Context(), rt, id) {
					out.AskUserQuestionDiagnostic = codexQuestionDiagnosticMessage
				}
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	})
}

func directorAnswerPromptHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Key      string `json:"key"`
			PromptID string `json:"prompt_id"` // optional; validated when present
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		if strings.TrimSpace(body.Key) == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("key must not be empty"))
			return
		}

		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.answer_prompt.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.AnswerPrompt(r.Context(), id, body.Key, body.PromptID); err != nil {
			if errors.Is(err, directorsess.ErrNoPendingPrompt) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			logger.Warn("api.director.answer_prompt.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorInterruptHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.interrupt.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.Interrupt(r.Context(), id); err != nil {
			logger.Warn("api.director.interrupt.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// mergedDirectorMsg is a flattened representation used to sort messages from
// directorsess.Store and conversation.Store before assigning synthetic seqs.
type mergedDirectorMsg struct {
	ts      time.Time
	source  string // "dir" or "conv" — used as tiebreaker
	srcSeq  int64
	msgType string
	payload json.RawMessage
}

func directorGetMessagesHandler(store *directorsess.Store, convStore *conversation.Store, mon WorkingMonitor, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		sinceStr := r.URL.Query().Get("since")
		limitStr := r.URL.Query().Get("limit")

		var since int64
		if sinceStr != "" {
			v, err := strconv.ParseInt(sinceStr, 10, 64)
			if err != nil || v < 0 {
				writeJSONError(w, http.StatusBadRequest, errors.New("since must be a non-negative integer"))
				return
			}
			since = v
		}

		limit := 200
		if limitStr != "" {
			v, err := strconv.Atoi(limitStr)
			if err != nil || v <= 0 {
				writeJSONError(w, http.StatusBadRequest, errors.New("limit must be a positive integer"))
				return
			}
			if v > 1000 {
				v = 1000
			}
			limit = v
		}

		// Verify session exists.
		sess, err := store.Get(r.Context(), id)
		if errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.messages.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		// Fetch ALL directorsess messages (user + system + permission events).
		// We ignore the since param here and apply it via synthetic seqs after
		// merging so that the combined timeline remains consistent across polls.
		dirMsgs, err := store.Messages(r.Context(), id, 0, 10000)
		if err != nil {
			logger.Warn("api.director.messages.list_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		merged := make([]mergedDirectorMsg, 0, len(dirMsgs))
		for _, m := range dirMsgs {
			merged = append(merged, mergedDirectorMsg{
				ts:      m.CreatedAt,
				source:  "dir",
				srcSeq:  m.Seq,
				msgType: m.Type,
				payload: m.Payload,
			})
		}

		// Merge in agent messages captured via conversation.Store (the JSONL
		// ingest path). User messages are skipped to avoid duplication with the
		// dirStore entries written by Spawn/SendPrompt. Tool call and result
		// rows are included so the dashboard can render interactive widgets
		// like ExitPlanMode and AskUserQuestion, which live in tool_call rows.
		// runtime_error rows show why a turn failed.
		if convStore != nil {
			convKey := "director:" + id
			convMsgs, _, convErr := convStore.ListMessages(r.Context(), convKey, 0, 10000)
			if convErr == nil {
				for _, m := range convMsgs {
					switch m.Role {
					case "assistant", "tool_call", "tool_result", conversation.RoleRuntimeError:
					default:
						continue
					}
					payload := json.RawMessage(m.PayloadJSON)
					if len(payload) == 0 {
						p, _ := json.Marshal(m.RenderedText)
						payload = p
					}
					merged = append(merged, mergedDirectorMsg{
						ts:      m.Ts,
						source:  "conv",
						srcSeq:  m.Seq,
						msgType: m.Role,
						payload: payload,
					})
				}
			}
		}

		// Sort by (ts, source, srcSeq) for a deterministic, append-stable order.
		// "conv" sorts before "dir" so that assistant responses that arrive at
		// the same millisecond as the follow-up user message appear first.
		sort.Slice(merged, func(i, j int) bool {
			if !merged[i].ts.Equal(merged[j].ts) {
				return merged[i].ts.Before(merged[j].ts)
			}
			if merged[i].source != merged[j].source {
				return merged[i].source < merged[j].source
			}
			return merged[i].srcSeq < merged[j].srcSeq
		})

		// Assign synthetic 1-based seqs and apply the since filter.
		out := make([]directorMessageJSON, 0, min(limit, len(merged)))
		var nextSince int64 = since
		for i, m := range merged {
			syntheticSeq := int64(i + 1)
			if syntheticSeq <= since {
				continue
			}
			if len(out) >= limit {
				break
			}
			out = append(out, directorMessageJSON{
				Seq:       syntheticSeq,
				RowID:     m.source + "-" + strconv.FormatInt(m.srcSeq, 10),
				Type:      m.msgType,
				Payload:   m.payload,
				CreatedAt: m.ts.UTC().Format(time.RFC3339Nano),
			})
			nextSince = syntheticSeq
		}

		working := directorWorkingStatus(sess, mon)

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"messages":    out,
			"next_since":  nextSince,
			"total_count": int64(len(merged)),
			"working":     toWorkingStatusJSON(working),
		})
	})
}

// directorWorkingStatus returns the working status for the session's tmux window
// from the shared monitor. Returns a zero Status when the monitor is nil or
// the session has no window assigned.
func directorWorkingStatus(sess directorsess.Session, mon WorkingMonitor) workingstatus.Status {
	if mon == nil || strings.TrimSpace(sess.TmuxWindow) == "" {
		return workingstatus.Status{}
	}
	return mon.Status(sess.TmuxWindow)
}

func directorSendMessageHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger, projectDir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Text        string   `json:"text"`
			PlanMode    bool     `json:"plan_mode"`
			Attachments []string `json:"attachments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.send.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		// Every attachment id must resolve to a staged upload before anything
		// is moved or sent — mirrors directorCreateSessionHandler exactly.
		seenAttachments := make(map[string]bool, len(body.Attachments))
		for _, attachmentID := range body.Attachments {
			if seenAttachments[attachmentID] {
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("duplicate attachment %q", attachmentID))
				return
			}
			seenAttachments[attachmentID] = true
			if _, err := directorsess.ResolveStagingUpload(projectDir, attachmentID); err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("unresolved attachment %q", attachmentID))
				return
			}
		}

		var attachments []directorsess.Attachment
		for _, attachmentID := range body.Attachments {
			path, err := directorsess.MoveStagedUpload(projectDir, id, attachmentID)
			if err != nil {
				logger.Warn("api.director.send.move_attachment_error", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			attachments = append(attachments, directorsess.Attachment{Path: path, Kind: directorsess.AttachmentKindForPath(path)})
		}
		text := directorsess.FormatAttachmentMarkers(body.Text, attachments)

		if err := rt.SendPrompt(r.Context(), id, text, body.PlanMode); err != nil {
			logger.Warn("api.director.send.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorSetPlanModeHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.plan_mode.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.SetPlanMode(r.Context(), id, body.Enabled); err != nil {
			if errors.Is(err, directorsess.ErrPaneBusy) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			logger.Warn("api.director.plan_mode.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorApproveHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			RequestID string `json:"request_id"`
			Decision  string `json:"decision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		switch body.Decision {
		case "allow", "allow_once", "deny":
		default:
			writeJSONError(w, http.StatusBadRequest, errors.New(`decision must be "allow", "allow_once", or "deny"`))
			return
		}

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.approve.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.RespondPermission(r.Context(), id, body.RequestID, body.Decision); err != nil {
			if errors.Is(err, directorsess.ErrNoPendingPermission) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			logger.Warn("api.director.approve.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorApprovePlanHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Decision  string `json:"decision"`
			ToolUseID string `json:"tool_use_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		switch body.Decision {
		case "approve", "reject":
		default:
			writeJSONError(w, http.StatusBadRequest, errors.New(`decision must be one of: approve, reject`))
			return
		}

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.approve_plan.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.AnswerPlan(r.Context(), id, body.Decision, body.ToolUseID); err != nil {
			if errors.Is(err, directorsess.ErrNoUnresolvedPlan) || errors.Is(err, directorsess.ErrStalePlanDecision) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			if errors.Is(err, directorsess.ErrReminderNotDelivered) {
				// The approval itself is already committed by this point (keystroke
				// sent, plan_approval audit row recorded, plan_mode flipped) -- only
				// the post-approval reminder delivery is unconfirmed. Mirror the 504
				// directorAnswerQuestionHandler uses for the analogous "action took
				// effect but Claude did not record it" case (:1396): distinguishable
				// from full success (204), from the 409 stale-plan case, and from a
				// genuine 500. The dashboard resends via retry-post-approval.
				writeReminderNotDeliveredResponse(w, err)
				return
			}
			logger.Warn("api.director.approve_plan.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// writeReminderNotDeliveredResponse reports that a plan approval was recorded
// but the post-approval Director reminder could not be verified as delivered.
// The "code" field lets callers (the dashboard) branch on this specific
// condition without string-matching the error message.
func writeReminderNotDeliveredResponse(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusGatewayTimeout)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{
		Error: err.Error(),
		Code:  "reminder_not_delivered",
	})
}

// directorRetryPostApprovalHandler re-runs the post-approval continuation
// (interrupt + reminder) for a session whose Director reminder was not
// confirmed delivered. It never re-sends the plan-approval keystroke: that
// action is irreversible and already committed by the time this can be
// called. The runtime method is idempotent, so calling this against a
// session whose reminder is already recorded succeeds without re-sending
// anything.
func directorRetryPostApprovalHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.retry_post_approval.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.RetryPostApproval(r.Context(), id); err != nil {
			if errors.Is(err, directorsess.ErrNoPlanApprovalRecorded) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			if errors.Is(err, directorsess.ErrReminderNotDelivered) {
				writeReminderNotDeliveredResponse(w, err)
				return
			}
			logger.Warn("api.director.retry_post_approval.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorUpdateSessionHandler(store *directorsess.Store, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Label string `json:"label"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}

		sess, err := store.Get(r.Context(), id)
		if errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		if err != nil {
			logger.Warn("api.director.update.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		label := strings.TrimSpace(body.Label)
		if label == "" {
			label = directorsess.DefaultLabel(sess.StartedAt.Local())
		} else if utf8.RuneCountInString(label) > 200 {
			writeJSONError(w, http.StatusBadRequest, errors.New("label must not exceed 200 characters"))
			return
		}

		if err := store.UpdateLabel(r.Context(), id, label); err != nil {
			if errors.Is(err, directorsess.ErrSessionNotFound) {
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			logger.Warn("api.director.update.label_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		sess.Label = label
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(toDirectorSessionJSON(sess))
	})
}

func directorDeleteSessionHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		// Verify session exists.
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.delete.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.Close(r.Context(), id); err != nil {
			logger.Warn("api.director.delete.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorEndSessionHandler(store *directorsess.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		// Verify session exists (404 for unknown sessions).
		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.end.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if err := rt.EndSession(r.Context(), id); err != nil {
			logger.Warn("api.director.end.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func directorAnswerQuestionHandler(store *directorsess.Store, convStore *conversation.Store, rt DirectorRuntime, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			RequestID string                      `json:"request_id"`
			Questions []directorsess.QuestionSpec `json:"questions"`
			Answers   []directorsess.AnswerEntry  `json:"answers"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		if strings.TrimSpace(body.RequestID) == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("request_id must not be empty"))
			return
		}
		if len(body.Answers) == 0 {
			writeJSONError(w, http.StatusBadRequest, errors.New("answers must not be empty"))
			return
		}
		if len(body.Questions) == 0 {
			writeJSONError(w, http.StatusBadRequest, errors.New("questions must not be empty"))
			return
		}
		if len(body.Questions) != len(body.Answers) {
			writeJSONError(w, http.StatusBadRequest, errors.New("questions and answers must have the same length"))
			return
		}

		if _, err := store.Get(r.Context(), id); errors.Is(err, directorsess.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err)
			return
		} else if err != nil {
			logger.Warn("api.director.answer.get_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		// effectiveRequestID is the real toolu_* we wait for in the transcript.
		// wasSynth is set when the request carried a synth ID and JSONL had not
		// yet deduped the real toolu_* at pre-flight time; in that case we run a
		// synth-aware poll loop after AnswerQuestion instead of pollForToolResult.
		effectiveRequestID := body.RequestID
		wasSynth := false

		if convStore != nil {
			convKey := "director:" + id
			if strings.HasPrefix(body.RequestID, "orcha-synth-") {
				// Synth ID path: the UI answered before knowing the real toolu_*.
				// Find the pending AskUserQuestion in the store. The dedup mechanism
				// rewrites the synth row to the real toolu_* once JSONL catches up.
				realID, found, err := convStore.FindPendingAskUserQuestionID(r.Context(), convKey)
				if err != nil {
					logger.Warn("api.director.answer.find_pending_error", "id", id, "err", err)
					writeJSONError(w, http.StatusInternalServerError, err)
					return
				}
				if !found {
					writeJSONError(w, http.StatusConflict, errors.New("AskUserQuestion already answered or not found"))
					return
				}
				if strings.HasPrefix(realID, "orcha-synth-") {
					// JSONL has not yet deduped the real toolu_*. Check whether the
					// AskUserQuestion form is currently visible in the Director pane.
					// Claude can render and block on the form before writing the
					// tool_use line to JSONL, so using the form as the readiness
					// signal avoids the deadlock where the web UI refuses to send
					// keys and the TUI never advances (orcha-8ljt).
					formActive, formErr := rt.DetectPendingAskUserQuestion(r.Context(), id)
					if formErr != nil {
						logger.Warn("api.director.answer.detect_form_error", "id", id, "err", formErr)
					}
					if !formActive {
						// Form not yet visible; legitimately not ready.
						writeJSONError(w, http.StatusConflict, errors.New("AskUserQuestion TUI form not ready; retry"))
						return
					}
					// Form is active: send keys and then run the synth-aware poll
					// loop so we wait for durable evidence before clearing attention.
					wasSynth = true
				} else {
					effectiveRequestID = realID
				}
			} else {
				// Real toolu_* path: use the existing resolved check.
				resolved, err := isAskUserQuestionResolved(r.Context(), convStore, id, body.RequestID)
				if err != nil {
					logger.Warn("api.director.answer.check_error", "id", id, "err", err)
					writeJSONError(w, http.StatusInternalServerError, err)
					return
				}
				if resolved {
					writeJSONError(w, http.StatusConflict, errors.New("AskUserQuestion already answered or not found"))
					return
				}
			}
		}

		agentName := "Claude"
		if isCodexSession(r.Context(), rt, id) {
			agentName = "Codex"
		}

		if err := rt.AnswerQuestion(r.Context(), id, body.Questions, body.Answers); err != nil {
			logger.Warn("api.director.answer.error", "id", id, "err", err)
			// The runtime cannot drive some requested inputs at all: a
			// multi-select question with custom text in the preview/notes
			// layout has no free-text entry point in the Claude Code TUI
			// itself (ordinary numbered/description multi-select layouts are
			// fully supported). That is a client-input/pane-state problem,
			// not a server failure — map it to 422 rather than the 500
			// genuine infrastructure errors (tmux capture failure, session
			// errors) still get below.
			if errors.Is(err, directorsess.ErrAskUserQuestionCustomTextRowUnavailable) {
				writeJSONError(w, http.StatusUnprocessableEntity, err)
				return
			}
			// The form was not in a state the driver could answer from; the
			// user can retry once it is.
			if errors.Is(err, directorsess.ErrQuestionFormState) {
				writeJSONError(w, http.StatusConflict, err)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if convStore != nil {
			convKey := "director:" + id
			var ok bool
			var resolvedID string
			var err error
			if wasSynth {
				ok, resolvedID, err = pollForSynthAwareToolResult(r.Context(), convStore, convKey, answerResultTimeout)
			} else {
				ok, err = pollForToolResult(r.Context(), convStore, convKey, effectiveRequestID, answerResultTimeout)
				resolvedID = effectiveRequestID
			}
			if err != nil {
				logger.Warn("api.director.answer.result_poll_error", "id", id, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			if !ok {
				logger.Warn("api.director.answer.result_timeout", "id", id, "request_id", body.RequestID)
				writeJSONError(w, http.StatusGatewayTimeout, errors.New("answer sent but "+agentName+" did not record it; retry"))
				return
			}
			rejected, mismatches := checkAUQResult(r.Context(), convStore, convKey, resolvedID, body.Questions, body.Answers,
				logger.With("id", id, "request_id", resolvedID), "api.director.answer")
			if rejected {
				writeJSONError(w, http.StatusUnprocessableEntity, errors.New("answer rejected by "+agentName+"; check the session for clarification"))
				return
			}
			if len(mismatches) > 0 {
				// The tool call is already resolved by the time we get here —
				// Claude may already have continued past it — so there is no
				// AUQ left to retry. Clear attention/pending state instead of
				// leaving the session stuck waiting for a retry that can't
				// happen, and report what was requested vs. what got recorded
				// so the caller can decide what to do next.
				if err := store.UpdateStatus(r.Context(), id, "active"); err != nil {
					logger.Warn("api.director.answer.clear_attention_error", "id", id, "err", err)
				}
				writeAUQMismatchResponse(w, mismatches)
				return
			}
		}

		if err := store.UpdateStatus(r.Context(), id, "active"); err != nil {
			logger.Warn("api.director.answer.clear_attention_error", "id", id, "err", err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// checkAUQResult inspects the recorded tool_result for an answered
// AskUserQuestion. rejected reports that Claude refused the answer
// (is_error:true); mismatches lists the questions whose recorded answer differs
// from what was requested. A missing or unparsable payload reports neither.
func checkAUQResult(ctx context.Context, convStore *conversation.Store, convKey, toolCallID string, questions []directorsess.QuestionSpec, answers []directorsess.AnswerEntry, logger *slog.Logger, event string) (rejected bool, _ []auqMismatchQuestion) {
	payload, found, err := convStore.GetToolResultPayload(ctx, convKey, toolCallID)
	if err != nil || !found {
		return false, nil
	}
	var env askUserQuestionToolResultEnv
	if json.Unmarshal([]byte(payload), &env) != nil {
		return false, nil
	}
	var resultContent string
	for _, c := range env.Message.Content {
		if c.IsError {
			logger.Warn(event + ".rejected")
			return true, nil
		}
		if text := toolResultText(c.Content); text != "" {
			resultContent = text
		}
	}
	// A stale/misdirected key during tmux navigation can toggle the
	// wrong option (orcha-x1i57): the handler returning 204 in that
	// case would silently drop a user selection. Compare what Claude
	// actually recorded against what was requested and surface a
	// mismatch as a non-2xx error instead of treating a corrupted
	// answer as delivered.
	//
	// Prefer the structured toolUseResult.answers map (stable across
	// Claude Code versions) and fall back to prose parsing only when
	// it is absent. Only answers the parser actually decoded (Decoded
	// == true) are compared: an undecoded answer means the source
	// format wasn't recognized, and asserting a mismatch against a
	// guess would itself be the false-positive this is guarding
	// against.
	//
	// The nil check (not len()>0) is deliberate: json.Unmarshal leaves
	// Answers nil when the "answers" key is absent from the envelope,
	// but sets it to a non-nil empty map when the key is present as
	// `{}`. Presence, not non-emptiness, is what makes this map
	// authoritative — a present-but-empty map (Claude recorded answers
	// for nothing) must still be resolved structurally so every
	// requested question comes back as a decoded, empty-vs-requested
	// mismatch rather than silently falling back to (possibly absent
	// or unrecognized) prose.
	var parsed []auqParsedAnswer
	if env.ToolUseResult.Answers != nil {
		parsed = resolveAUQAnswersFromToolUseResult(questions, env.ToolUseResult.Answers, env.ToolUseResult.Annotations)
	} else if resultContent != "" {
		parsed = parseAUQAnswers(questions, resultContent)
	}
	var mismatches []auqMismatchQuestion
	for i := range questions {
		if i >= len(answers) || i >= len(parsed) {
			break
		}
		if !parsed[i].Decoded {
			continue
		}
		want := answers[i]
		got := parsed[i]
		if stringSetsEqual(want.SelectedOptions, got.SelectedOptions) &&
			directorsess.CodexNoteText(want.CustomText) == directorsess.CodexNoteText(got.CustomText) {
			continue
		}
		logger.Warn(event+".selection_mismatch",
			"question", i, "want_options", want.SelectedOptions, "want_custom", want.CustomText,
			"got_options", got.SelectedOptions, "got_custom", got.CustomText)
		q := ""
		if i < len(questions) {
			q = questions[i].Question
		}
		mismatches = append(mismatches, auqMismatchQuestion{
			Question:            q,
			RequestedOptions:    want.SelectedOptions,
			RequestedCustomText: want.CustomText,
			RecordedOptions:     got.SelectedOptions,
			RecordedCustomText:  got.CustomText,
		})
	}
	return false, mismatches
}

// preToolUseHookBody is the JSON payload that Claude Code's PreToolUse hook
// sends on stdin and that the CLI forwards to the daemon.
type preToolUseHookBody struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	CWD            string          `json:"cwd"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
}

// directorPreToolUseHookHandler handles POST /api/director/hook/pretooluse.
// It synthesizes a tool_call row in the conversation store for AskUserQuestion
// and ExitPlanMode calls so the web UI widget renders immediately, before the
// JSONL transcript is flushed. For AskUserQuestion it also sets the session
// status to "attention" so the sidebar shows yellow.
func directorPreToolUseHookHandler(store *directorsess.Store, convStore *conversation.Store, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if convStore == nil {
			w.WriteHeader(http.StatusOK)
			return
		}

		var body preToolUseHookBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			logger.Warn("api.director.hook.pretooluse.decode_error", "err", err)
			writeJSONError(w, http.StatusBadRequest, err)
			return
		}

		synthToolName := body.ToolName
		synthInput := body.ToolInput
		idPrefix := "orcha-synth-"

		switch body.ToolName {
		case "AskUserQuestion", "ExitPlanMode":
			// handled below unchanged
		case "Write":
			// Only synthesize when the plan file path is under ~/.claude/plans/.
			content, ok := planFileContentFromWriteInput(body.ToolInput)
			if !ok {
				w.WriteHeader(http.StatusOK)
				return
			}
			// Rewrite as ExitPlanMode so all downstream detection keeps working,
			// but tag the row as a non-actionable DRAFT (orcha-draft- prefix):
			// it renders the evolving plan text but must never be treated as a
			// pending plan awaiting approval. Only the real ExitPlanMode
			// PreToolUse hook (case above) or JSONL tool_call creates an
			// actionable row.
			synthToolName = "ExitPlanMode"
			idPrefix = "orcha-draft-"
			inp, err := json.Marshal(map[string]string{"plan": content})
			if err != nil {
				logger.Warn("api.director.hook.pretooluse.write_marshal_error", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			synthInput = json.RawMessage(inp)
		default:
			w.WriteHeader(http.StatusOK)
			return
		}

		capture, err := convStore.FindCaptureByLogPath(r.Context(), body.TranscriptPath)
		if err != nil {
			// No capture for this transcript — not a tracked director session.
			w.WriteHeader(http.StatusOK)
			return
		}

		if !strings.HasPrefix(capture.CardID, "director:") {
			// Card workers only get the question widget; plans are Director-only.
			if body.ToolName == "AskUserQuestion" {
				if err := appendCardQuestion(r.Context(), convStore, capture.CardID, body.ToolUseID, body.ToolInput); err != nil {
					logger.Warn("api.director.hook.pretooluse.append_error",
						"conv_key", capture.CardID, "tool_name", body.ToolName, "err", err)
					writeJSONError(w, http.StatusInternalServerError, err)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
			return
		}

		// Verify the capture still belongs to a live session before touching
		// any state: a stale capture can claim a fresh transcript and, left
		// unchecked, would append messages to (and reopen) an unrelated,
		// already-closed director session. When the session has a stored
		// Claude session UUID (sessions spawned after this check was added),
		// body.SessionID must match it exactly -- this is the identity check
		// itself, not just a corroborating signal, so a mismatch is rejected
		// even if the window and status checks below would have passed.
		ownerSessionID := strings.TrimPrefix(capture.CardID, "director:")
		if store != nil {
			sess, err := store.Get(r.Context(), ownerSessionID)
			if err != nil {
				logger.Warn("api.director.hook.pretooluse.ownership_mismatch",
					"conv_key", capture.CardID, "capture_window", capture.WindowID,
					"session_window", "", "session_status", "missing")
				w.WriteHeader(http.StatusOK)
				return
			}
			if sess.Status == "closed" || capture.WindowID != sess.TmuxWindow {
				logger.Warn("api.director.hook.pretooluse.ownership_mismatch",
					"conv_key", capture.CardID, "capture_window", capture.WindowID,
					"session_window", sess.TmuxWindow, "session_status", sess.Status)
				w.WriteHeader(http.StatusOK)
				return
			}
			if sess.ClaudeSessionID != "" && sess.ClaudeSessionID != body.SessionID {
				logger.Warn("api.director.hook.pretooluse.session_id_mismatch",
					"conv_key", capture.CardID, "capture_window", capture.WindowID,
					"session_window", sess.TmuxWindow, "expected_session_id", sess.ClaudeSessionID,
					"got_session_id", body.SessionID)
				w.WriteHeader(http.StatusOK)
				return
			}
		}

		synthID := idPrefix + randHex(8)
		payloadJSON, err := buildSyntheticToolCallPayload(synthID, synthToolName, synthInput)
		if err != nil {
			logger.Warn("api.director.hook.pretooluse.payload_error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		ev := conversation.MessageEvent{
			Role:         "tool_call",
			ToolName:     synthToolName,
			ToolCallID:   synthID,
			PayloadJSON:  payloadJSON,
			RenderedText: synthToolName,
			Ts:           time.Now().UTC(),
		}
		if err := convStore.AppendSyntheticMessages(r.Context(), capture.CardID, []conversation.MessageEvent{ev}); err != nil {
			// Identify the affected director and tool so a failed synthetic
			// delivery can be traced to its session from the log alone.
			logArgs := []any{
				"conv_key", capture.CardID,
				"session_id", ownerSessionID,
				"tool_name", body.ToolName,
				"transcript_path", body.TranscriptPath,
			}
			if synthToolName != body.ToolName {
				logArgs = append(logArgs, "synth_tool_name", synthToolName)
			}
			logArgs = append(logArgs, "err", err)
			logger.Warn("api.director.hook.pretooluse.append_error", logArgs...)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		if body.ToolName == "AskUserQuestion" && store != nil {
			// Conditional write, not a plain UpdateStatus: the ownership check
			// above ran before the synthetic append, so a session ended while
			// this event was in flight (hook CLI deliveries retry for up to
			// 10s) would otherwise be flipped from "closed" back to
			// "attention" here and reappear in the feed. The conditional
			// UPDATE keeps an ended session closed and reports the drop.
			applied, err := store.MarkAttentionIfOpen(r.Context(), ownerSessionID)
			if err != nil {
				logger.Warn("api.director.hook.pretooluse.attention_error", "session_id", ownerSessionID, "err", err)
			} else if !applied {
				// Late delivery for a session that ended while this event was
				// in flight. Leave it closed; log so the late delivery stays
				// traceable from the daemon log alone.
				logger.Info("api.director.hook.pretooluse.attention_skipped_closed",
					"session_id", ownerSessionID, "tool_name", body.ToolName,
					"transcript_path", body.TranscriptPath)
			}
		}

		logger.Info("api.director.hook.pretooluse.synthesized",
			"conv_key", capture.CardID, "synth_id", synthID, "tool_name", body.ToolName)
		w.WriteHeader(http.StatusOK)
	})
}

// appendCardQuestion records a card worker's pending AskUserQuestion under the
// hook's tool_use_id, the ID the transcript will use. Each invocation keeps its
// own row, even before an earlier one's result has been ingested.
func appendCardQuestion(ctx context.Context, convStore *conversation.Store, cardID, toolUseID string, input json.RawMessage) error {
	if toolUseID == "" {
		return errors.New("hook payload has no tool_use_id")
	}
	payload, err := buildSyntheticToolCallPayload(toolUseID, "AskUserQuestion", input)
	if err != nil {
		return err
	}
	return convStore.AppendSyntheticMessages(ctx, cardID, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   toolUseID,
		PayloadJSON:  payload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now().UTC(),
	}})
}

// buildSyntheticToolCallPayload builds the payload_json for a synthetic
// tool_call row using the given synthetic call ID, tool name, and raw tool input.
func buildSyntheticToolCallPayload(synthID, toolName string, toolInput json.RawMessage) (string, error) {
	type block struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	type msg struct {
		Content []block `json:"content"`
	}
	type envelope struct {
		Type    string `json:"type"`
		Message msg    `json:"message"`
	}
	env := envelope{
		Type: "assistant",
		Message: msg{
			Content: []block{
				{Type: "tool_use", ID: synthID, Name: toolName, Input: toolInput},
			},
		},
	}
	b, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("director: build synthetic tool_call payload: %w", err)
	}
	return string(b), nil
}

// planFileContentFromWriteInput parses a Write tool_input and returns the file
// content when the file_path is under ~/.claude/plans/. The second return value
// is false when the path is not a plan file (so the Write is not a plan signal).
func planFileContentFromWriteInput(toolInput json.RawMessage) (content string, ok bool) {
	var inp struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(toolInput, &inp); err != nil || inp.FilePath == "" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	planDir := filepath.Join(home, ".claude", "plans")
	path := inp.FilePath
	if strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[2:])
	}
	if !strings.HasPrefix(filepath.Clean(path)+string(filepath.Separator), planDir+string(filepath.Separator)) {
		return "", false
	}
	return inp.Content, true
}

// randHex returns n random bytes encoded as a lowercase hex string.
func randHex(n int) string {
	b := make([]byte, n)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

// answerResultTimeout is the maximum time directorAnswerQuestionHandler waits
// for a tool_result to appear after sending answer keys. Overrideable in tests.
var answerResultTimeout = 30 * time.Second

// pollForToolResult polls the conversation store until a tool_result row exists
// for toolCallID in convKey, or until timeout. Returns false on timeout.
func pollForToolResult(ctx context.Context, convStore *conversation.Store, convKey, toolCallID string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := convStore.HasToolResult(ctx, convKey, toolCallID)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// pollForSynthAwareToolResult handles post-send verification when the answer
// was submitted with a synth ID (JSONL dedup had not yet run at call time).
// It polls FindPendingAskUserQuestionID until one of three outcomes:
//   - no pending AUQ → already resolved → looks up the actual resolved tool_call_id
//     via GetLatestResolvedAUQToolCallID and returns it so the caller can check is_error
//   - pending ID transitioned to a real toolu_* → delegates to pollForToolResult,
//     returning the real toolu_* as the resolved ID
//   - timeout without resolution → returns (false, "", nil)
func pollForSynthAwareToolResult(ctx context.Context, convStore *conversation.Store, convKey string, timeout time.Duration) (bool, string, error) {
	deadline := time.Now().Add(timeout)
	for {
		id, found, err := convStore.FindPendingAskUserQuestionID(ctx, convKey)
		if err != nil {
			return false, "", err
		}
		if !found {
			// AUQ resolved. The tool_result may carry the original synth ID or a
			// deduped real toolu_* ID — look up the actual ID so the caller can
			// inspect is_error regardless of which race won.
			resolvedCallID, _, _ := convStore.GetLatestResolvedAUQToolCallID(ctx, convKey)
			return true, resolvedCallID, nil
		}
		if !strings.HasPrefix(id, "orcha-synth-") {
			// Transitioned to a real toolu_* — delegate remainder of timeout.
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return false, "", nil
			}
			ok, err := pollForToolResult(ctx, convStore, convKey, id, remaining)
			return ok, id, err
		}
		if time.Now().After(deadline) {
			return false, "", nil
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// isAskUserQuestionResolved reports true when the AskUserQuestion tool_use
// identified by requestID has already been answered (a matching tool_result
// exists in the captured conversation) or cannot be found (unknown ID).
// Returns false when the tool_use is present and has no matching tool_result.
func isAskUserQuestionResolved(ctx context.Context, convStore *conversation.Store, sessionID, requestID string) (bool, error) {
	convKey := "director:" + sessionID
	msgs, _, err := convStore.ListMessages(ctx, convKey, 0, 10000)
	if err != nil {
		return false, fmt.Errorf("directorAnswerQuestion: list messages: %w", err)
	}

	resolvedIDs := make(map[string]bool)
	foundToolUse := false

	for _, m := range msgs {
		switch m.Role {
		case "tool_result":
			var env askUserQuestionToolResultEnv
			if json.Unmarshal([]byte(m.PayloadJSON), &env) == nil {
				for _, b := range env.Message.Content {
					if b.Type == "tool_result" && b.ToolUseID != "" {
						resolvedIDs[b.ToolUseID] = true
					}
				}
			}
		case "tool_call":
			if m.ToolName != "AskUserQuestion" {
				continue
			}
			var env askUserQuestionToolUseEnv
			if json.Unmarshal([]byte(m.PayloadJSON), &env) == nil {
				for _, b := range env.Message.Content {
					if b.Type == "tool_use" && b.ID == requestID {
						foundToolUse = true
					}
				}
			}
		}
	}

	if !foundToolUse {
		return true, nil
	}
	return resolvedIDs[requestID], nil
}
