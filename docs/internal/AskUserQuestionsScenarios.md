# AskUserQuestions Scenarios

These observations come from isolated exploratory sessions, the files written
in their temporary directories, and the corresponding structured
`AskUserQuestion` tool results. Environment-specific paths, session names, and
tool versions are intentionally omitted.

## Common Observations

- Tool input shape is `questions[]`, each with `question`, `header`,
  `multiSelect`, and 2-4 `options[]` with `label` and usually `description`.
- Every observed question rendered an automatic custom text row,
  `Type something`, even though that row is not present in the tool input —
  EXCEPT the preview/notes layout (below), which has no free-text row at all.
- Multi-question calls render a top tab row and a final `Review your answers`
  submit screen.
- Single-select answers can be selected by number from a numbered form.
- Multi-select answers render checkboxes and an inline `Submit` row.
- Single-select questions with option `preview` fields render a side-by-side
  preview pane and expose a notes affordance.
- Tool results store answers as a map from question text to answer string.
  Preview selections can also populate `annotations[question].preview`; notes
  populate `annotations[question].notes`.
- The `Chat about this` meta row and the review-screen `Cancel` option were
  visible but not selected in this pass, so they are not documented here as
  answer scenarios.

## Single Choice

### Input

Prompt:

```text
I am testing standalone AskUserQuestion single choice.
Ask me 1 question via AskUserQuestion: choose exactly one answer from A, B, C.
After I answer, write a file named "answer-single-normal" containing exactly the answer I chose.
```

Then select `B`.

Observed tool input:

```json
{
  "questions": [
    {
      "question": "Choose exactly one answer:",
      "header": "Choice",
      "multiSelect": false,
      "options": [
        { "label": "A", "description": "Option A" },
        { "label": "B", "description": "Option B" },
        { "label": "C", "description": "Option C" }
      ]
    }
  ]
}
```

Observed tool result:

```json
{
  "answers": {
    "Choose exactly one answer:": "B"
  }
}
```

### Expected Output

```text
B
```

## Single Choice - Custom Text

### Input

Prompt:

```text
I am retesting AskUserQuestion custom text.
Ask me 1 question via AskUserQuestion: choose exactly one answer from A, B, C.
After I answer, write a file named "answer-single-custom-2" containing exactly the answer I chose.
```

Then select the automatic `Type something` row, type `another`, and submit.

Observed UI shape:

```text
1. A
2. B
3. C
4. Type something.
```

Observed tool result:

```json
{
  "answers": {
    "Which option do you choose?": "another"
  }
}
```

### Expected Output

```text
another
```

## Single Choice - Long Free-Form Text

Claude did not produce a zero-option free-form text area. It produced a normal
single-select question with fixed options plus the automatic `Type something`
custom row.

### Input

Prompt:

```text
I am testing AskUserQuestion free-form long custom text.
Ask me 1 question via AskUserQuestion where the intended answer is arbitrary free-form guidance, not one of a fixed set. If the tool requires options, make a single-select choice with options "Use custom guidance" and "No guidance".
After I answer, write a file named "answer-freeform-long" containing exactly the answer I provided.
```

Then select `Type something` and type:

```text
Please preserve the selected settings, keep the answer path deterministic, and avoid treating a long custom answer as a follow-up chat prompt.
```

Observed tool result:

```json
{
  "answers": {
    "What guidance or instructions would you like me to follow for this session?": "Please preserve the selected settings, keep the answer path deterministic, and avoid treating a long custom answer as a follow-up chat prompt."
  }
}
```

### Expected Output

```text
Please preserve the selected settings, keep the answer path deterministic, and avoid treating a long custom answer as a follow-up chat prompt.
```

## Explicit `Other` Option Plus Custom Text

This matters because Claude can render an authored option named `Other` and the
automatic `Type something` row at the same time.

### Input

Prompt:

```text
I'm testing a two-question AskUserQuestions flow and writing to this folder.
Can you ask me 2 questions via AskUserQuestions:
1/ Choose one radio option from: Use default kickoff, Write custom guidance, Other.
2/ Choose one radio option from: Prepend to kickoff prompt, Append to kickoff prompt, Do not include.
Use distinct question text for each question.
After I answer, write a file in this folder named "answer-explicit-other" with exactly two lines:
line 1: the answer to question 1
line 2: the answer to question 2
```

For question 1, select the automatic `Type something` row and type:

```text
boot + create cards. We don't support plan mode as mentioned but we need to support perm prompts if codex is in auto instead of yolo
```

For question 2, select `Prepend to kickoff prompt`.

Observed first-question UI shape:

```text
1. Use default kickoff
2. Write custom guidance
3. Other
4. Type something.
```

Observed tool result:

```json
{
  "answers": {
    "How should we handle the kickoff guidance?": "boot + create cards. We don't support plan mode as mentioned but we need to support perm prompts if codex is in auto instead of yolo",
    "Where should the guidance be placed in the kickoff prompt?": "Prepend to kickoff prompt"
  }
}
```

