package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"local-agent/analyzer"
	"local-agent/config"
	"local-agent/filter"
	"local-agent/session"
	"local-agent/sessionlog"
	"local-agent/types"
)

// Server represents the web UI server
type Server struct {
	state         *session.State
	cfg           *config.Config
	sessionPrompt string
	mu            sync.RWMutex // guards sessionPrompt
	progressCh    chan string
	progressMu    sync.Mutex
}

// ChatRequest represents an incoming chat message
type ChatRequest struct {
	Message string `json:"message"`
}

// SessionPromptRequest updates the active per-session prompt instructions.
type SessionPromptRequest struct {
	Prompt string `json:"prompt"`
}

// ChatResponse represents a chat response
type ChatResponse struct {
	Success  bool              `json:"success"`
	Message  *session.Message  `json:"message,omitempty"`
	Error    string            `json:"error,omitempty"`
	Messages []session.Message `json:"messages,omitempty"`
}

// StatusResponse represents the current status
type StatusResponse struct {
	Directory        string            `json:"directory"`
	Model            string            `json:"model"`
	TotalFiles       int               `json:"totalFiles"`
	FocusedPath      string            `json:"focusedPath,omitempty"`
	SessionPrompt    string            `json:"sessionPrompt,omitempty"`
	HasSessionPrompt bool              `json:"hasSessionPrompt"`
	IsThinking       bool              `json:"isThinking"`
	ThinkingEnabled  bool              `json:"thinkingEnabled"`
	IsProcessing     bool              `json:"isProcessing"`
	Revision         uint64            `json:"revision"`
	Progress         *session.Progress `json:"progress,omitempty"`
}

// NewServer creates a new web UI server
func NewServer(state *session.State, cfg *config.Config) *Server {
	return &Server{state: state, cfg: cfg}
}

// Start starts the web server on the loopback interface. If httpsCertFile is
// non-empty, it must point to a PEM file containing both the certificate and
// private key, and the server is exposed over HTTPS; otherwise it serves plain HTTP.
func (s *Server) Start(port int, httpsCertFile string) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if httpsCertFile != "" {
		log.Printf("🌐 Web UI available at https://localhost:%d\n", port)
		return http.ListenAndServeTLS(addr, httpsCertFile, httpsCertFile, s.handler())
	}
	log.Printf("🌐 Web UI available at http://localhost:%d\n", port)
	return http.ListenAndServe(addr, s.handler())
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()

	// Serve embedded static files
	staticFS, err := fs.Sub(StaticFiles, "webstatic")
	if err != nil {
		log.Printf("Warning: failed to access embedded static files: %v", err)
	} else {
		mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	}

	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/chat", s.handleChat)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/messages", s.handleMessages)
	mux.HandleFunc("/api/rescan", s.handleRescan)
	mux.HandleFunc("/api/focus", s.handleFocus)
	mux.HandleFunc("/api/session-prompt", s.handleSessionPrompt)
	mux.HandleFunc("/api/progress", s.handleProgress)
	mux.HandleFunc("/api/stop", s.handleStop)
	mux.HandleFunc("/api/changedir", s.handleChangeDir)
	mux.HandleFunc("/api/thinking", s.handleThinking)

	return localOnly(mux)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	tmpl := template.Must(template.New("index").Parse(htmlTemplate))
	tmpl.Execute(w, nil)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	sessionPrompt := strings.TrimSpace(s.sessionPrompt)
	s.mu.RUnlock()

	model := s.state.Model()
	status := StatusResponse{
		Directory:        s.state.Directory(),
		Model:            model,
		TotalFiles:       s.state.ScanResult().TotalFiles,
		FocusedPath:      s.state.Focus(),
		SessionPrompt:    sessionPrompt,
		HasSessionPrompt: sessionPrompt != "",
		IsThinking:       s.state.Client().Thinking(),
		ThinkingEnabled:  s.state.ThinkingEnabled(),
		IsProcessing:     s.state.Running(),
		Revision:         s.state.Revision(),
	}

	if status.IsProcessing {
		progress := s.state.Progress()
		status.Progress = &progress
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.state.Messages())
}

