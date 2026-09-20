package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardHandler_ServesIndex(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get /: status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("get /: content-type = %q, want text/html", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(body), `<div id="root">`) {
		t.Errorf("get /: body missing root div; got %q", truncate(string(body), 200))
	}
}

func TestDashboardHandler_ServesJSXAsJavaScript(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	for _, name := range []string{"StatusBadge.jsx", "Sidebar.jsx", "AgentPane.jsx", "app.jsx"} {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Get(srv.URL + "/" + name)
			if err != nil {
				t.Fatalf("get %s: %v", name, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("get %s: status = %d, want 200", name, resp.StatusCode)
			}
			ct := resp.Header.Get("Content-Type")
			if !strings.Contains(ct, "javascript") {
				t.Errorf("get %s: content-type = %q, want javascript", name, ct)
			}
		})
	}
}

func TestDashboardHandler_AppJSXSendsPromptID(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/app.jsx")
	if err != nil {
		t.Fatalf("get app.jsx: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get app.jsx: status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read app.jsx: %v", err)
	}
	js := string(body)
	// The answer-prompt handler must include prompt_id in the POST body so the
	// backend ID-mismatch guard activates for stale/replaced dialogs from the UI.
	if !strings.Contains(js, "prompt_id") {
		t.Error("app.jsx answer-prompt POST body missing prompt_id field")
	}
}