### Expected Output

```text
boot + create cards. We don't support plan mode as mentioned but we need to support perm prompts if codex is in auto instead of yolo
Prepend to kickoff prompt
```

## Multi-Select - Multiple Normal Choices

### Input

Prompt:

```text
I am testing AskUserQuestion multi-select multiple and custom.
Ask me 1 question via AskUserQuestion: select any tags from Red, Green, Blue as checkboxes, allowing multiple answers.
After I answer, write a file named "answer-multi-mixed" with the chosen answers comma-separated with no spaces.
```

Then select `Red` and `Blue`, and submit.

Observed UI shape:

```text
1. [ ] Red
2. [ ] Green
3. [ ] Blue
4. [ ] Type something
   Submit
```

Observed tool result:

```json
{
  "answers": {
    "Select any tags you want:": "Red, Blue"
  }
}
```

### Expected Output

```text
Red,Blue
```

## Batched Mixed Questions With Review Submit

This is the existing broad shape: one `AskUserQuestions` call with single-select,
multi-select, multi-select, and Yes/No questions. The form rendered a tab row and
required the final `Review your answers` submit step.

### Input

Prompt:

```text
I'm testing AskUserQuestions tool and writing to this folder.
Can you ask me 4 questions via AskUserQuestions:
1/ Select A, B, C as radio button
2/ Select M, N, O, P as checkboxes (so user can choose multiples)
3/ Select Q, R, S as checkboxes (so user can choose multiples)
4/ Just Yes / No
Use distinct question text for each question.
After I answer, write in a file in this folder named "answer-baseline" with the answer for question separated as new lines. If multiple answers (such as checkbox, comma-separate answers (no space)). For the fourth answer, write "maybe" if I choose No.
```

Then select `C`, `M`, `Q`, and `Yes`, and submit the review screen.

Observed tab row:

```text
<-  [ ] Pick one  [ ] Multi-pick 1  [ ] Multi-pick 2  [ ] Confirm  Submit  ->
```

Observed tool result:

```json
{
  "answers": {
    "Which single option do you prefer?": "C",
    "Which of these options would you like to select? (choose any)": "M",
    "Which of these additional options apply to you? (choose any)": "Q",
    "Do you confirm your selections above?": "Yes"
  }
}
```

### Expected Output

```text
C
M
Q
Yes
```

## Final Question Multi-Select With Multiple Selections

Two-question form (`Q0` single-select, `Q1` multi-select as the final question).
Selecting multiple options on `Q1` and reaching the
final question tab exposed a driver bug: the pane still showed an ACTIVE
question tab — the `❯` option cursor is still present on one option row — even
though `"✔ Submit"` is already visible in the tab row. This is different from
the true Submit-tab shape in "Batched Mixed Questions With Review Submit"
above, where no `❯` cursor line is present because focus has actually moved to
Submit.

### Observed Pane Shape (final multi-select tab, cursor still active)

```text
← ☒ Q1  ☐ Q2  ✔ Submit →

Which options apply?
  1. [✔] X
❯ 2. [✔] Y
  3. [✔] Z
  4. [ ] W
─────────────────────────────
Enter to select · Tab/Arrow keys to navigate · Esc to cancel
```

### Automation Rule — Do Not Treat Tab-Row "✔ Submit" As Already-Focused

**Bug**: the pre-Right shortcut used to check a broad "form pending" detector,
which recognizes any active AUQ form,
not specifically the Submit tab. Since the pane above still has a `❯` cursor
and a numbered-option block followed by a separator line, it also satisfies
that detector, so the driver believed the Submit screen had already been
reached and skipped the required `Right` + `Enter` keys. It then drained
waiting for the form to close, which never happened, and the whole submission
timed out with `"AskUserQuestion form remained after submit attempt"`.

**Fix**: gate the pre-Right shortcut on a detector for the free-standing review
screen or one for the focused Submit tab only. The latter requires the absence
of any line starting with `❯`
(after trimming), so it correctly returns `false` for the pane above and
`true` only once focus has genuinely moved off every option row onto Submit.
The broad detector remains correct at its other call sites in the submission
drain, where the broader
"is a form still up at all?" question is exactly what's needed.

**Rule of thumb**: `"✔ Submit"` appearing in the tab row does not mean the
Submit tab is focused — treat the pane as an active question tab (press
`Right` to reach Submit, then `Enter` to submit) whenever any option row still
carries the `❯` cursor.

## Review-Submit Confirmation Lost To A Timing Race

This is a distinct bug from "Final Question Multi-Select With
Multiple Selections" above: that one is about a stale pre-Right snapshot
mistaking an active question for the already-focused Submit tab. This one is
about losing — or prematurely considering complete — the review screen's
confirmation `Enter`.

### Scenario: Four Single-Select Questions, Answers [1, 2, 2, 1]