func sendMessage(w http.ResponseWriter, msg session.Message) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ChatResponse{
		Success: true,
		Message: &msg,
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, "Invalid request")
		return
	}

	userInput := strings.TrimSpace(req.Message)
	if userInput == "" {
		sendError(w, "Empty message")
		return
	}

	// Handle special commands
	if response := s.handleCommand(userInput); response != "" {
		// "clear" must not leave its own bubble behind in the emptied history.
		if !strings.EqualFold(userInput, "clear") {
			s.state.Append(session.Message{Role: "user", Content: userInput})
		}
		sendMessage(w, s.state.Reply(response))
		return
	}

	activeFiles := s.state.ActiveFiles()
	if len(activeFiles) == 0 {
		s.state.Append(session.Message{Role: "user", Content: userInput})
		sendMessage(w, s.state.Reply("⚠️  No files available for analysis."))
		return
	}

	// The run is not tied to the request context, so that an HTTP disconnect
	// (browser refresh) does not cancel it; only the Stop button does.
	ctx, finish, err := s.state.BeginRun()
	if err != nil {
		sendError(w, err.Error())
		return
	}
	defer finish()
	s.state.Append(session.Message{Role: "user", Content: userInput})

	s.progressMu.Lock()
	s.progressCh = make(chan string, 100)
	s.progressMu.Unlock()

	analysisResp, err := s.processQuestion(ctx, userInput, activeFiles)

	s.progressMu.Lock()
	if s.progressCh != nil {
		close(s.progressCh)
		s.progressCh = nil
	}
	s.progressMu.Unlock()

	if err != nil {
		if errors.Is(err, context.Canceled) {
			content := "⏹️ Analysis stopped."
			var reviewSummary string
			if analysisResp != nil && strings.TrimSpace(analysisResp.Response) != "" {
				reviewSummary = s.buildReviewSummary()
				content = fmt.Sprintf("⏹️ Analysis stopped early — showing results for the files completed so far.\n%s", analysisResp.Response)
			}
			msg := s.state.Append(session.Message{
				Role:          "assistant",
				Content:       content,
				ReviewSummary: reviewSummary,
				FileSpeeds:    s.state.FileSpeeds(),
			})

			if analysisResp != nil && strings.TrimSpace(analysisResp.Response) != "" {
				s.saveSession(userInput, analysisResp)
			}

			sendMessage(w, msg)
			return
		}
		s.state.Reply(fmt.Sprintf("❌ Error: %v", err))
		sendError(w, err.Error())
		return
	}

	msg := s.state.Append(session.Message{
		Role:          "assistant",
		Content:       analysisResp.Response,
		ReviewSummary: s.buildReviewSummary(),
		FileSpeeds:    s.state.FileSpeeds(),
	})

	s.saveSession(userInput, analysisResp)

	sendMessage(w, msg)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if s.state.Stop() {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ChatResponse{Success: true})
		return
	}

	sendError(w, "No active analysis to stop")
}

func (s *Server) handleChangeDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, "Invalid request")
		return
	}

	newDir := filepath.Clean(strings.TrimSpace(req.Path))
	if newDir == "" || newDir == "." {
		sendError(w, "Path is required")
		return
	}

	info, err := os.Stat(newDir)
	if err != nil {
		sendError(w, fmt.Sprintf("Cannot access directory: %v", err))
		return
	}
	if !info.IsDir() {
		sendError(w, "Path is not a directory")
		return
	}

	scanResult, err := s.performRescan(newDir)
	if err != nil {
		sendError(w, fmt.Sprintf("Scan failed: %v", err))
		return
	}

	s.state.ClearFocus()
	s.state.SetScan(newDir, scanResult)
	sendMessage(w, s.state.Reply(fmt.Sprintf("📂 Directory changed to: %s\n\nFiles found: %d\nFiltered: %d", newDir, scanResult.TotalFiles, scanResult.FilteredFiles)))
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scanResult, dropped, err := s.rescan()
	if err != nil {
		sendError(w, fmt.Sprintf("Rescan failed: %v", err))
		return
	}

	sendMessage(w, s.state.Reply(fmt.Sprintf("✅ Rescan complete!\n\nFiles found: %d\nFiltered: %d%s", scanResult.TotalFiles, scanResult.FilteredFiles, droppedFocusNote(dropped))))
}

