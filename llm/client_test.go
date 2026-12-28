package llm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestThinkingSetting(t *testing.T) {
	var sent string
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
		io.WriteString(w, `{"message":{"content":"answer"}}`)
	}))
	defer ollama.Close()

	tests := []struct {
		model      string
		noThink    bool
		think      string
		gemmaToken bool
	}{
		{model: "gemma4:e2b", think: `"think":true`, gemmaToken: true},
		{model: "gemma4:e2b", noThink: true, think: `"think":false`},
		{model: "deepseek-r1", noThink: true, think: `"think":false`}, // not recognised by name
	}
	for _, tt := range tests {
		client := NewOllamaClient(ollama.URL, tt.model, 10, "", false, tt.noThink)
		if _, err := client.AnalyzeThinking("task", "content", 0); err != nil {
			t.Fatal(err)
		}
		// json.Marshal escapes "<" as \u003c.
		if !strings.Contains(sent, tt.think) || strings.Contains(sent, `\u003c|think|`) != tt.gemmaToken {
			t.Errorf("%s noThink=%v: sent %.80s...", tt.model, tt.noThink, sent)
		}
	}
}