An interactive session called `AskUserQuestion` with four single-select
questions in one call, each option carrying a short description (the
description layout). The user answered `[1, 2, 2, 1]` from the web UI. The
final question's selection `Enter` can asynchronously auto-advance straight
to the `Review your answers` screen shortly afterward — a timing-dependent
race that does not reproduce on every run. The terminal pane was left showing:

```text
Review your answers
Ready to submit your answers?
❯ 1. Submit answers
```

and the answer request failed with a review-submit timeout, even
though the review-confirm `Enter` had already been sent once.

### Rule: A Successful `SendKey` Is Not A TUI Acknowledgement

tmux reporting that a key was written to the pane says nothing about whether
Claude's TUI had already finished rendering the state that key was aimed at.
Two consequences follow directly from this rule:

1. Before deciding whether to press `Right` on the final question, the pane
   must be captured and classified fresh; if it already shows the Submit tab
   or the review screen, `Right` must never be sent (it has nothing valid to
   act on there).
2. After a confirmation `Enter` is sent, `SendKey` returning successfully
   must never be treated as "the TUI moved on". Only a change in the observed
   pane state — the AskUserQuestion UI disappearing — closes that loop.

### Expected State Machine (Final Question → Completion)

```text
active final question
       │ (if not already Submit tab / review)
       ▼
   send Right
       │
       ▼
 observe pane ──► Submit tab focused ──► send Enter ──┐
       │                                              │
       └────────────► review screen ◄──────────────────┘
                           │
                           │ send confirm Enter, then observe
                           ▼
              ┌── AUQ UI gone → done (success)
              └── review screen persists (same signature)
                           │
                           ▼
                  bounded retry: resend confirm Enter
                  (up to askUserQuestionReviewConfirmMaxAttempts)
                           │
                  still stuck after bound → diagnostic timeout error
```

The final question's `Enter` can skip the Submit tab and land directly on
the review screen (the race above); the driver must recognize either
destination rather than assuming `Right` always produces the Submit tab.

### Rule: Bounded Retry For An Unchanged Review Screen

The submission drain does not latch a permanent "confirmation already sent"
flag. It tracks the review screen's stable signature
and treats an unchanged signature after a confirmation `Enter` as evidence
the key may have been swallowed mid-transition — the next poll
(`submission poll interval`, typically 100 ms, i.e. within the
150-250 ms range where a swallowed key is plausible) re-sends `Enter`, up to
three total confirmation attempts.
The instant the AskUserQuestion UI is no longer observed, key-sending stops
immediately — a stray `Enter` must never leak into Claude's next normal
prompt. If the review screen is still visible once both the attempt bound
and the submission timeout (typically 2 s) are exhausted, the
returned error is enriched with the last classified state (`review` /
`submit-tab` / `form` / `unknown`), the pane signature, the number of
confirmation attempts made, and a sanitized excerpt of the final pane —
enough to diagnose a stuck review screen without reproducing it live.

## Preview Options

Single-select options with `preview` fields changed the layout: options were on
the left and a preview snippet appeared on the right. The answer path still
returned the selected label strings.

### Input

Prompt:

```text
I am testing AskUserQuestion preview and long labels.
Ask me 2 questions via AskUserQuestion:
1. A single-select question comparing three implementation approaches. Each option must include a multiline preview snippet. Options: Go generator program, cp via go:generate, Embed prompts directly.
2. A single-select question with these exact long labels: JSONL-tail (Recommended), Hybrid: JSONL + terminal replay, Terminal capture diffing.
After I answer, write a file named "answer-preview-labels" with one selected answer per line.
```

Then select `Go generator program` and `JSONL-tail (Recommended)`.

Observed first-question UI shape:

```text
1. Go generator program         [preview pane]
2. cp via go:generate
3. Embed prompts directly

Notes: press n to add notes
```

Observed tool result:

```json
{
  "answers": {
    "Which implementation approach should we use?": "Go generator program",
    "Which terminal recording strategy should we use for terminal session replay?": "JSONL-tail (Recommended)"
  },
  "annotations": {
    "Which implementation approach should we use?": {
      "preview": "selected option preview text"
    },
    "Which terminal recording strategy should we use for terminal session replay?": {
      "preview": "selected option preview text"
    }
  }
}
```

### Expected Output

```text
Go generator program
JSONL-tail (Recommended)
```

## Preview Notes-Only Answer

When the preview form offered `n to add notes`, entering notes and pressing
Enter produced a real tool result without selecting any option.

Persisted contract: `answers[question]` is written as the literal sentinel
string `"(notes only)"`, and the actual user text is recorded separately in
`annotations[question].notes`. Both answer consumers must consult
`annotations` and resolve the sentinel to "no option selected" plus the note
as custom text — never surface the literal sentinel string to a caller or
render it in place of the user's note.

