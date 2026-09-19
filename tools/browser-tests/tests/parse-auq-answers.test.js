// Unit tests for parseAUQAnswers — the parser that reconstructs AskUserQuestion
// selections from the persisted tool_result content string.
//
// Run with: node --test tools/browser-tests/tests/parse-auq-answers.test.js
//
// Fixtures are derived from real Claude Code JSONL tool_result payloads and
// unit-test fixtures (store_test.go, director_pretooluse_e2e_test.go).
//
// Two supported formats:
//   Formatted: 'Your questions have been answered: "Q"="A", ...' (Claude's AUQ output)
//   Bare:      just the selected label, e.g. "A"  (tmux-pane / test fixtures)

const { test } = require('node:test')
const assert = require('node:assert/strict')

const { parseAUQAnswers } = require('../../../web_ui/dashboard/conversation/parse-auq-answers.js')

// ── Formatted-string fixtures (from real JSONL captures) ────────────────────

// Single-question single-select captured from JSONL.
const fmtSingleSelect =
  'Your questions have been answered: "Pick one"="A". You can now continue with these answers in mind.'

// Four-question mixed-type captured from JSONL.
const fmtMultiQuestion =
  'Your questions have been answered: ' +
  '"Which single option do you prefer?"="C", ' +
  '"Which of these can you select? (choose multiple)"="N, P", ' +
  '"Which of these apply to you? (choose multiple)"="R, Z", ' +
  '"Do you confirm your selections above?"="Yes". ' +
  'You can now continue with these answers in mind.'

// Custom / Other text captured from JSONL.
const fmtCustomText =
  'Your questions have been answered: ' +
  '"What is the detection method?"="Automatic", ' +
  '"What is the cadence?"="every 3 days for automated pipeline runs", ' +
  '"Where is data stored?"="Cloud", ' +
  '"What is the display position?"="Footer". ' +
  'You can now continue with these answers in mind.'

// ── Bare-label fixtures (from store_test.go / e2e fixtures / tmux-pane answers) ──

// Single-question single-select — just the label string.
const bareSingleLabel = 'A'

// Single-question multi-select — comma-separated (no space, and with space variants).
const bareMultiNoSpace = 'N,P'
const bareMultiWithSpace = 'N, P'

// Multi-question bare — newline-separated, one segment per question.
// Format: one line per question; multi-select lines are comma-separated.
const bareMultiQuestion = 'C\nN,P\nR,Z\nYes'

// ── Formatted-string tests ─────────────────────────────────────────────────

test('formatted: single-question single-select selects the matching option', () => {
  const questions = [
    {
      question: 'Pick one',
      header: 'Q',
      multiSelect: false,
      options: [{ label: 'A', description: 'Option A' }, { label: 'B' }, { label: 'C' }],
    },
  ]
  const result = parseAUQAnswers(questions, fmtSingleSelect)
  assert.equal(result.length, 1)
  assert.deepEqual(result[0].selectedOptions, ['A'])
  assert.equal(result[0].customText, '')
})

test('formatted: multi-select parses comma-separated labels from quoted value', () => {
  const questions = [
    {
      question: 'Which of these can you select? (choose multiple)',
      header: 'Multi-pick 1',
      multiSelect: true,
      options: [{ label: 'M' }, { label: 'N' }, { label: 'O' }, { label: 'P' }],
    },
  ]
  const result = parseAUQAnswers(questions, fmtMultiQuestion)
  assert.deepEqual(result[0].selectedOptions, ['N', 'P'])
  assert.equal(result[0].customText, '')
})

test('formatted: multi-select answer mixing a recognized option with custom text splits both', () => {
  const questions = [
    {
      question: 'Which of these apply to you? (choose multiple)',
      header: 'Multi-pick',
      multiSelect: true,
      options: [{ label: 'Q' }, { label: 'R' }, { label: 'S' }],
    },
  ]
  const result = parseAUQAnswers(questions,
    'Your questions have been answered: ' +
    '"Which of these apply to you? (choose multiple)"="R, needs approval from legal first". ' +
    'You can now continue with these answers in mind.')
  assert.deepEqual(result[0].selectedOptions, ['R'])
  assert.equal(result[0].customText, 'needs approval from legal first')
})