// rescan re-reads the current directory and shares the result with both UIs.
func (s *Server) rescan() (*types.ScanResult, string, error) {
	directory := s.state.Directory()
	scanResult, err := s.performRescan(directory)
	if err != nil {
		return nil, "", err
	}
	return scanResult, s.state.SetScan(directory, scanResult), nil
}

func droppedFocusNote(path string) string {
	if path == "" {
		return ""
	}
	return fmt.Sprintf("\n\n🎯 The previously focused file (%s) is no longer available. Reverting to all files.", path)
}

func (s *Server) handleFocus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, "Invalid request")
		return
	}

	if req.Path == "" {
		s.state.ClearFocus()
		sendMessage(w, s.state.Reply("🎯 Focus cleared. All files are now active."))
		return
	}

	matched, err := s.state.SetFocus(req.Path)
	if err != nil {
		sendError(w, err.Error())
		return
	}
	sendMessage(w, s.state.Reply(fmt.Sprintf("🎯 Focus set to: %s", matched)))
}

func (s *Server) handleThinking(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
		sendError(w, "Invalid request")
		return
	}

	s.state.SetThinking(*req.Enabled)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ChatResponse{Success: true})
}

func (s *Server) handleSessionPrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req SessionPromptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, "Invalid request")
		return
	}

	prompt := strings.TrimSpace(req.Prompt)
	if len(prompt) > 8000 {
		sendError(w, "Session prompt is too long (max 8000 characters)")
		return
	}

	s.mu.Lock()
	s.sessionPrompt = prompt
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":          true,
		"sessionPrompt":    prompt,
		"hasSessionPrompt": prompt != "",
	})
}