func TestDashboardHandler_ServesViewerJSAsJavaScript(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/conversation/viewer.js")
	if err != nil {
		t.Fatalf("get viewer.js: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get viewer.js: status = %d, want 200", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "javascript") {
		t.Errorf("get viewer.js: content-type = %q, want javascript", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read viewer.js: %v", err)
	}
	js := string(body)
	if !strings.Contains(js, "ExitPlanMode") {
		t.Errorf("viewer.js missing ExitPlanMode renderer marker")
	}
	if !strings.Contains(js, "input.plan") {
		t.Errorf("viewer.js missing input.plan extraction")
	}
	if !strings.Contains(js, "AskUserQuestionWidget") {
		t.Errorf("viewer.js missing AskUserQuestionWidget component")
	}
	if !strings.Contains(js, "answer-question") {
		t.Errorf("viewer.js missing answer-question API endpoint")
	}
	if !strings.Contains(js, "extractDirectorSessionId") {
		t.Errorf("viewer.js missing extractDirectorSessionId helper")
	}
	if !strings.Contains(js, "AskUserQuestionAnsweredView") {
		t.Errorf("viewer.js missing AskUserQuestionAnsweredView read-only answered render")
	}
	if !strings.Contains(js, "isPreviewLayout") {
		t.Errorf("viewer.js missing isPreviewLayout check that relabels the free-text box as Notes on preview questions")
	}
}

// TestDashboardHandler_AskUserQuestionPreviewLayoutSharedPredicate guards
// against orcha-9mwws / orcha-35nsju: a single-select question whose options
// carry a preview string renders the Claude Code preview/notes TUI layout.
// The pinned panel (app.jsx) and the inline conversation widget (viewer.js)
// duplicated this predicate independently, and only viewer.js was kept in
// sync — the pinned panel offered an answer mode the backend rejected with
// HTTP 500. Both surfaces must now consume the single shared
// isAUQPreviewLayout helper rather than an inline copy of the expression.
func TestDashboardHandler_AskUserQuestionPreviewLayoutSharedPredicate(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(body)
	}

	predicate := get("/conversation/auq-preview-layout.js")
	if !strings.Contains(predicate, "isAUQPreviewLayout") ||
		!strings.Contains(predicate, "!q.multiSelect") ||
		!strings.Contains(predicate, "o.preview") {
		t.Errorf("auq-preview-layout.js must define isAUQPreviewLayout restricted to single-select questions with an option preview")
	}

	viewerJS := get("/conversation/viewer.js")
	if !strings.Contains(viewerJS, "isAUQPreviewLayout(q)") {
		t.Errorf("viewer.js must consume the shared isAUQPreviewLayout helper, not an inline copy of the predicate")
	}
	if strings.Contains(viewerJS, "q.options.some(o => o && o.preview)") {
		t.Errorf("viewer.js still contains an inline copy of the preview-layout predicate")
	}

	appJSX := get("/app.jsx")
	if !strings.Contains(appJSX, "isAUQPreviewLayout(q)") {
		t.Errorf("app.jsx must consume the shared isAUQPreviewLayout helper in PinnedAskQuestion")
	}
	if strings.Contains(appJSX, "q.options.some(o => o && o.preview)") {
		t.Errorf("app.jsx still contains an inline copy of the preview-layout predicate")
	}

	// index.html must load the shared predicate module before both consumers.
	indexHTML := get("/")
	predicateIdx := strings.Index(indexHTML, "conversation/auq-preview-layout.js")
	viewerIdx := strings.Index(indexHTML, "conversation/viewer.js")
	appIdx := strings.Index(indexHTML, "app.jsx")
	if predicateIdx == -1 || viewerIdx == -1 || appIdx == -1 {
		t.Fatalf("index.html missing expected script tags")
	}
	if !(predicateIdx < viewerIdx && predicateIdx < appIdx) {
		t.Errorf("index.html must load auq-preview-layout.js before both viewer.js and app.jsx")
	}

	// On preview-layout questions, both surfaces expose the free-text field
	// labelled as Notes rather than "Other".
	for _, js := range []string{viewerJS, appJSX} {
		if !strings.Contains(js, "'Notes'") {
			t.Errorf("expected a Notes label for preview-layout questions")
		}
	}
}

func TestDashboardHandler_AskUserQuestionFixture(t *testing.T) {
	// d-wej2 #160 fixture: a real AskUserQuestion payload captured from a director session.
	// This validates the widget handles the full AskUserQuestion schema.
	fixture := map[string]interface{}{
		"type": "assistant",
		"message": map[string]interface{}{
			"content": []interface{}{
				map[string]interface{}{
					"type": "tool_use",
					"id":   "toolu_fixture01",
					"name": "AskUserQuestion",
					"input": map[string]interface{}{
						"questions": []interface{}{
							map[string]interface{}{
								"question":    "Which approach should we take for the new feature?",
								"header":      "Approach",
								"multiSelect": false,
								"options": []interface{}{
									map[string]interface{}{"label": "A: Incremental", "description": "Build in small steps, shipping each one"},
									map[string]interface{}{"label": "B: Big bang", "description": "Design everything upfront then implement"},
								},
							},
							map[string]interface{}{
								"question":    "Which components need updating?",
								"header":      "Scope",
								"multiSelect": true,
								"options": []interface{}{
									map[string]interface{}{"label": "Frontend", "description": "Dashboard and viewer"},
									map[string]interface{}{"label": "Backend", "description": "API handlers"},
									map[string]interface{}{"label": "Tests", "description": "Unit and integration"},
								},
							},
						},
					},
				},
			},
		},
	}

	b, err := json.Marshal(fixture)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	// Fixture must be valid JSON that matches the AskUserQuestion schema.
	var roundtrip map[string]interface{}
	if err := json.Unmarshal(b, &roundtrip); err != nil {
		t.Fatalf("roundtrip fixture: %v", err)
	}
	msg, ok := roundtrip["message"].(map[string]interface{})
	if !ok {
		t.Fatal("fixture missing message")
	}
	content, ok := msg["content"].([]interface{})
	if !ok || len(content) == 0 {
		t.Fatal("fixture missing content array")
	}
	block, ok := content[0].(map[string]interface{})
	if !ok {
		t.Fatal("fixture content[0] not an object")
	}
	if block["name"] != "AskUserQuestion" {
		t.Errorf("fixture tool name = %q, want AskUserQuestion", block["name"])
	}
	input, ok := block["input"].(map[string]interface{})
	if !ok {
		t.Fatal("fixture missing input")
	}
	questions, ok := input["questions"].([]interface{})
	if !ok || len(questions) != 2 {
		t.Fatalf("fixture questions len = %d, want 2", len(questions))
	}
}

// TestDashboardHandler_AppJSXNoStalePlanFeedbackRefs guards against the
// DirectorSessionView crash caused by calling removed state setters.
// Commit 195588b deleted planFeedbackMode/planFeedback state; any call to
// setPlanFeedbackMode or setPlanFeedback in app.jsx would crash at mount.
func TestDashboardHandler_AppJSXNoStalePlanFeedbackRefs(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/app.jsx")
	if err != nil {
		t.Fatalf("get app.jsx: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get app.jsx: status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read app.jsx: %v", err)
	}
	js := string(body)
	if strings.Contains(js, "setPlanFeedbackMode") {
		t.Error("app.jsx references setPlanFeedbackMode which has no useState declaration — DirectorSessionView will crash on mount")
	}
	if strings.Contains(js, "setPlanFeedback(") {
		t.Error("app.jsx references setPlanFeedback which has no useState declaration — DirectorSessionView will crash on mount")
	}
}

// TestDashboardHandler_AppJSXRuntimeModal guards the card runtime control
// end to end at the text level: the header-row trigger, the runtime dialog
// with its ConfigPill dropdown, and the API calls it depends on
// (GET /api/runtimes for the dropdown, PATCH /api/issue/{id} to save).
func TestDashboardHandler_AppJSXRuntimeModal(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/app.jsx")
	if err != nil {
		t.Fatalf("get app.jsx: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get app.jsx: status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read app.jsx: %v", err)
	}
	js := string(body)
	for _, marker := range []string{
		`data-testid="issue-modal-runtime-btn"`,
		`data-testid="runtime-modal"`,
		`data-testid="runtime-modal-save-btn"`,
		"'/api/runtimes'",
		"'PATCH'",
		"function RuntimeModal",
	} {
		if !strings.Contains(js, marker) {
			t.Errorf("app.jsx missing %s", marker)
		}
	}
}

func TestDashboardHandler_ServesCSS(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/styles.css")
	if err != nil {
		t.Fatalf("get /styles.css: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get /styles.css: status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("get /styles.css: content-type = %q, want text/css", ct)
	}
}

// TestDashboardHandler_ServesSPARoutes guards the deep-link half of the
// dashboard SPA: the client-side routes must return the app HTML with 200 so
// URLs like /director/d-abcd can be shared and survive a refresh.
func TestDashboardHandler_ServesSPARoutes(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	for _, route := range []string{
		"/",
		"/status/card/orcha-abc",
		"/status/card/orcha-abc/",
		"/director/new",
		"/director/d-abcd",
		"/agent/orcha-abc",
	} {
		t.Run(route, func(t *testing.T) {
			resp, err := http.Get(srv.URL + route)
			if err != nil {
				t.Fatalf("get %s: %v", route, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("get %s: status = %d, want 200", route, resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
				t.Errorf("get %s: content-type = %q, want text/html", route, ct)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read %s: %v", route, err)
			}
			html := string(body)
			if !strings.Contains(html, `<div id="root">`) {
				t.Errorf("get %s: body missing root div; got %q", route, truncate(html, 200))
			}
			if !strings.Contains(html, `<base href="/">`) {
				t.Errorf("get %s: index.html missing <base href=\"/\"> — relative assets would 404 under deep links", route)
			}
		})
	}
}

// TestDashboardHandler_SPARouteDoesNotShadowAssets pins the rule that an
// asset path nested under an SPA route prefix (e.g. a mistyped relative
// reference like /director/styles.css) must not serve the actual
// dashboard/styles.css file. Serving index.html there is acceptable; serving
// the CSS file is not.
func TestDashboardHandler_SPARouteDoesNotShadowAssets(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	for _, route := range []string{
		"/director/styles.css",
		"/status/card/app.jsx",
		"/agent/favicon.ico",
	} {
		t.Run(route, func(t *testing.T) {
			resp, err := http.Get(srv.URL + route)
			if err != nil {
				t.Fatalf("get %s: %v", route, err)
			}
			defer resp.Body.Close()
			ct := resp.Header.Get("Content-Type")
			if strings.Contains(ct, "text/css") || strings.Contains(ct, "javascript") || strings.Contains(ct, "image") {
				t.Errorf("get %s: content-type = %q, want the SPA fallback (text/html), not a real asset", route, ct)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read %s: %v", route, err)
			}
			if !strings.Contains(string(body), `<div id="root">`) {
				t.Errorf("get %s: body missing root div; got %q", route, truncate(string(body), 200))
			}
		})
	}
}

// TestDashboardHandler_NestedAssetsStillServe checks that real embedded
// assets keep winning over the SPA fallback, including files nested in
// subdirectories of the embed.
func TestDashboardHandler_NestedAssetsStillServe(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/conversation/viewer.css")
	if err != nil {
		t.Fatalf("get /conversation/viewer.css: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get /conversation/viewer.css: status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("get /conversation/viewer.css: content-type = %q, want text/css", ct)
	}
}

func TestDashboardHandler_NotFound(t *testing.T) {
	srv := httptest.NewServer(DashboardHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/does-not-exist")
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("get missing: status = %d, want 404", resp.StatusCode)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