The current GUI does not yet expose the notes affordance for the automation
driver, but this is an in-use answer scenario:
Claude Code can and does produce this shape once the "n to add notes" prompt
is driven, so the verifier and reconstruction above must handle it correctly
even before the dashboard exposes a notes input — otherwise a notes answer
either 500s or reports a false selection mismatch to the caller.

**Automation contract:** The answer driver handles this as the
sole free-text entry point for a single-select preview/notes question: press
`n`, send the note text literally, press Enter to commit, then wait for the
TUI to auto-advance — to the next question tab (non-final) or to the review
screen (final). If the TUI does not auto-advance within the bounded wait, the
driver falls back to the existing Right-based advance. Numeric shortcuts and
blind `Down` navigation to an assumed "Other" row are never used on this
layout — see Automation Rule 2 below for why numeric shortcuts don't work
here and why blind `Down` navigation is unsafe. Multi-select questions
carrying custom text remain unsupported in this layout. Exposing this
affordance in the GUI is separate from this automation contract.

### Input

Prompt:

```text
I am testing AskUserQuestion option notes.
Ask me 1 single-select question comparing three approaches. Each option must include a multiline preview snippet so that the question UI supports notes.
After I answer, write a file named "answer-notes" containing the selected answer and any notes you received.
```

Then press `n`, type:

```text
Prefer explicit error surfaces.
```

Then press Enter.

Observed tool result:

```json
{
  "answers": {
    "Which approach would you prefer for API error handling?": "(notes only)"
  },
  "annotations": {
    "Which approach would you prefer for API error handling?": {
      "notes": "Prefer explicit error surfaces."
    }
  }
}
```

### Expected Output

```text
selected: (no option selected)
notes: Prefer explicit error surfaces.
```

## Multi-Question Preview Options in Narrow Tmux Pane

When all questions in a multi-question AUQ call carry `preview` fields, Claude
Code renders a side-by-side layout: numbered option labels on the left with a
preview box column on the right, plus a "n to add notes" footer affordance. In a
narrow (~80-col) tmux pane this layout has two automation rules that differ from
the plain numbered single-select form.

### Layout Shape

```text
←  ☐ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →
Which implementation approach?
❯ 1. Backend fix + visible UI     ┌─ Preview ──────────────────┐
   error                          │ Fix the root bug in the    │
  2. Simple approach              │ backend handler; no UI      │
  3. Refactor only                └────────────────────────────┘

Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel
```

In a narrow pane the option label soft-wraps across rows:
- Line 1: `❯ 1. Backend fix + visible UI`
- Line 2: `   error` (continuation of label) + preview box column

The full label text (`"Backend fix + visible UI error"`) is NOT a contiguous
substring of the captured pane because the preview column interleaves with the
wrap continuation.

### Automation Rule 1 — Active-Tab Detection

**Signal**: `paneIsPreviewNotesLayout` fires when the pane contains
`"n to add notes"` or `"Notes:"`. This string appears only in the footer of
preview-option question tabs; plain numbered forms omit it.

**Match strategy**: When this layout is detected AND the question spec includes
`Question` text, use `containsNormalizedText(pane, spec.Question)` as the sole
active-tab signal (skip `paneContainsNumberedOptions`). The question text is
distinct per question and is never fragmented by the soft-wrap + preview column.

**Disambiguation guard (unchanged)**: When two adjacent questions share an
identical option set (e.g. both "Yes/No"), the question text alone correctly
differentiates them. The guard at `paneMatchesQuestionContent` is unaffected
because it still requires both Options and Question to match on plain forms, and
uses Question-only on preview/notes forms.

**Options-only fallback**: When the spec has Options but no Question in
preview/notes layout, `paneContainsNumberedOptionWrapTolerant` is used. It
matches each option by checking pane lines whose `"N. "` prefix is followed by a
non-empty prefix of the option label (handling the case where the label fits
before the wrap boundary).

### Automation Rule 2 — Selection Input Method

**Numeric shortcuts do NOT work in preview/notes mode.** Even though options
render with `"1. "` prefixes (making `paneLooksLikeNumberedOptions` return
true), pressing `1` is a no-op; only cursor navigation selects an option.

**Cursor-nav + Enter must be used instead.** The driver detects
`paneIsPreviewNotesLayout` on the pre-selection pane capture and sets
`selectFromNumberedForm = false` even though `paneLooksLikeNumberedOptions`
returns true. Selection then follows the cursor-navigation path: navigate Down
to the target option index, then Enter to select.

**Auto-advance**: Enter in preview/notes layout also auto-advances to the next
question tab (same behaviour as the numeric-shortcut path on plain numbered
forms). The driver calls `waitForNextQuestionContent` after Enter for non-last
questions; if the next question appears it skips the manual Right press.