func (s *Server) handleCommand(input string) string {
	// Commands are single lines; a multi-line message is always a question.
	if strings.Contains(strings.TrimSpace(input), "\n") {
		return ""
	}

	lower := strings.ToLower(strings.TrimSpace(input))

	switch {
	case lower == "help":
		return `📚 Available commands:
• help - Show this help message
• clear - Clear conversation history
• model <name> - Switch to a different LLM model
• rescan - Rescan the directory for changes
• focus <path> - Focus on a specific file
• focus clear - Clear file focus
• stats - Show current statistics
• files - List all files in scope`

	case lower == "stats":
		sessionPromptState := "not set"
		s.mu.RLock()
		if strings.TrimSpace(s.sessionPrompt) != "" {
			sessionPromptState = "set"
		}
		s.mu.RUnlock()
		focus := s.state.Focus()
		if focus == "" {
			focus = "none"
		}
		return fmt.Sprintf(`📊 Statistics:
• Directory: %s
• Total files scanned: %d
• Active files: %d
• Focused file: %s
• Session prompt: %s
• Model: %s`, s.state.Directory(), s.state.ScanResult().TotalFiles, len(s.state.ActiveFiles()),
			focus, sessionPromptState, s.state.Model())

	case lower == "files":
		activeFiles := s.state.ActiveFiles()
		var builder strings.Builder
		builder.WriteString(fmt.Sprintf("📁 Files (%d total):\n", len(activeFiles)))
		for _, file := range activeFiles {
			builder.WriteString(fmt.Sprintf("• %s\n", file.RelPath))
		}
		return builder.String()

	case lower == "clear":
		s.state.ClearMessages()
		return "🧹 Conversation history cleared."

	case strings.HasPrefix(lower, "model "):
		newModel := strings.TrimSpace(strings.TrimPrefix(lower, "model "))
		if newModel == "" {
			return fmt.Sprintf("⚠️  Please specify a model name.\nCurrent model: %s", s.state.Model())
		}
		oldModel := s.state.SetModel(newModel)
		return fmt.Sprintf("✅ Model switched: %s → %s\n\nYou can now continue asking questions.", oldModel, newModel)

	case lower == "rescan":
		scanResult, dropped, err := s.rescan()
		if err != nil {
			return fmt.Sprintf("❌ Rescan failed: %v", err)
		}
		return fmt.Sprintf("✅ Rescan complete!\n\nFiles found: %d\nFiltered: %d\nTotal size: %s%s",
			scanResult.TotalFiles, scanResult.FilteredFiles, formatBytes(scanResult.TotalSize), droppedFocusNote(dropped))

	case strings.HasPrefix(lower, "focus "):
		parts := strings.SplitN(input, " ", 2)
		if len(parts) != 2 {
			return "❌ Usage: focus <path> or focus clear"
		}
		path := strings.TrimSpace(parts[1])
		if path == "clear" {
			s.state.ClearFocus()
			return "🎯 Focus cleared. All files are now active."
		}
		matched, err := s.state.SetFocus(path)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("🎯 Focus set to: %s", matched)
	}

	return "" // Not a command
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Wait up to 3s for /api/chat to create the progress channel.
	// Without this, the EventSource can connect before the chat handler
	// has a chance to create progressCh, causing it to see nil and
	// return "done" immediately — making all progress/thinking invisible.
	ctx := r.Context()
	deadline := time.Now().Add(3 * time.Second)
	var ch chan string
	for {
		s.progressMu.Lock()
		ch = s.progressCh
		s.progressMu.Unlock()
		if ch != nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(w, "data: done\n\n")
			flusher.Flush()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}

	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				fmt.Fprintf(w, "data: done\n\n")
				flusher.Flush()
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) processQuestion(ctx context.Context, question string, files []*types.FileInfo) (*types.AnalysisResponse, error) {
	start := time.Now()
	analyzerEngine := analyzer.NewAnalyzer(s.cfg)
	effectiveQuestion := s.buildQuestionWithSessionPrompt(question)
	client := s.state.Client()

	s.progressMu.Lock()
	progressCh := s.progressCh
	s.progressMu.Unlock()

	sendProgress := func(current, total int, name string) {
		text := fmt.Sprintf("Reviewed %d/%d: %s", current, total, name)
		s.state.SetStatus(text)
		if progressCh != nil {
			select {
			case progressCh <- text:
			default:
			}
		}
	}

	sendThinking := func(name string) {
		s.state.FileStarted(name)
		if progressCh != nil {
			select {
			case progressCh <- "ANALYZING:" + name:
			default:
			}
		}
	}

	sendThinkLine := func(line string) {
		if progressCh != nil {
			select {
			case progressCh <- "THINK:" + line:
			default:
			}
		}
	}

	// sendDone publishes the file's result before announcing it, so a client
	// reacting to DONE finds it in the status.
	sendDone := func(name, body, speed string) {
		elapsed := s.state.FileFinished(name, body, speed)
		if progressCh != nil {
			select {
			case progressCh <- fmt.Sprintf("DONE:%s:%s", name, elapsed):
			default:
			}
		}
	}

	// Filter to readable files within token limit
	var validFiles []*types.FileInfo
	for _, f := range files {
		if f != nil && f.IsReadable && len(f.Content) > 0 && (f.TokenCount <= s.cfg.Agent.TokenLimit || analyzer.NeedsChunkedAnalysis(f)) {
			validFiles = append(validFiles, f)
		}
	}

	if len(validFiles) == 0 {
		return nil, fmt.Errorf("no valid file content to analyze")
	}

	type fileResult struct {
		idx      int
		name     string
		response string
		thinking string
		tokens   int
		speed    string
		err      error
	}

	processFile := func(idx int, file *types.FileInfo) fileResult {
		if err := ctx.Err(); err != nil {
			return fileResult{idx: idx, name: file.RelPath, err: err}
		}

		// Large files with multiple chunks are analyzed chunk-by-chunk to avoid sending
		// the entire extracted content (e.g. a long PDF) in a single oversized request.
		if analyzer.NeedsChunkedAnalysis(file) {
			resp, err := analyzerEngine.AnalyzeLargeFile(ctx, client, file, effectiveQuestion, s.cfg.LLM.Temperature)
			if err != nil {
				return fileResult{idx: idx, name: file.RelPath, err: err}
			}
			return fileResult{idx: idx, name: file.RelPath, response: resp.Response, thinking: resp.ThinkingContent, tokens: resp.TokensUsed, speed: session.FormatSpeed(resp)}
		}

		content := analyzerEngine.PrepareForLLM([]*types.FileInfo{file}, s.cfg.Agent.TokenLimit)
		if len(content) < 100 {
			return fileResult{idx: idx, name: file.RelPath, err: fmt.Errorf("no valid content")}
		}
		task := fmt.Sprintf("Analyze the file '%s'. %s", file.RelPath, effectiveQuestion)
		var resp *types.AnalysisResponse
		var err error
		if client.Thinking() {
			resp, err = client.AnalyzeThinkingWithContext(ctx, task, content, s.cfg.LLM.Temperature)
		} else {
			resp, err = client.AnalyzeWithContext(ctx, task, content, s.cfg.LLM.Temperature)
		}
		if err != nil {
			return fileResult{idx: idx, name: file.RelPath, err: err}
		}
		return fileResult{idx: idx, name: file.RelPath, response: resp.Response, thinking: resp.ThinkingContent, tokens: resp.TokensUsed, speed: session.FormatSpeed(resp)}
	}

	results := make([]fileResult, len(validFiles))

	maxConcurrent := s.cfg.Agent.ConcurrentFiles
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}

	if maxConcurrent == 1 || len(validFiles) == 1 {
		for i, file := range validFiles {
			if err := ctx.Err(); err != nil {
				break
			}
			sendThinking(file.RelPath)
			results[i] = processFile(i, file)
			if errors.Is(results[i].err, context.Canceled) {
				results[i] = fileResult{}
				break
			}
			sendProgress(i+1, len(validFiles), file.RelPath)
			sendDone(file.RelPath, session.FormatResult(results[i].response, results[i].thinking, results[i].err), results[i].speed)
			for _, line := range strings.Split(results[i].thinking, "\n") {
				if strings.TrimSpace(line) != "" {
					sendThinkLine(line)
				}
			}
		}
	} else {
		type job struct {
			idx  int
			file *types.FileInfo
		}
		jobs := make(chan job, len(validFiles))
		resCh := make(chan fileResult, len(validFiles))

		var wg sync.WaitGroup
		for w := 0; w < maxConcurrent; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobs {
					if err := ctx.Err(); err != nil {
						resCh <- fileResult{idx: j.idx, name: j.file.RelPath, err: err}
						continue
					}
					sendThinking(j.file.RelPath)
					result := processFile(j.idx, j.file)
					sendDone(j.file.RelPath, session.FormatResult(result.response, result.thinking, result.err), result.speed)
					for _, line := range strings.Split(result.thinking, "\n") {
						if strings.TrimSpace(line) != "" {
							sendThinkLine(line)
						}
					}
					resCh <- result
				}
			}()
		}
		for i, file := range validFiles {
			jobs <- job{i, file}
		}
		close(jobs)
		go func() {
			wg.Wait()
			close(resCh)
		}()
		completed := 0
		for r := range resCh {
			if errors.Is(r.err, context.Canceled) {
				// Job was picked up after the run was stopped; never actually analyzed.
				continue
			}
			completed++
			sendProgress(completed, len(validFiles), validFiles[r.idx].RelPath)
			results[r.idx] = r
		}
	}

	// Aggregate whatever files completed, even if the run was stopped partway through,
	// so completed analysis is never silently discarded.
	var sb strings.Builder
	fileTokens := make(map[string]int)
	totalTokens := 0
	for _, r := range results {
		if r.name == "" {
			// Zero-value slot: never attempted (run stopped before reaching this file).
			continue
		}
		if r.err != nil {
			sb.WriteString(fmt.Sprintf("\n=== %s ===\n⚠️  FAILED: %v\n", r.name, r.err))
		} else {
			fileContent := strings.TrimSpace(r.response)
			if r.thinking != "" {
				fileContent = "[reasoning]\n" + strings.TrimSpace(r.thinking) + "\n[/reasoning]\n" + fileContent
			}
			sb.WriteString(fmt.Sprintf("\n=== %s ===\n%s\n", r.name, fileContent))
			fileTokens[r.name] = r.tokens
			totalTokens += r.tokens
		}
	}

	resp := &types.AnalysisResponse{
		Response:   strings.TrimSpace(sb.String()),
		Model:      client.GetModel(),
		TokensUsed: totalTokens,
		FileTokens: fileTokens,
		Duration:   time.Since(start),
	}

	// If the run was stopped, still return whatever was completed alongside
	// context.Canceled so the caller can display partial results instead of nothing.
	if err := ctx.Err(); err != nil {
		return resp, context.Canceled
	}

	return resp, nil
}