test('formatted: multi-question resolves each question independently', () => {
  const questions = [
    {
      question: 'Which single option do you prefer?',
      header: 'Radio pick',
      multiSelect: false,
      options: [{ label: 'A' }, { label: 'B' }, { label: 'C' }],
    },
    {
      question: 'Which of these can you select? (choose multiple)',
      header: 'Multi-pick 1',
      multiSelect: true,
      options: [{ label: 'M' }, { label: 'N' }, { label: 'O' }, { label: 'P' }],
    },
    {
      question: 'Which of these apply to you? (choose multiple)',
      header: 'Multi-pick 2',
      multiSelect: true,
      options: [{ label: 'Q' }, { label: 'R' }, { label: 'S' }],
    },
    {
      question: 'Do you confirm your selections above?',
      header: 'Confirm',
      multiSelect: false,
      options: [{ label: 'Yes' }, { label: 'No' }],
    },
  ]
  const result = parseAUQAnswers(questions, fmtMultiQuestion)
  assert.equal(result.length, 4)
  assert.deepEqual(result[0].selectedOptions, ['C'])
  assert.deepEqual(result[1].selectedOptions, ['N', 'P'])
  assert.deepEqual(result[2].selectedOptions, ['R'])  // Z is not a listed option
  assert.equal(result[2].customText, 'Z')
  assert.deepEqual(result[3].selectedOptions, ['Yes'])
})

test('formatted: custom/Other text goes to customText when answer matches no option', () => {
  const questions = [
    {
      question: 'What is the cadence?',
      header: 'Cadence',
      multiSelect: false,
      options: [{ label: 'Daily' }, { label: 'Weekly' }, { label: 'Monthly' }],
    },
  ]
  const result = parseAUQAnswers(questions, fmtCustomText)
  assert.deepEqual(result[0].selectedOptions, [])
  assert.equal(result[0].customText, 'every 3 days for automated pipeline runs')
})

// ── Bare-label tests (the regression cases caught by the reviewer) ─────────

test('bare: single-question single-select bare label resolves to selectedOptions', () => {
  // Repro from reviewer: parseAUQAnswers([...], 'A') must return [{selectedOptions:['A']}]
  const questions = [
    {
      question: 'Pick one',
      header: 'Q',
      multiSelect: false,
      options: [{ label: 'A', description: 'Option A' }, { label: 'B' }, { label: 'C' }],
    },
  ]
  const result = parseAUQAnswers(questions, bareSingleLabel)
  assert.equal(result.length, 1)
  assert.deepEqual(result[0].selectedOptions, ['A'])
  assert.equal(result[0].customText, '')
})

test('bare: single-question multi-select comma-separated (no space) parses correctly', () => {
  const questions = [
    {
      question: 'Pick several',
      header: 'Multi',
      multiSelect: true,
      options: [{ label: 'M' }, { label: 'N' }, { label: 'O' }, { label: 'P' }],
    },
  ]
  const result = parseAUQAnswers(questions, bareMultiNoSpace)
  assert.deepEqual(result[0].selectedOptions, ['N', 'P'])
  assert.equal(result[0].customText, '')
})

test('bare: single-question multi-select comma+space separated parses correctly', () => {
  const questions = [
    {
      question: 'Pick several',
      header: 'Multi',
      multiSelect: true,
      options: [{ label: 'M' }, { label: 'N' }, { label: 'O' }, { label: 'P' }],
    },
  ]
  const result = parseAUQAnswers(questions, bareMultiWithSpace)
  assert.deepEqual(result[0].selectedOptions, ['N', 'P'])
  assert.equal(result[0].customText, '')
})

test('bare: multi-question newline-separated maps each line to its question', () => {
  const questions = [
    {
      question: 'Which single option do you prefer?',
      multiSelect: false,
      options: [{ label: 'A' }, { label: 'B' }, { label: 'C' }],
    },
    {
      question: 'Which of these can you select? (choose multiple)',
      multiSelect: true,
      options: [{ label: 'M' }, { label: 'N' }, { label: 'O' }, { label: 'P' }],
    },
    {
      question: 'Which of these apply to you? (choose multiple)',
      multiSelect: true,
      options: [{ label: 'Q' }, { label: 'R' }, { label: 'S' }],
    },
    {
      question: 'Do you confirm your selections above?',
      multiSelect: false,
      options: [{ label: 'Yes' }, { label: 'No' }],
    },
  ]
  const result = parseAUQAnswers(questions, bareMultiQuestion)
  assert.deepEqual(result[0].selectedOptions, ['C'])
  assert.deepEqual(result[1].selectedOptions, ['N', 'P'])
  assert.deepEqual(result[2].selectedOptions, ['R'])  // Z not a listed option
  assert.equal(result[2].customText, 'Z')
  assert.deepEqual(result[3].selectedOptions, ['Yes'])
})

