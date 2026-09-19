// isAUQPreviewLayout — Claude Code renders a preview/notes layout (side-by-side
// preview box, no "Type something" free-text row) for single-select questions
// whose options carry a preview string. The pinned panel and inline widget
// must agree on this predicate: offering an answer mode one side doesn't
// recognize produces a false "user wants to clarify" rejection from the
// verifier (see orcha-35nsju).
//
// This file is plain JS (no JSX) so it can be required from Node in unit tests.
// It is included as a regular <script> in the dashboard HTML before viewer.js
// and app.jsx, making isAUQPreviewLayout available globally for the
// Babel-transpiled JSX components.

function isAUQPreviewLayout(q) {
  return !q.multiSelect && Array.isArray(q.options) && q.options.some(function(o) { return o && o.preview })
}

if (typeof module !== 'undefined' && module.exports) module.exports = { isAUQPreviewLayout }