**Cursor-wait before Enter (description and preview/notes layouts)**: After each
Down key in description or preview/notes layout, the driver polls the pane until
the ❯ cursor glyph lands on the target option row (`paneActiveOptionIndex` ==
`oIdx+1`) before sending Enter. Without this wait, Enter races the async cursor
render: the TUI processes Enter before the
cursor movement is visible, selecting the previously-focused option instead of
the target. The poll is bounded by the submission timeout (typically 2 s) with
a 100 ms poll interval; if
the bound elapses or a capture fails, Enter is sent anyway so no path is worse
than the prior blind-Enter behavior.

One observed failure: a 3-question
all-descriptions form (description layout) with intended answers [2,1,2]
recorded as [1,1,1] because Down+Enter on questions 1 and 3 selected the
default option 1 instead of option 2. The answer path returned an answer
timeout. The cursor-wait fix makes selection
deterministic regardless of TUI render latency.

### Example Input

Prompt asking for 3 questions each with multiline preview snippets:

```json
{
  "questions": [
    {
      "question": "Which scope?",
      "header": "Scope",
      "multiSelect": false,
      "options": [
        { "label": "Backend fix + visible UI error", "description": "...", "preview": "..." },
        { "label": "Simple approach", "description": "...", "preview": "..." }
      ]
    },
    { ... },
    { ... }
  ]
}
```

Answering Q0=opt1, Q1=opt0, Q2=opt0 in a narrow ~80-col pane:
- Driver detects `"n to add notes"` on each question pane → uses cursor-nav + Enter
- After Q0 Enter, polls for Q1 question text → auto-advance detected → no Right
- After Q1 Enter, polls for Q2 question text → auto-advance detected → no Right
- Q2 Enter, then Right → Submit tab, Enter → submitted

## Edge Case - Empty Custom Text Rejects The Tool Use

Selecting the automatic `Type something` row on a single-select question and
pressing Enter with no text did not answer with an empty string. Claude treated
it as a rejected tool use.

### Input

Prompt:

```text
I am testing AskUserQuestion custom text.
Ask me 1 question via AskUserQuestion: choose exactly one answer from A, B, C.
After I answer, write a file named "answer-single-custom" containing exactly the answer I chose.
```

Then select `Type something` and submit without typing text.

Observed tool result content:

```text
The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file). STOP what you are doing and wait for the user to tell you how to proceed.
```

### Expected Output

No answer file was written.

## Edge Case - Multi-Select Custom Text (Versioned History)

### Earlier Version - Not A Passing Answer

I tried to reproduce a multi-select answer that combines normal checkbox options
with custom text. In the live TUI, the custom row could be edited and displayed
as checked, but the submitted answer did not include the custom value.

Observed attempt:

```text
1. [x] Red
2. [ ] Green
3. [x] Blue
4. [x] Yellow
   Submit
```

The review screen and tool result only contained:

```json
{
  "answers": {
    "Select any tags you want:": "Red, Blue"
  }
}
```

A separate custom-only multi-select attempt displayed `Yellow` in the checked
custom row, but the review screen warned that no question was answered and the
tool result content was:

```text
The user did not answer the questions.
```

At the time, the driver guarded against this path entirely and this was not
treated as a passing scenario.

### Later Version - Retested, Now Passing

Retested in an isolated terminal session, both manually and through the answer
driver. Multi-select custom text now works in the
ordinary numbered/description layout: the listed selections AND the typed
custom value both persist after the earlier regression.

Observed pane, after selecting `Red` and typing `Purple` into the auto-added
custom row (single-question form):

```text
←  ☒ Colors  ✔ Submit  →

Which colors do you like?

  1. [✔] Red
  Red
  2. [ ] Green
  Green
  3. [ ] Blue
  Blue
❯ 4. [✔] Purple
     Submit
```

Review screen and raw `toolUseResult.answers`:

```text
 ● Which colors do you like?
   → Red, Purple
```

```json
{
  "answers": {
    "Which colors do you like?": "Red, Purple"
  }
}
```

Both the listed selection (`Red`) and the custom text (`Purple`) are present,
comma-joined, in a single answers-map value, which the multi-select answer
parser handles.

#### Automation Rule - Multi-Select Custom Text Keystrokes

Confirmed against the live TUI (not assumed from a report):

- Enter on the auto-added "Type something" row is **not** an "open the text
  editor" action — it behaves exactly like Enter on any other option: it
  toggles the row's checkbox (empty-labeled) on/off. A second Enter toggles it
  back off.
- Typing directly, whether or not the row was already toggled on by a prior
  Enter, both writes the literal text into the row's label AND checks it. So
  the driver's simplest correct sequence is: Down to the row, Enter (which
  checks the still-empty row — harmless, since it's about to be given text
  anyway), type the literal custom text.
- After typing, do **not** send Enter again — Enter toggles the checkbox, and
  since typing already checked it, a following Enter would uncheck it and
  silently drop the custom answer.