test('bare: unrecognized label becomes customText', () => {
  const questions = [
    {
      question: 'Any question',
      multiSelect: false,
      options: [{ label: 'Yes' }, { label: 'No' }],
    },
  ]
  const result = parseAUQAnswers(questions, 'free text answer')
  assert.deepEqual(result[0].selectedOptions, [])
  assert.equal(result[0].customText, 'free text answer')
})

// ── Edge-case / guard tests ────────────────────────────────────────────────

test('no-match on formatted content returns empty (caller falls back to one-liner)', () => {
  const questions = [
    {
      question: 'A question not present in content',
      header: 'X',
      multiSelect: false,
      options: [{ label: 'Yes' }, { label: 'No' }],
    },
  ]
  // Formatted content recognized by prefix -> formatted parser only (no bare fallback).
  // No "Q"="A" pair matches the question text -> returns empty, not the raw string as customText.
  const result = parseAUQAnswers(questions, fmtSingleSelect)
  assert.equal(result.length, 1)
  assert.deepEqual(result[0].selectedOptions, [])
  assert.equal(result[0].customText, '')
})

test('empty/null inputs return empty arrays without throwing', () => {
  assert.deepEqual(parseAUQAnswers([], 'anything'), [])
  assert.deepEqual(parseAUQAnswers(null, 'anything'), [])
  const q = [{ question: 'Q', multiSelect: false, options: [{ label: 'A' }] }]
  assert.deepEqual(parseAUQAnswers(q, ''), [{ selectedOptions: [], customText: '' }])
  assert.deepEqual(parseAUQAnswers(q, null), [{ selectedOptions: [], customText: '' }])
})

// ── Claude Code 2.1.217 regression: new marker + structured answers ────────
// 2.1.217 changed the prose prefix from "Your questions have been answered:"
// to "The user answered:" and this caused a false 422 selection-mismatch in
// the backend handler because both parsers hard-coded the old marker only.

const newMarkerContent =
  'The user answered: ' +
  '"Which target should be changed?"="Both binaries", ' +
  '"How should the SHA be captured?"="Use a new -X main.commit populated by the build script; native builds show unspecified". ' +
  'Read the answers carefully - they may request clarification, changes, or that you not proceed - and follow what they actually say.'

const q217 = [
  { question: 'Which target should be changed?', header: 'Scope', multiSelect: false, options: [{ label: 'First only' }, { label: 'Both binaries' }] },
  { question: 'How should the SHA be captured?', header: 'SHA source', multiSelect: false, options: [{ label: 'New ldflags var' }, { label: 'Parse VERSION string' }] },
]

test('2.1.217: new marker "The user answered:" is recognized', () => {
  const result = parseAUQAnswers(q217, newMarkerContent)
  assert.deepEqual(result[0].selectedOptions, ['Both binaries'])
  assert.equal(result[1].customText, 'Use a new -X main.commit populated by the build script; native builds show unspecified')
})

test('2.1.217: structured toolUseResult.answers is preferred and reconstructs both answers', () => {
  const toolUseResult = {
    answers: {
      'Which target should be changed?': 'Both binaries',
      'How should the SHA be captured?': 'Use a new -X main.commit populated by the build script; native builds show unspecified',
    },
  }
  const result = parseAUQAnswers(q217, newMarkerContent, toolUseResult)
  assert.deepEqual(result[0].selectedOptions, ['Both binaries'])
  assert.equal(result[0].customText, '')
  assert.deepEqual(result[1].selectedOptions, [])
  assert.equal(result[1].customText, 'Use a new -X main.commit populated by the build script; native builds show unspecified')
})

test('2.1.217: a present but empty structured answers object still takes the structured branch', () => {
  // {} is truthy in JS and must still be treated as "the structured map is
  // present" (empty because nothing was recorded), not fall back to prose.
  const toolUseResult = { answers: {} }
  const result = parseAUQAnswers(q217, newMarkerContent, toolUseResult)
  assert.deepEqual(result[0], { selectedOptions: [], customText: '' })
  assert.deepEqual(result[1], { selectedOptions: [], customText: '' })
})

