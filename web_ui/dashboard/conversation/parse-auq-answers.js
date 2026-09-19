// parseAUQAnswers — reconstructs AskUserQuestion selections from the persisted
// tool_result content string written by Claude Code into the JSONL transcript.
// This is a JS port of parseAUQAnswers in internal/webapi/director.go — keep
// the two in sync.
//
// Three sources are handled, in preference order:
//   0. Structured (optional toolUseResult param): a stable map of exact
//      question text -> answer string, written by Claude Code alongside the
//      prose. Preferred whenever the caller has it, since the prose wording
//      below has changed at least twice. toolUseResult.annotations carries
//      the "n to add notes" affordance's per-question notes — see
//      AUQ_NOTES_ONLY_SENTINEL below.
//   1. Formatted (Claude's AUQ tool output prose), recognized by either
//      marker Claude Code has used:
//        'Your questions have been answered: "Q1"="A1", "Q2"="A2", ...'
//        'The user answered: "Q1"="A1", "Q2"="A2", ...'
//      Multi-select values are comma-separated within the quoted answer.
//   2. Bare (direct tmux-pane answers and unit-test fixtures):
//      Single-question:  just the selected label, e.g. "A"
//      Multi-select:     comma-separated labels, e.g. "N,P" or "N, P"
//      Multi-question:   newline-separated, one segment per question
//
// Precedence: structured answers run first when provided — independent of
// whether resultContent is present, empty, or unrecognized, since the
// structured map is authoritative on its own (round 3 fix: it must not be
// gated behind a resultContent presence check). Otherwise the formatted
// parser runs; if a marker matches, only the formatted parser runs (a
// question-text mismatch returns empty for that question rather than
// falling through to the bare parser). Otherwise the bare parser runs.
//
// This file is plain JS (no JSX) so it can be required from Node in unit tests.
// It is included as a regular <script> in the dashboard HTML before viewer.js,
// making parseAUQAnswers available globally for the Babel-transpiled JSX components.

var AUQ_FORMATTED_MARKERS = [
  'Your questions have been answered:',
  'The user answered:',
]

// AUQ_NOTES_ONLY_SENTINEL is the literal string Claude Code writes into
// toolUseResult.answers[question] when the user answered via the "n to add
// notes" affordance without selecting any option. The actual note text is
// recorded separately in toolUseResult.annotations[question].notes. Matched
// only in this notes context, never as a general option label.
var AUQ_NOTES_ONLY_SENTINEL = '(notes only)'

function splitAUQAnswerText(q, answerText) {
  var options = Array.isArray(q.options) ? q.options.map(function(o) { return o.label }) : []
  if (q.multiSelect) {
    var parts = answerText.split(',').map(function(s) { return s.trim() }).filter(Boolean)
    return {
      selectedOptions: parts.filter(function(p) { return options.indexOf(p) >= 0 }),
      customText: parts.filter(function(p) { return options.indexOf(p) < 0 }).join(', '),
    }
  }
  return options.indexOf(answerText) >= 0
    ? { selectedOptions: [answerText], customText: '' }
    : { selectedOptions: [], customText: answerText }
}

function parseAUQAnswers(questions, resultContent, toolUseResult) {
  if (!Array.isArray(questions)) return []

  // --- structured parser (preferred) ---
  // Deliberately runs before the resultContent presence check below: the
  // structured map is authoritative regardless of whether prose exists, so
  // a structured-only tool result (empty/missing resultContent) must still
  // resolve through here rather than falling into the empty-answer
  // short-circuit that used to run first.
  var structuredAnswers = toolUseResult && toolUseResult.answers
  if (structuredAnswers && typeof structuredAnswers === 'object') {
    var annotations = (toolUseResult && toolUseResult.annotations) || {}
    return questions.map(function(q) {
      var answerText = structuredAnswers[q.question]
      var notesOnly = answerText === AUQ_NOTES_ONLY_SENTINEL
      var parsed = typeof answerText === 'string' && !notesOnly
        ? splitAUQAnswerText(q, answerText)
        : { selectedOptions: [], customText: '' }
      var annotation = annotations[q.question]
      var notes = annotation && typeof annotation.notes === 'string' ? annotation.notes : ''
      if (notes) parsed = { selectedOptions: parsed.selectedOptions, customText: notes }
      return parsed
    })
  }

  if (!resultContent) {
    return questions.map(function() { return { selectedOptions: [], customText: '' } })
  }

  // --- formatted parser ---
  // Used when content is Claude's formatted AUQ tool output, identified by a
  // known prefix. If a prefix matches we use this parser exclusively — the
  // bare fallback is not attempted, so a question-text mismatch returns
  // empty (triggering the one-liner fallback in the widget, not a wrong pill).
  for (var mi = 0; mi < AUQ_FORMATTED_MARKERS.length; mi++) {
    if (resultContent.indexOf(AUQ_FORMATTED_MARKERS[mi]) < 0) continue
    return questions.map(function(q) {
      var escaped = (q.question || '').replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
      var m = new RegExp('"' + escaped + '"="([^"]*)"').exec(resultContent)
      if (!m) return { selectedOptions: [], customText: '' }
      return splitAUQAnswerText(q, m[1])
    })
  }

  // --- bare parser ---
  // Handles direct tmux-pane answers and simplified test fixtures.
  // Multi-question: one newline-separated segment per question.
  // Single-question (or single-line content): whole content is the answer.
  var segments = resultContent.split('\n')
  var singleSegment = segments.length <= 1
  if (singleSegment && questions.length > 1) {
    // A single line of content cannot be confidently attributed to any one
    // of several questions; return empty for all rather than (as earlier
    // code did) applying the whole blob to every question.
    return questions.map(function() { return { selectedOptions: [], customText: '' } })
  }
  return questions.map(function(q, i) {
    var seg = (singleSegment ? resultContent : (segments[i] || '')).trim()
    if (!seg) return { selectedOptions: [], customText: '' }
    return splitAUQAnswerText(q, seg)
  })
}

if (typeof module !== 'undefined' && module.exports) module.exports = { parseAUQAnswers }