func (s *Server) buildQuestionWithSessionPrompt(question string) string {
	s.mu.RLock()
	sessionPrompt := strings.TrimSpace(s.sessionPrompt)
	s.mu.RUnlock()

	if sessionPrompt == "" {
		return question
	}

	return fmt.Sprintf("Session-level instructions (apply to this request):\n%s\n\nUser request:\n%s", sessionPrompt, question)
}

func (s *Server) buildReviewSummary() string {
	progress := s.state.Progress()
	count := len(progress.Done)

	if count == 0 {
		return ""
	}

	wallSec := float64(time.Now().UnixMilli()-progress.RunStartMs) / 1000
	var sumSec float64
	for _, elapsed := range progress.Done {
		var v float64
		fmt.Sscanf(elapsed, "%fs", &v)
		sumSec += v
	}

	fmtDur := func(sec float64) string {
		if sec < 60 {
			return fmt.Sprintf("%.1fs", sec)
		}
		m := int(sec) / 60
		s := int(sec) % 60
		return fmt.Sprintf("%dm %ds", m, s)
	}

	noun := "file"
	if count > 1 {
		noun = "files"
	}
	return fmt.Sprintf("✓ %d %s reviewed · %s wall · %s LLM", count, noun, fmtDur(wallSec), fmtDur(sumSec))
}