- Below the custom row is an inline `Submit` (final question) or `Next`
  (non-final question) row. Reach it with a single Down, then Enter commits
  it: for a non-final question this advances to the next question tab; for
  the final question this can land directly on the `Review your answers`
  screen (skipping the ✔ Submit tab entirely), so the driver must wait for the
  pane to settle into a recognized end state before deciding whether the
  review-confirm Enter is still needed — deciding from a single capture taken
  immediately after the commit Enter risks catching a blank mid-render frame
  and concluding (wrongly) that the form is already gone.
- Never send Right while driving a multi-select custom-text answer — Down is
  what reaches the inline Next/Submit row in this flow, not Right.

This is now the default path for multi-select custom text in ordinary
numbered/description layouts. The preview/notes layout is unaffected by
this retest: it still has no free-text row at all (see Common Observations
above), so multi-select custom text there still returns
an unavailable-custom-text error before any navigation keys are sent.

## Prose Marker Changed Again

One client version changed the human-facing summary it writes into
`message.content[].content` on the AskUserQuestion tool result from:

```text
Your questions have been answered: "Q1"="A1", ...
```

to:

```text
The user answered: "Q1"="A1", ... Read the answers carefully - they may
request clarification, changes, or that you not proceed - and follow what
they actually say.
```

Example full envelope:

```json
{
  "type": "user",
  "message": {
    "role": "user",
    "content": [
      {
        "type": "tool_result",
        "tool_use_id": "toolu_TEST",
        "content": "The user answered: \"Which target should be changed?\"=\"Both targets\", \"How should build metadata be recorded?\"=\"Populate it during the build; local builds show unspecified\". Read the answers carefully - they may request clarification, changes, or that you not proceed - and follow what they actually say."
      }
    ]
  },
  "toolUseResult": {
    "questions": [ /* the original questions[] tool input */ ],
    "answers": {
      "Which target should be changed?": "Both targets",
      "How should build metadata be recorded?": "Populate it during the build; local builds show unspecified"
    },
    "annotations": {}
  }
}
```

Key takeaways:

- `message.content[].content` is human-facing, version-dependent prose. Its
  wording has now changed at least twice ("Your questions have been
  answered:" -> "The user answered:") and may change again. Treat any parser
  built against a specific prefix as a compatibility fallback, not the
  primary source.
- `toolUseResult.answers` is the preferred structured source when present: a
  stable map from exact question text to answer string, unaffected by the
  prose wording change. Prefer it whenever it is available; fall back to
  prose parsing only for older or synthetic payloads that lack it.
- Once a tool result exists for an AskUserQuestion call, that call is
  resolved and Claude may have already continued past it. The original AUQ
  cannot simply be retried — a "recorded but differs from what was
  requested" result must be reported as such (with both the requested and
  recorded values) rather than instructing the caller to retry the same,
  already-resolved question.

This drift caused a regression: answer consumers hard-coded only the old
marker, so the new prose fell through to the bare-answer parser and produced
an empty/garbled reconstructed selection, and was then compared against the
requested selection as if it had been confidently decoded — surfacing a
false `422 selection_mismatch` even though Claude had recorded the answer
correctly. The fix distinguishes "decoded, and differs" from "could not
decode" so an unrecognized prose format is never treated as a confirmed
mismatch.

## `Ask` Header Layout (Claude Code 2.1.339)

Claude Code 2.1.339 redesigned the form. The version matters here, so it is
named. Captures are in `internal/tuipending/testdata/*_v2.1.339_*`.

```text
────────────────────────────────────────────────────────────
  Ask  First ✔   Second   Submit

  Which option do you pick?
  ❯ 1. A
       Description of A.
    2. B
       Description of B.
    3. Type something else

  ↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel
```

### Layout

- Claude Code 2.1.340 starts every line of the wrapped question with a `│`
  gutter (`  │ Question text...`). Option rows, descriptions, the tab row and the
  review screen have none. `tuipending.ParseAskForm` strips the gutter, so
  `AskForm.Question` is plain text, also when the header is clipped. It only
  strips when every non-blank question line carries it, so a question that
  contains `│` itself is left alone. Captures: `*_v2.1.340_*`.
- Claude Code 2.1.347 writes the footer hints in lowercase
  (`↑/↓ to navigate · enter to select · esc to cancel`; `space to toggle`,
  `enter to confirm` and `enter to submit` likewise). `tuipending.ParseAskForm`
  and `DetectClaudeSelectDialog` ignore the case of footer hints. Option and row
  labels keep their capitals and are still matched exactly. Captures:
  `*_v2.1.347_*`.
- A one-question form has the header `Ask · <header>` and no tab row. In the tab
  row, `✔` after a name means answered. An answered single-select row also ends in `✔`. There is no `✔ Submit` and no arrows.
- There is a rule above the form and none after the options, so the older
  "separator after the options" rule does not recognise it.
- In plan mode, Claude Code 2.1.358 can draw a `Planning: <plan-file>` banner
  between the top rule and the `Ask` tabs. The path can wrap, and a blank
  line separates the banner from the tabs. The review tab may omit the banner.
