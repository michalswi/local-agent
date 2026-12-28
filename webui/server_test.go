package webui

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"local-agent/config"
	"local-agent/llm"
	"local-agent/session"
	"local-agent/types"
)

func newTestServer(ollamaURL string, names ...string) (*Server, *session.State) {
	cfg := config.DefaultConfig()
	cfg.LLM.Endpoint = ollamaURL
	scan := &types.ScanResult{TotalFiles: len(names)}
	for _, name := range names {
		scan.Files = append(scan.Files, types.FileInfo{
			RelPath:    name,
			Category:   types.CategorySmall,
			Content:    strings.Repeat("x", 100),
			IsReadable: true,
		})
	}
	client := llm.NewOllamaClient(ollamaURL, "test", 10, "", false, false)
	state := session.New(cfg, client, ".", scan, "", "welcome")
	return NewServer(state, cfg), state
}

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "http://localhost:5050"+path, strings.NewReader(body)))
	return rec
}

func TestLocalOnly(t *testing.T) {
	s, _ := newTestServer("http://localhost:1")
	handler := s.handler()

	tests := []struct {
		host, origin string
		want         int
	}{
		{"localhost:5050", "", http.StatusOK},
		{"127.0.0.1:5050", "http://127.0.0.1:5050", http.StatusOK},
		{"[::1]:5050", "http://[::1]:5050", http.StatusOK},
		{"localhost:8080", "http://localhost:8080", http.StatusOK}, // port forwarding
		{"attacker.example:5050", "", http.StatusForbidden},        // DNS rebinding
		{"192.168.1.10:5050", "", http.StatusForbidden},
		{"localhost:5050", "https://attacker.example", http.StatusForbidden},
		{"localhost:5050", "http://localhost:3000", http.StatusForbidden},
		{"localhost:5050", "null", http.StatusForbidden},
	}
	for _, tt := range tests {
		req := httptest.NewRequest("GET", "/api/status", nil)
		req.Host = tt.host
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tt.want {
			t.Errorf("host %q origin %q: got %d, want %d", tt.host, tt.origin, rec.Code, tt.want)
		}
	}
}

func TestThinkingToggle(t *testing.T) {
	s, state := newTestServer("http://localhost:1")
	handler := s.handler()

	if rec := post(handler, "/api/thinking", `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("missing value: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
	for _, enabled := range []bool{false, true} {
		post(handler, "/api/thinking", fmt.Sprintf(`{"enabled":%t}`, enabled))
		post(handler, "/api/chat", `{"message":"model gemma4:e2b"}`) // must keep the setting
		if state.ThinkingEnabled() != enabled || state.Client().Thinking() != enabled {
			t.Errorf("enabled=%t: setting %t, client %t", enabled, state.ThinkingEnabled(), state.Client().Thinking())
		}
	}
}

func TestMultiLineMessageIsNotACommand(t *testing.T) {
	s, state := newTestServer("http://localhost:1")

	post(s.handler(), "/api/chat", `{"message":"Model the data flow:\nstep by step"}`)
	if model := state.Model(); model != "test" {
		t.Errorf("model = %q after a multi-line question", model)
	}
}

func TestFocusRejectsUnknownPath(t *testing.T) {
	s, state := newTestServer("http://localhost:1", "cmd/main.go")

	if rec := post(s.handler(), "/api/focus", `{"path":"missing.go"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("/api/focus: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
	post(s.handler(), "/api/chat", `{"message":"focus other/main.go"}`)
	if focus := state.Focus(); focus != "" {
		t.Errorf("focus = %q after unknown paths", focus)
	}

	post(s.handler(), "/api/chat", `{"message":"focus main.go"}`)
	if focus := state.Focus(); focus != "cmd/main.go" {
		t.Errorf("focus = %q, want cmd/main.go", focus)
	}
}

func TestResultsArePublishedPerFile(t *testing.T) {
	release := make(chan struct{})
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "b.go") {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, `{"model":"test","message":{"role":"assistant","content":"answer"},"eval_count":50,"eval_duration":2000000000}`)
	}))
	defer ollama.Close()
	t.Setenv("HOME", t.TempDir()) // session log

	s, state := newTestServer(ollama.URL, "a.go", "b.go")
	handler := s.handler()

	done := make(chan struct{})
	go func() {
		defer close(done)
		post(handler, "/api/chat", `{"message":"review"}`)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for len(state.Progress().Results) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no result while the second file is still running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := state.Progress().Results[0]; got.Name != "a.go" || got.Content != "answer" || got.Speed != "25.0 tok/s" {
		t.Errorf("first result = %+v", got)
	}

	// A second request is refused without touching the history.
	before := len(state.Messages())
	if rec := post(handler, "/api/chat", `{"message":"again"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("concurrent chat: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if after := len(state.Messages()); after != before {
		t.Errorf("history grew from %d to %d", before, after)
	}

	close(release)
	<-done

	messages := state.Messages()
	speeds := messages[len(messages)-1].FileSpeeds
	if speeds["a.go"] != "25.0 tok/s" || speeds["b.go"] != "25.0 tok/s" {
		t.Errorf("speeds on the answer = %v", speeds)
	}
}