test('2.1.217: structured answers resolve even when resultContent is empty or missing (round 3 regression)', () => {
  // Reproduction from review round 3: a structured-only tool result (no
  // usable prose, e.g. a synthetic row that never got prose text) must
  // still reconstruct the answer instead of short-circuiting on the
  // resultContent presence check, which used to run before the structured
  // branch.
  const questions = [
    { question: 'Which target?', multiSelect: false, options: [{ label: 'One' }, { label: 'Both' }] },
  ]
  const toolUseResult = { answers: { 'Which target?': 'Both' } }

  const resultEmptyString = parseAUQAnswers(questions, '', toolUseResult)
  assert.deepEqual(resultEmptyString[0].selectedOptions, ['Both'])
  assert.equal(resultEmptyString[0].customText, '')

  const resultNull = parseAUQAnswers(questions, null, toolUseResult)
  assert.deepEqual(resultNull[0].selectedOptions, ['Both'])
  assert.equal(resultNull[0].customText, '')

  const resultUndefined = parseAUQAnswers(questions, undefined, toolUseResult)
  assert.deepEqual(resultUndefined[0].selectedOptions, ['Both'])
  assert.equal(resultUndefined[0].customText, '')
})

test('unknown prose format with multiple questions returns empty rather than guessing', () => {
  const questions = [
    { question: 'Which target should be changed?', multiSelect: false, options: [{ label: 'First only' }, { label: 'Both binaries' }] },
    { question: 'How should the SHA be captured?', multiSelect: false, options: [{ label: 'New ldflags var' }, { label: 'Parse VERSION string' }] },
  ]
  const result = parseAUQAnswers(questions, "I'll go with the second option and capture the SHA a different way.")
  assert.deepEqual(result[0], { selectedOptions: [], customText: '' })
  assert.deepEqual(result[1], { selectedOptions: [], customText: '' })
})

// ── "n to add notes" affordance: answers[question] == "(notes only)" plus
// toolUseResult.annotations[question].notes (bd orcha-dkk3s2) ──────────────
// Reproduction from docs/internal/AskUserQuestionsScenarios.md "Preview
// Notes-Only Answer": Claude Code records the sentinel string "(notes only)"
// in answers and the actual user text separately in annotations.notes.

const notesQuestion = 'Which approach would you prefer for API error handling?'
const notesQuestions = [
  { question: notesQuestion, multiSelect: false, options: [{ label: 'Fail fast' }, { label: 'Fail soft' }] },
]

test('notes-only: sentinel resolves to no selection and customText from annotations.notes', () => {
  const toolUseResult = {
    answers: { [notesQuestion]: '(notes only)' },
    annotations: { [notesQuestion]: { notes: 'Prefer explicit error surfaces.' } },
  }
  const result = parseAUQAnswers(notesQuestions, '', toolUseResult)
  assert.deepEqual(result[0].selectedOptions, [])
  assert.equal(result[0].customText, 'Prefer explicit error surfaces.')
})

test('notes-only: sentinel with no matching annotation resolves to an empty answer, not the literal sentinel', () => {
  const toolUseResult = {
    answers: { [notesQuestion]: '(notes only)' },
  }
  const result = parseAUQAnswers(notesQuestions, '', toolUseResult)
  assert.deepEqual(result[0].selectedOptions, [])
  assert.equal(result[0].customText, '')
  assert.notEqual(result[0].customText, '(notes only)')
})

test('notes-only: a selected option plus annotations.notes preserves both', () => {
  const toolUseResult = {
    answers: { [notesQuestion]: 'Fail fast' },
    annotations: { [notesQuestion]: { notes: 'also please log a warning' } },
  }
  const result = parseAUQAnswers(notesQuestions, '', toolUseResult)
  assert.deepEqual(result[0].selectedOptions, ['Fail fast'])
  assert.equal(result[0].customText, 'also please log a warning')
})

test('notes-only: ordinary structured answers with no annotations at all are unaffected', () => {
  const toolUseResult = { answers: { [notesQuestion]: 'Fail fast' } }
  const result = parseAUQAnswers(notesQuestions, '', toolUseResult)
  assert.deepEqual(result[0].selectedOptions, ['Fail fast'])
  assert.equal(result[0].customText, '')
})