func (s *Server) saveSession(question string, resp *types.AnalysisResponse) {
	if resp == nil {
		return
	}

	focus := s.state.Focus()
	record := &sessionlog.Record{
		Timestamp:  time.Now(),
		Mode:       "webui",
		Directory:  s.state.Directory(),
		Task:       question,
		Focus:      focus,
		Model:      resp.Model,
		TokensUsed: resp.TokensUsed,
		Duration:   resp.Duration,
		Files:      sessionlog.FilesFromTokens(nil, focus),
		Response:   resp.Response,
	}

	if scan := s.state.ScanResult(); scan != nil {
		record.ScanSummary = &sessionlog.ScanSummary{
			TotalFiles:    scan.TotalFiles,
			FilteredFiles: scan.FilteredFiles,
			TotalSize:     scan.TotalSize,
			Duration:      scan.Duration,
		}
	}

	if _, err := sessionlog.Save(record); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to save web session JSON: %v\n", err)
	}
}

func (s *Server) performRescan(directory string) (*types.ScanResult, error) {
	startTime := time.Now()

	f, err := filter.NewFilter(s.cfg, directory)
	if err != nil {
		return nil, err
	}

	analyzerEngine := analyzer.NewAnalyzer(s.cfg)

	result := &types.ScanResult{
		RootPath: directory,
		Files:    make([]types.FileInfo, 0),
		Errors:   make([]types.ScanError, 0),
		Summary:  make(map[string]int),
	}

	// Simple file walker
	err = filepath.Walk(directory, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}

		if info.IsDir() {
			return nil
		}

		// Check if file should be included
		if !f.ShouldInclude(path, info) {
			return nil
		}

		// Analyze file
		fileInfo, err := analyzerEngine.AnalyzeFile(path, directory)
		if err != nil {
			return nil // Skip errors
		}

		result.Files = append(result.Files, *fileInfo)
		result.TotalFiles++
		result.TotalSize += fileInfo.Size

		// Update summary
		ext := filepath.Ext(path)
		if ext == "" {
			ext = "(no ext)"
		}
		result.Summary[ext]++

		return nil
	})

	if err != nil {
		return nil, err
	}

	result.Duration = time.Since(startTime)
	return result, nil
}

func sendError(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(ChatResponse{
		Success: false,
		Error:   message,
	})
}
