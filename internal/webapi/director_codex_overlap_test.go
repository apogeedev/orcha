package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/tmux"
)

// codexOverlapFixture spawns Codex directors through the real runtime, with
// tmux faked and the test playing the Codex process that writes rollouts.
type codexOverlapFixture struct {
	t          *testing.T
	store      *directorsess.Store
	convRoot   string
	conv       *conversation.Store
	projectDir string
	dayDir     string
	windows    []string
	command    string
}

// Uses t.Setenv("HOME"), so tests built on it cannot run in parallel.
func newCodexOverlapFixture(t *testing.T) *codexOverlapFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := &codexOverlapFixture{
		t: t, store: openDirectorTestStore(t), convRoot: t.TempDir(), projectDir: t.TempDir(),
		dayDir: filepath.Join(home, ".codex", "sessions", time.Now().UTC().Format("2006/01/02")),
	}
	if err := os.MkdirAll(f.dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.openConv()
	t.Cleanup(func() { _ = f.conv.Close() })
	return f
}

func (f *codexOverlapFixture) openConv() {
	f.t.Helper()
	conv, err := conversation.Open(f.convRoot)
	if err != nil {
		f.t.Fatal(err)
	}
	f.conv = conv
}

// spawn starts a Codex director and returns its session ID and the kickoff
// text Codex was launched with.
func (f *codexOverlapFixture) spawn(prompt string) (id, kickoff string) {
	f.t.Helper()
	ctx := context.Background()
	runner := func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "new-window":
			f.command = args[len(args)-1]
			f.windows = append(f.windows, fmt.Sprintf("@%d", len(f.windows)+1))
			return []byte(f.windows[len(f.windows)-1]), nil
		case "display-message":
			return []byte("codex"), nil
		case "capture-pane":
			return []byte("│ >_ OpenAI Codex (v1.0.0) │\n› Ask Codex to do anything\n  ? for shortcuts"), nil
		}
		return nil, nil
	}
	client := tmux.New(tmux.WithRunner(runner), tmux.WithConversationCapture(f.convRoot, f.conv, nil))
	rt := directorsess.NewRuntime(f.store, client, defaultTestRegistry(f.t), "test", f.projectDir, "", f.conv)
	sess, err := f.store.Create(ctx, "codex", false, "test", "")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := rt.Spawn(ctx, sess, prompt, false); err != nil {
		f.t.Fatal(err)
	}
	// Let the shell undo the quoting: the kickoff is the last argument.
	out, err := exec.Command("sh", "-c", "for a in "+f.command+"; do :; done; printf %s \"$a\"").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return sess.ID, string(out)
}

func (f *codexOverlapFixture) appendEvents(name string, events ...map[string]any) {
	f.t.Helper()
	file, err := os.OpenFile(f.rollout(name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	for _, event := range events {
		event["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
		if err := json.NewEncoder(file).Encode(event); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *codexOverlapFixture) rollout(name string) string {
	return filepath.Join(f.dayDir, "rollout-"+name+".jsonl")
}

func (f *codexOverlapFixture) startRollout(name, kickoff, answer string) {
	f.t.Helper()
	f.appendEvents(name,
		map[string]any{"type": "session_meta", "payload": map[string]any{"cwd": f.projectDir, "timestamp": time.Now().UTC().Format(time.RFC3339Nano)}},
		rolloutMessage("user", "input_text", "# AGENTS.md instructions"),
		rolloutMessage("user", "input_text", kickoff),
		rolloutMessage("assistant", "output_text", answer),
	)
}

func rolloutMessage(role, kind, text string) map[string]any {
	return map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "message", "role": role, "content": []map[string]any{{"type": kind, "text": text}},
	}}
}

// ingest runs one ingest pass, newest capture first.
func (f *codexOverlapFixture) ingest() {
	f.t.Helper()
	ctx := context.Background()
	captures, err := f.conv.ListCaptures(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	slices.Reverse(captures)
	for _, capture := range captures {
		if err := conversation.DrainOne(ctx, f.conv, capture); err != nil {
			f.t.Fatal(err)
		}
	}
}

// messages returns the messages API body and the assistant texts in it.
func (f *codexOverlapFixture) messages(id string) (body string, answers []string) {
	f.t.Helper()
	mux := buildDirectorMuxWithConv(defaultTestRegistry(f.t), f.store, f.conv, newStubRuntime(f.store))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+id+"/messages", nil))
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET messages = %d: %s", rec.Code, rec.Body)
	}
	for _, answer := range []string{"first answer", "first follow-up", "second answer"} {
		if strings.Contains(rec.Body.String(), answer) {
			answers = append(answers, answer)
		}
	}
	return rec.Body.String(), answers
}

func TestOverlappingCodexDirectorsKeepTheirOwnTranscripts(t *testing.T) {
	for _, lastModified := range []string{"first", "second"} {
		t.Run(lastModified+" rollout modified last", func(t *testing.T) {
			f := newCodexOverlapFixture(t)
			const prompt = "plan the release"

			first, firstKickoff := f.spawn(prompt)
			f.startRollout("first", firstKickoff, "first answer")
			second, secondKickoff := f.spawn(prompt)
			// The first session is still writing after the second launched.
			f.appendEvents("first", rolloutMessage("assistant", "output_text", "first follow-up"))

			f.ingest()
			if _, got := f.messages(second); len(got) != 0 {
				t.Errorf("second session shows %q before its rollout exists", got)
			}

			// The unresolved capture survives a daemon restart.
			if err := f.conv.Close(); err != nil {
				t.Fatal(err)
			}
			f.openConv()

			f.startRollout("second", secondKickoff, "second answer")
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(f.rollout(lastModified), later, later); err != nil {
				t.Fatal(err)
			}
			f.ingest()

			for i, want := range []struct {
				id, rollout string
				answers     []string
			}{
				{first, "first", []string{"first answer", "first follow-up"}},
				{second, "second", []string{"second answer"}},
			} {
				body, got := f.messages(want.id)
				if !slices.Equal(got, want.answers) {
					t.Errorf("%s session shows %q, want %q", want.rollout, got, want.answers)
				}
				if !strings.Contains(body, prompt) || strings.Contains(body, "orcha:d-") {
					t.Errorf("%s session must show its prompt without the marker: %s", want.rollout, body)
				}
				capture, err := f.conv.GetCapture(context.Background(), f.windows[i])
				if err != nil {
					t.Fatal(err)
				}
				if capture.LogfilePath != f.rollout(want.rollout) {
					t.Errorf("%s session is bound to %q", want.rollout, capture.LogfilePath)
				}
			}
		})
	}
}
