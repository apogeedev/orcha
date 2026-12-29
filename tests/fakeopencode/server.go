package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// permissionDialogCount is how many dialogs `permission` mode presents. Three
// lets a caller exercise every option key, and therefore every arrow-key
// navigation distance, in a single run.
const permissionDialogCount = 3

// startingReplies is how many readiness probes are answered with 503, as
// OpenCode does while it starts.
const startingReplies = 2

// server is one `opencode serve` process. It has a private transport to the TUI
// under /fake, which orcha must not use: the real one is not part of the contract.
type server struct {
	db       *sql.DB
	cwd      string
	mode     string
	password string

	mu       sync.Mutex
	starting int
	attached string // session whose TUI has painted its composer
	prompted bool
	screen   screen
	answers  chan string
}

// screen is what the TUI has to show.
type screen struct {
	Lines []string `json:"lines"`
	// Dialog is the number of the open permission request, or 0.
	Dialog int  `json:"dialog"`
	Exit   bool `json:"exit"`
}

type modelRef struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

func (m *modelRef) valid() bool { return m != nil && m.ProviderID != "" && m.ID != "" }

func serve(argv []string) error {
	// The agent's shell commands inherit this environment.
	for _, name := range []string{"OPENCODE_PASSWORD", "OPENCODE_SERVER_PASSWORD"} {
		if _, ok := os.LookupEnv(name); ok {
			return refuseLaunch("the server environment contains %s", name)
		}
	}
	mode := os.Getenv("ORCHA_FAKE_OPENCODE_MODE")
	switch mode {
	case "ready", "permission", "pane-only", "premature-stop":
	default:
		return fmt.Errorf("fake opencode: unknown ORCHA_FAKE_OPENCODE_MODE %q", mode)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s := &server{
		db: db, cwd: cwd, mode: mode, password: randomHex(),
		starting: startingReplies, answers: make(chan string),
	}
	appendRecord("invocations.jsonl", map[string]any{"pid": os.Getpid(), "argv": argv})
	fmt.Printf("server listening on http://%s\nserver password %s\n", listener.Addr(), s.password)
	return http.Serve(listener, s)
}

// apiError is a refused request.
type apiError struct {
	code    int
	message string
}

func (e *apiError) Error() string { return e.message }

func refuse(code int, format string, args ...any) error {
	return &apiError{code, fmt.Sprintf(format, args...)}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, err := s.handle(r)
	if err != nil {
		code := http.StatusInternalServerError
		var refused *apiError
		if errors.As(err, &refused) {
			code = refused.code
		}
		if code != http.StatusServiceUnavailable {
			appendRecord("rejected.jsonl", map[string]any{
				"method": r.Method, "path": r.URL.Path, "status": code, "error": err.Error(),
			})
		}
		http.Error(w, err.Error(), code)
		return
	}
	if data == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

// handle returns the response body, or nil for an empty response.
func (s *server) handle(r *http.Request) (any, error) {
	if user, password, ok := r.BasicAuth(); !ok || user != "opencode" || password != s.password {
		return nil, refuse(http.StatusUnauthorized, "authentication required")
	}
	if r.URL.RawQuery != "" {
		return nil, refuse(http.StatusBadRequest, "unexpected query %q", r.URL.RawQuery)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	route := r.Method + " " + r.URL.Path
	if route == "GET /api/info" {
		if s.starting > 0 {
			s.starting--
			return nil, refuse(http.StatusServiceUnavailable, "starting")
		}
		return map[string]any{"version": version, "pid": os.Getpid()}, nil
	}
	if s.starting > 0 {
		return nil, refuse(http.StatusConflict, "%s sent before the server was ready", route)
	}
	if route == "POST /api/session" {
		return s.createSession(r)
	}

	for prefix, actions := range map[string]map[string]func(*http.Request, string) (any, error){
		"/api/session/":  {"POST model": s.setModel, "POST prompt": s.prompt},
		"/fake/session/": {"POST composer": s.composer, "GET screen": s.getScreen, "POST answer": s.answer},
	} {
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		id, action, _ := strings.Cut(rest, "/")
		handler := actions[r.Method+" "+action]
		if !ok || handler == nil {
			continue
		}
		exists, err := sessionExists(s.db, id)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, refuse(http.StatusNotFound, "session not found: %q", id)
		}
		return handler(r, id)
	}
	// OpenCode 2.x answers the 1.x endpoints this way too.
	return nil, refuse(http.StatusMethodNotAllowed, "unknown endpoint %s", route)
}

// decodeBody reads a JSON body and refuses fields that are not in the contract.
func decodeBody(r *http.Request, body any) error {
	if r.Header.Get("Content-Type") != "application/json" {
		return refuse(http.StatusBadRequest, "content type %q is not JSON", r.Header.Get("Content-Type"))
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(body); err != nil {
		return refuse(http.StatusBadRequest, "invalid body: %v", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return refuse(http.StatusBadRequest, "data after the body")
	}
	return nil
}

func (s *server) createSession(r *http.Request) (any, error) {
	var body struct {
		Title    string `json:"title"`
		Location struct {
			Directory string `json:"directory"`
		} `json:"location"`
		Model *modelRef `json:"model"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	switch {
	case strings.TrimSpace(body.Title) == "":
		return nil, refuse(http.StatusBadRequest, "title (the correlation ID) is empty")
	case body.Location.Directory != s.cwd:
		return nil, refuse(http.StatusBadRequest, "directory %q is not the launch directory %q", body.Location.Directory, s.cwd)
	case body.Model != nil && !body.Model.valid():
		return nil, refuse(http.StatusBadRequest, "incomplete model")
	}
	id, err := insertSession(s.db, body.Title, s.cwd, body.Model)
	if err != nil {
		return nil, err
	}
	appendRecord("sessions.jsonl", map[string]any{"id": id, "title": body.Title, "model": body.Model})
	return map[string]any{"data": map[string]any{
		"id": id, "title": body.Title, "location": body.Location, "model": body.Model,
	}}, nil
}

func (s *server) setModel(r *http.Request, id string) (any, error) {
	var body struct {
		Model *modelRef `json:"model"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	if !body.Model.valid() {
		return nil, refuse(http.StatusBadRequest, "incomplete model")
	}
	if err := updateSessionModel(s.db, id, body.Model); err != nil {
		return nil, err
	}
	appendRecord("models.jsonl", map[string]any{"session": id, "model": body.Model})
	return nil, nil
}

func (s *server) prompt(r *http.Request, id string) (any, error) {
	var body struct {
		Text string `json:"text"`
	}
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	switch {
	case strings.TrimSpace(body.Text) == "":
		return nil, refuse(http.StatusBadRequest, "text is empty")
	case s.attached != id:
		// OpenCode accepts this, but then nothing approves the permission
		// requests of the turn. The worker must wait for the composer.
		return nil, refuse(http.StatusConflict, "prompt sent before the TUI's composer was ready")
	case s.prompted:
		return nil, refuse(http.StatusConflict, "kickoff submitted twice")
	}
	first, err := isFirstPrompt(s.db, id)
	if err != nil {
		return nil, err
	}
	s.prompted = true
	appendRecord("prompts.jsonl", map[string]any{"session": id, "text": body.Text})
	if s.mode == "pane-only" {
		// Deliberately no database write: the prompt exists only on screen.
		s.screen.Lines = append(strings.Split(body.Text, "\n"),
			"(fake opencode: pane-only mode, no database turn recorded)")
	} else {
		if err := insertUserMessage(s.db, id, body.Text); err != nil {
			return nil, err
		}
		s.screen.Lines = strings.Split(body.Text, "\n")
		go s.runTurn(id, first)
	}
	return map[string]any{"data": map[string]any{
		"id": "msg_" + randomHex(), "sessionID": id, "type": "user",
		"payload": map[string]string{"text": body.Text}, "delivery": "steer",
	}}, nil
}

// runTurn is the assistant's side of the session.
func (s *server) runTurn(id string, first bool) {
	step := func(text, finish string) {
		if err := insertAssistantMessage(s.db, id, text, finish); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(3)
		}
		s.update(func(screen *screen) { screen.Lines = append(screen.Lines, "", text) })
	}

	if s.mode == "premature-stop" && first {
		// A normal completion that describes a next action without ever
		// issuing its tool call.
		step("Next I will make the change.", "stop")
		// Stands in for the turn's duration: exiting at once would race the
		// dispatcher's own bootstrap, which is not the path under test.
		time.Sleep(3 * time.Second)
		s.update(func(screen *screen) { screen.Exit = true })
		return
	}

	text := os.Getenv("ORCHA_FAKE_OPENCODE_MARKER")
	if text == "" {
		text = "Done."
	}
	if s.mode != "permission" {
		step(text, "stop")
		return
	}
	step(text, "tool-calls")
	for i := 1; i <= permissionDialogCount; i++ {
		s.update(func(screen *screen) { screen.Dialog = i })
		key := <-s.answers
		appendRecord("answers.jsonl", map[string]any{"dialog": i, "key": key})
		finish := "tool-calls"
		if i == permissionDialogCount {
			finish = "stop"
		}
		step("PERMISSION ANSWERED: "+key, finish)
		time.Sleep(500 * time.Millisecond)
	}
}

func (s *server) update(change func(*screen)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.screen)
}

// composer is the TUI reporting that it is about to paint its composer.
func (s *server) composer(_ *http.Request, id string) (any, error) {
	s.attached = id
	return nil, nil
}

func (s *server) getScreen(*http.Request, string) (any, error) { return s.screen, nil }

type permissionAnswer struct {
	Dialog int    `json:"dialog"`
	Key    string `json:"key"`
}

func (s *server) answer(r *http.Request, _ string) (any, error) {
	var body permissionAnswer
	if err := decodeBody(r, &body); err != nil {
		return nil, err
	}
	if s.screen.Dialog == 0 || body.Dialog != s.screen.Dialog {
		return nil, refuse(http.StatusConflict, "permission request %d is not open", body.Dialog)
	}
	s.screen.Dialog = 0
	s.answers <- body.Key // runTurn waits for it without holding the lock
	return nil, nil
}