- The footer is the last thing on screen. Its action depends on the focused row:

  | Focused row | Footer action |
  |---|---|
  | Single-select option, review screen | `Enter to select` |
  | Single-select custom row | `Enter to submit · ctrl+g to edit in <editor>` |
  | Multi-select option | `Space to toggle` |
  | Multi-select custom row | `Enter to confirm · ctrl+g to edit in <editor>` |
  | Multi-select `Next` / `Submit` row | `Enter to confirm` |

- `↑/↓ to navigate` is dropped when the footer does not fit. At 80 columns this
  already happens on the custom row. Narrower panes also wrap the footer.
- Multi-select questions end with an unnumbered `Next` row (`Submit` in a
  one-question form), which can hold the `❯` cursor.
- A form taller than the pane loses its top rows, often including the header and
  the cursor, and shows `↑ N more lines` next to the footer.
- Typed text wraps and is shown in full. In a detached 80x24 window, text of about
  1,000 characters or more pushes the first line of its own row off the pane. Long
  answers also push the header off the review screen.
- The `Submit` tab is the review screen: one `<header>:  <answer>` line per
  question, then `1. Submit answers` and `2. Cancel`.
- Option previews are gone. The tool rejects the `preview` field with an input
  validation error and Claude asks again without it, so the preview/notes layout
  does not occur.

### Keys

- **Single-select:** the option's number, or Enter on it, selects it and moves to
  the next question. After the last question it moves to the review screen. A
  one-question form closes at once, with no review screen.
- **Custom text:** the custom row is a text input as soon as it has focus. Its
  number moves focus there. Any other character typed on a single-select option
  row, such as `n`, also goes into it.
  - Single-select: type, then Enter records the text and moves on.
  - Multi-select: typing checks the row. Enter moves to `Next`/`Submit`, even
    when the row is empty, so there must be no "opening" Enter before typing.
    Down, then Enter, moves on.
- **Multi-select options:** Space, Enter or the option's number toggles.
- **Up/Down** move the cursor. Up from the first row wraps to the custom row.
- **Left/Right** switch tabs from an option row, but not from the custom row. In
  a one-question multi-select form, Right moves to the `Submit` row. On the
  review screen Right does nothing.

### Automation rules

1. `tuipending.ParseAskForm` reads up from the footer through the whole pane and
   requires options, a cursor and the `Ask` header. The header follows the top
   rule directly or comes after the plan banner and a blank line. If the rule
   is clipped, the capture can start at the banner, in the blank gap after it,
   or at the header. If the header is clipped, the custom row stands in for it
   and `↑ N more lines` for the cursor.
2. Rows and the cursor are recognised by their exact indentation, so similar text
   in a description or question is ignored. The review screen is recognised by
   its two rows, never by the words `Submit answers` alone.
3. This layout has its own driver, `answerAskHeaderForm`. It identifies
   a question by the text between the header and row 1 plus all option labels,
   because the prompt above, or an option, can repeat a question's text.
4. The driver reads the cursor, moves it with Up/Down, and presses Enter only once
   the pane shows it on the intended row. It never assumes the first row.
5. The user or a failed attempt may have left the form anywhere. The driver first
   goes back to question 1, then toggles only the multi-select options that
   differ from the answer. Other text already in the custom row is an error.
   So is single-select custom text ending in ` ✔`, which can be the answered mark
   or typed text. Typed text must show up in full before it is committed, or,
   when its row is taller than the pane, the visible lines must be its end.
6. The driver sends one Enter on the focused `Submit answers` row, and no key
   after the form has closed.
7. If the pane does not show the expected question or row, the driver returns an
   error and sends nothing more. This includes a form so tall that the question
   text and first option are cut off.

## AskUserQuestion vs. Generic Permission vs. Plan Approval Mutual Exclusion

**Pane shape** (before the `Ask` header layout above): `AskUserQuestion` renders as a tab row
(`←  ☐ Q1  ☐ Q2  ✔ Submit  →`), a question, numbered options with a `❯`
cursor, a horizontal-rule separator, and meta-options below the separator
(`Chat about this`, `Skip interview and plan immediately`, etc.). A generic
per-tool permission dialog renders the same numbered-option-with-cursor shape
but with no separator or meta-options below it. A plan-approval dialog is
identified independently by its stable question text and option-label markers.

Because the AskUserQuestion form and the generic permission dialog share the
same numbered-cursor-block shape, a naive parser can misclassify one as the
other. One observed failure presented a scraped AUQ tab (`1. Yes`, `2. No`,
`3. Type something.`) as a generic pending prompt while the conversation had
no pending AskUserQuestion tool-call row — the dashboard fell through to the generic
"Tool permission" banner and answering it would have submitted the wrong
value into the AUQ form.

**Automation rule**:

1. **The pending AskUserQuestion `tool_use` is not available from the JSONL
   transcript until after the question is answered.** Claude Code does not
   write the `tool_use` block for a tool call to its transcript file until the
   call resolves (i.e. until the matching `tool_result` exists). While the
   form is on screen and unanswered, there is no JSONL row to read for it.

2. **A pre-tool synthetic row is therefore the only source for the live
   dashboard AUQ widget.** A managed pre-tool hook fires before the client
   executes the tool call and writes a synthetic `tool_call` row into the
   conversation store. The dashboard's pinned `AskUserQuestion` widget is
   driven entirely by this synthetic row. If the hook fails to
   fire or fails to write the row, no synthetic row exists even though the
   form is visible in the pane.

3. **AskUserQuestion / plan-approval / generic-permission are mutually
   exclusive UI states.** One authoritative classifier selects exactly one
   state, with plan approval taking precedence over AskUserQuestion, which in
   turn takes precedence over generic permission. Prompt detection and answer
   handling use that classifier before their generic fallback, so an AskUserQuestion
   form can never be returned as `pendingPrompt` and can never be answered
   through the generic single-digit `answer-prompt` endpoint (which only
   understands one numbered choice, not the full `questions[]` schema,
   multi-select, or custom text). The session API omits the generic pending
   prompt whenever the pane classifies as AskUserQuestion, and the generic
   answer endpoint rejects that pane.

4. **Expected degraded behaviour when the hook is missing or stale.**
   Suppressing `pendingPrompt` alone would leave a user whose hook failed
   staring at a session stuck in `attention` with no explanation and no
   available action. Instead, the session handler sets a diagnostic field
   whenever the pane classifies as AskUserQuestion and no unresolved
   `AskUserQuestion` tool-call row exists for the session. The message explains
   that the structured pre-tool event was not received and directs the user to
   check the managed hook. The session remains in an attention state, and the
   dashboard treats the diagnostic as awaiting input. It renders the diagnostic
   banner in the exact slot the generic "Tool
   permission" banner would otherwise occupy — the dashboard never falls back
   to scraping the pane to reconstruct the `questions[]` payload, since the
   pane text alone cannot recover multi-select state, per-option
   descriptions, or the exact question ordering.

   When the synthetic row IS present, no diagnostic is emitted and the
   dedicated AskUserQuestion widget renders as before — this path is
   unaffected by the classifier change.

## Codex Question Form

Codex's `request_user_input` tool (plan mode only), observed with Codex CLI
0.174.0. Fixtures are `internal/tuipending/testdata/codex_question_*`.

### Layout

- A `Question N/M (K unanswered)` header, the question, numbered options with
  descriptions, and an automatic `None of the above` row. There is no
  multi-select.
- The footer is the last thing on the pane, e.g. `tab to add notes | enter to
  submit answer | ←/→ to navigate questions`, then `esc to interrupt`. It says
  `submit all` on the last of several questions, gains `option N/M` when the
  options scroll, and wraps on narrow panes.
- Scrolled options leave some rows off screen. At 80x24 with long descriptions
  the notes box is not drawn at all, although it has the focus. Orcha makes the
  window taller while it answers, then restores it.
- The notes box shows at most 6 lines (its end). A paste over 1000 characters
  appears as `[Pasted Content N chars]`; the full text is still recorded.

### Keys

| Key | Effect |
| --- | --- |
| Up / Down | Move the highlight (wraps). Moving it marks the question unanswered again. |
| digit | Answers with that option at once and moves on. |
| Enter | Submits the highlighted option and any note, then moves on. The last question submits the form. On `None of the above` without a note it only opens the notes box. |
| Tab | Opens the notes box; in a focused box, clears and closes it. |
| Left / Right | Previous or next question (wraps). In a focused notes box they move the text cursor. |
| Esc | In a focused notes box, clears it. Otherwise interrupts the turn. |
| Backspace | Clears the answer, leaving no highlight until the next Up or Down. |
| Ctrl-J | Newline in a note. |

Returning to a question that has a note shows the box without the focus: the
first Tab focuses it, the second clears it.

Submitting the last question while another is unanswered shows `Submit with
unanswered questions?` (`1. Proceed`, `2. Go back`).

Fast typed input is treated as a paste, and an Enter right after it can become
a newline. Notes are therefore sent as a bracketed paste.

### Recorded Answers

The rollout holds the `function_call` while the form is open. Its
`function_call_output.output` is a JSON string:

```json
{"answers":{"platform":{"answers":["Desktop","user_note: macOS first"]}}}
```

- Text only: `["None of the above", "user_note: ..."]`.
- Submitted unanswered: `[]`.
- Cancelled with Esc: the plain string `aborted by user after 20.3s`.
- Session closed while the question was open: no output at all.

Orcha stores the call and its output as `AskUserQuestion` rows
(`internal/conversation/codex_question.go`). A cancelled question, or one
followed by a new turn without an output, gets an error result and can no
longer be answered.
