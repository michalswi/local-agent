package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"local-agent/analyzer"
	"local-agent/config"
	"local-agent/filter"
	"local-agent/llm"
	"local-agent/security"
	"local-agent/session"
	"local-agent/sessionlog"
	"local-agent/types"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// InteractiveModel represents the interactive conversation mode
type InteractiveModel struct {
	// Conversation state, shared with the web UI
	state    *session.State
	changes  <-chan struct{}
	revision uint64

	input              textinput.Model
	processing         bool
	processingProgress []string // Progress messages during processing

	cfg *config.Config

	// UI state
	width     int
	height    int
	scrollPos int

	// Control
	quitting   bool
	err        error
	progressCh chan string
}

type processCompleteMsg struct{}

type processProgressMsg struct {
	message string
}

type rescanCompleteMsg struct {
	scanResult *types.ScanResult
	err        error
}

type stateChangedMsg struct{}

// NewInteractiveModel creates a new interactive mode model
func NewInteractiveModel(state *session.State, cfg *config.Config) InteractiveModel {
	ti := textinput.New()
	ti.Placeholder = "Ask a question about your codebase..."
	ti.Focus()
	ti.CharLimit = 500
	ti.Width = 80

	return InteractiveModel{
		state:   state,
		changes: state.Subscribe(),
		input:   ti,
		cfg:     cfg,
	}
}

func (m InteractiveModel) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, waitForChange(m.changes))
}

func waitForChange(ch <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		<-ch
		return stateChangedMsg{}
	}
}

// busy reports whether either UI is waiting for an answer.
func (m InteractiveModel) busy() bool {
	return m.processing || m.state.Running()
}

func (m InteractiveModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd

	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			m.quitting = true
			return m, tea.Quit

		case tea.KeyEnter:
			if m.busy() {
				return m, nil
			}

			userInput := strings.TrimSpace(m.input.Value())
			if userInput == "" {
				return m, nil
			}

			// Handle special commands
			if m.handleCommand(userInput) {
				m.scrollPos = 0
				if m.quitting {
					return m, tea.Quit
				}
				m.input.Reset()
				// Trigger rescan if command was rescan
				if strings.ToLower(userInput) == "rescan" {
					return m, m.performRescan()
				}
				return m, nil
			}

			activeFiles := m.state.ActiveFiles()
			if len(activeFiles) == 0 {
				m.state.Append(session.Message{Role: "user", Content: userInput})
				m.state.Reply("⚠️  No files available for analysis. Use 'rescan' or 'focus clear' to reset your selection.")
				return m, nil
			}

			ctx, finish, err := m.state.BeginRun()
			if err != nil {
				// The web UI started a run in the meantime; keep the typed question.
				return m, nil
			}
			m.state.Append(session.Message{Role: "user", Content: userInput})

			m.input.Reset()
			m.processing = true
			m.progressCh = make(chan string, 100)

			// Generate and show processing status immediately
			m.processingProgress = m.generateProcessingStatus(activeFiles)

			// Process the question
			return m, tea.Batch(m.processQuestion(ctx, finish, userInput, activeFiles), waitForProgress(m.progressCh))

		case tea.KeyUp:
			m.scrollPos++

		case tea.KeyDown:
			if m.scrollPos > 0 {
				m.scrollPos--
			}
		}

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.input.Width = msg.Width - 4

	case processCompleteMsg:
		m.processing = false
		m.processingProgress = nil // Clear progress messages
		m.progressCh = nil
		m.scrollPos = 0 // Reset scroll to show latest message
		return m, nil

	case stateChangedMsg:
		if revision := m.state.Revision(); revision != m.revision {
			m.revision = revision
			m.scrollPos = 0
		}
		return m, waitForChange(m.changes)

	case processProgressMsg:
		// Add progress message if not empty, keep last 15
		if msg.message != "" {
			m.processingProgress = append(m.processingProgress, msg.message)
			if len(m.processingProgress) > 15 {
				m.processingProgress = m.processingProgress[len(m.processingProgress)-15:]
			}
		}
		if m.progressCh != nil {
			return m, waitForProgress(m.progressCh)
		}
		return m, nil

	case rescanCompleteMsg:
		m.processing = false
		if msg.err != nil {
			m.state.Reply(fmt.Sprintf("❌ Rescan failed: %v", msg.err))
		} else if msg.scanResult.RootPath == m.state.Directory() {
			dropped := m.state.SetScan(msg.scanResult.RootPath, msg.scanResult)
			var builder strings.Builder
			builder.WriteString(fmt.Sprintf("✅ Rescan complete!\n\nFiles found: %d\nFiltered: %d\nTotal size: %s", msg.scanResult.TotalFiles, msg.scanResult.FilteredFiles, formatBytes(msg.scanResult.TotalSize)))
			if dropped != "" {
				builder.WriteString(fmt.Sprintf("\n\n🎯 The previously focused file (%s) is no longer available. Reverting to all files.", dropped))
			}
			m.state.Reply(builder.String())
		}
		return m, nil
	}

	// Update text input
	if !m.busy() {
		m.input, cmd = m.input.Update(msg)
	}

	return m, cmd
}

func (m InteractiveModel) View() string {
	if m.quitting {
		return goodbyeStyle.Render("  Goodbye  ")
	}

	var s strings.Builder

	// ── Header bar ──────────────────────────────────────────────
	model := m.state.Model()
	headerParts := []string{infoStyle.Render(model)}
	headerParts = append(headerParts, subtleStyle.Render(fmt.Sprintf("%d files", m.state.ScanResult().TotalFiles)))
	if focus := m.state.Focus(); focus != "" {
		headerParts = append(headerParts, metadataStyle.Render("focus: "+focus))
	}
	if llm.IsThinkingModel(model) {
		headerParts = append(headerParts, thinkingStyle.Render("thinking"))
	}
	header := headerStyle.Render(strings.Join(headerParts, "  ·  "))
	s.WriteString(header + "\n\n")

	// ── Messages ─────────────────────────────────────────────────
	messagesHeight := m.height - 9
	if messagesHeight < 5 {
		messagesHeight = 5
	}
	s.WriteString(m.renderMessages(messagesHeight))

	// ── Divider ──────────────────────────────────────────────────
	s.WriteString("\n" + subtleStyle.Render(strings.Repeat("─", m.width)) + "\n")

	// ── Input / Processing area ───────────────────────────────────
	if m.busy() {
		indicator := processingStyle.Render("⏳  Processing…")
		if llm.IsThinkingModel(model) {
			indicator = thinkingStyle.Render("🧠  Reasoning…")
		}
		progressLines := m.processingProgress
		if !m.processing {
			indicator += subtleStyle.Render("  (started in web UI)")
			if status := m.state.Progress().StatusText; status != "" {
				progressLines = []string{status}
			}
		}
		s.WriteString(indicator + "\n")
		for _, prog := range progressLines {
			s.WriteString(subtleStyle.Render("   "+prog) + "\n")
		}
	} else {
		prompt := inputLabelStyle.Render("❯")
		s.WriteString(prompt + "  " + m.input.View() + "\n")
	}

	// ── Footer hint ───────────────────────────────────────────────
	s.WriteString(footerStyle.Render("  ↑↓ scroll   return send   ^C quit"))

	return s.String()
}

func (m InteractiveModel) renderMessages(maxHeight int) string {
	var lines []string

	bubbleWidth := int(float64(m.width) * 0.70)
	if bubbleWidth < 44 {
		bubbleWidth = 44
	}
	if bubbleWidth > 110 {
		bubbleWidth = 110
	}
	contentWidth := bubbleWidth - 4 // border (1) + padding (1) on each side

	messages := m.state.Messages()
	for i, msg := range messages {
		timestamp := metadataStyle.Render(msg.Timestamp.Format("15:04"))

		if msg.Role == "user" {
			// Timestamp — right-aligned above bubble
			tsLine := lipgloss.NewStyle().Width(m.width).Align(lipgloss.Right).Render(timestamp)
			lines = append(lines, tsLine)

			// Content wrapped to bubble interior width
			wrapped := m.wrapMessage(msg.Content, contentWidth)

			// Right-aligned user bubble with blue border
			bubble := userBubbleStyle.Width(bubbleWidth).Render(wrapped)
			bubbleBlock := lipgloss.NewStyle().Width(m.width).Align(lipgloss.Right).Render(bubble)
			for _, line := range strings.Split(bubbleBlock, "\n") {
				lines = append(lines, line)
			}
		} else {
			// Timestamp — left-aligned above bubble
			lines = append(lines, "  "+timestamp)

			content := msg.Content
			metadata := msg.Details
			if metadata == "" {
				metadata = msg.ReviewSummary
			}

			// Build bubble content, colouring reasoning blocks
			var bubbleContent strings.Builder
			wrapped := m.wrapMessage(content, contentWidth)
			inReasoning := false
			for _, line := range strings.Split(wrapped, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "[reasoning]" {
					inReasoning = true
					bubbleContent.WriteString(reasoningHeaderStyle.Render("── 🧠 Reasoning "+strings.Repeat("─", max(0, contentWidth-17))) + "\n")
					continue
				}
				if trimmed == "[/reasoning]" {
					inReasoning = false
					bubbleContent.WriteString(reasoningHeaderStyle.Render(strings.Repeat("─", contentWidth)) + "\n")
					continue
				}
				if inReasoning {
					bubbleContent.WriteString(reasoningLineStyle.Render(line) + "\n")
				} else if isFileHeaderLine(line) {
					bubbleContent.WriteString(fileHeaderStyle.Render(line) + "\n")
				} else {
					bubbleContent.WriteString(assistantMessageStyle.Render(line) + "\n")
				}
			}

			// Assistant bubble with dim rounded border
			bubble := assistantBubbleStyle.Width(bubbleWidth).Render(strings.TrimRight(bubbleContent.String(), "\n"))
			for _, line := range strings.Split(bubble, "\n") {
				lines = append(lines, "  "+line)
			}

			// Metadata (token/timing) below bubble
			if metadata != "" {
				lines = append(lines, "")
				for _, mline := range strings.Split(metadata, "\n") {
					lines = append(lines, "  "+metadataStyle.Render(mline))
				}
			}
		}

		// Thin dot separator between messages (not after the last)
		if i < len(messages)-1 {
			lines = append(lines, "")
			lines = append(lines, "  "+subtleStyle.Render(strings.Repeat("·", min(contentWidth, 60))))
			lines = append(lines, "")
		}
	}

	// Handle scrolling — show most-recent lines
	totalLines := len(lines)
	if totalLines <= maxHeight {
		return strings.Join(lines, "\n")
	}

	start := totalLines - maxHeight - m.scrollPos
	if start < 0 {
		start = 0
		m.scrollPos = totalLines - maxHeight
	}
	end := start + maxHeight
	if end > totalLines {
		end = totalLines
	}

	return strings.Join(lines[start:end], "\n")
}

func (m *InteractiveModel) handleCommand(input string) bool {
	lower := strings.ToLower(input)

	switch lower {
	case "quit", "exit", "q":
		m.quitting = true
		return true

	case "help", "h":
		helpMsg := `Available commands:
• help, h - Show this help message
• model <name> - Switch to a different LLM model
• rescan - Re-scan directory for new/changed files
• stats - Show scan statistics
• files - List scanned files
• focus <path> - Analyze only the specified file
• focus clear - Reset focus to analyze all files
• clear - Clear conversation history
• quit, exit, q - Exit interactive mode

You can also ask questions about your codebase, such as:
• "Find all TODO comments"
• "What security issues exist?"
• "Explain the main.go file"
• "List all API endpoints"`

		m.state.Reply(helpMsg)
		return true

	case "stats":
		scan := m.state.ScanResult()
		stats := fmt.Sprintf(`📊 Scan Statistics:
• Total files: %d
• Filtered files: %d
• Total size: %s
• Scan duration: %v

File breakdown:`,
			scan.TotalFiles,
			scan.FilteredFiles,
			formatBytes(scan.TotalSize),
			scan.Duration)

		for key, count := range scan.Summary {
			stats += fmt.Sprintf("\n  • %s: %d", key, count)
		}

		m.state.Reply(stats)
		return true

	case "files":
		files := m.state.ScanResult().Files
		var fileList strings.Builder
		fileList.WriteString(fmt.Sprintf("📁 Scanned Files (%d):\n\n", len(files)))

		for i, file := range files {
			if i >= 50 { // Limit to first 50 files
				fileList.WriteString(fmt.Sprintf("\n... and %d more files", len(files)-50))
				break
			}
			fileList.WriteString(fmt.Sprintf("• %s (%s)\n", file.RelPath, formatBytes(file.Size)))
		}

		m.state.Reply(fileList.String())
		return true

	case "clear":
		m.state.ClearMessages()
		m.scrollPos = 0
		m.state.Reply("🧹 Conversation history cleared.")
		return true

	case "rescan":
		m.processing = true
		m.state.Reply("🔄 Rescanning directory...")
		return true

	default:
		if strings.HasPrefix(lower, "focus") {
			return m.handleFocusCommand(input)
		}

		// Check for model command
		if strings.HasPrefix(lower, "model ") {
			newModel := strings.TrimSpace(strings.TrimPrefix(lower, "model "))
			if newModel == "" {
				m.state.Reply(fmt.Sprintf("⚠️  Please specify a model name.\nCurrent model: %s", m.state.Model()))
			} else {
				oldModel := m.state.SetModel(newModel)
				m.state.Reply(fmt.Sprintf("✅ Model switched: %s → %s\n\nYou can now continue asking questions.", oldModel, newModel))
			}
			return true
		}
	}

	return false
}

func waitForProgress(ch chan string) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return processProgressMsg{message: msg}
	}
}

// processQuestion runs the analysis and records the answer in the shared history.
func (m InteractiveModel) processQuestion(ctx context.Context, finish func(), question string, files []*types.FileInfo) tea.Cmd {
	client := m.state.Client()
	directory := m.state.Directory()
	currentFocusedPath := m.state.Focus()
	scanResult := m.state.ScanResult()
	progressCh := m.progressCh

	return func() tea.Msg {
		defer finish()

		// Prepare file context for LLM
		analyzerEngine := analyzer.NewAnalyzer(m.cfg)

		// Process files concurrently
		result, processingInfo, err := m.analyzeBatchesForInteractive(ctx, client, files, question, analyzerEngine, progressCh)
		if progressCh != nil {
			close(progressCh)
		}
		if err != nil {
			m.state.Reply(fmt.Sprintf("❌ Error: %v", err))
			return processCompleteMsg{}
		}

		// Format response with processing info
		var response strings.Builder

		if ctx.Err() != nil {
			response.WriteString("⏹️ Analysis stopped early — showing results for the files completed so far.\n")
		}

		// Add processing details at the top
		if processingInfo != "" {
			response.WriteString(processingInfo)
			response.WriteString("\n")
		}

		response.WriteString(result.Response)

		// Token and timing details, shown below the answer
		var details strings.Builder

		// Show per-file token usage if available
		speeds := m.state.FileSpeeds()
		if len(result.FileTokens) > 0 {
			details.WriteString("📊 Token usage per file:\n")
			for file, tokens := range result.FileTokens {
				details.WriteString(fmt.Sprintf("   %s: %d tokens", file, tokens))
				if speed := speeds[file]; speed != "" {
					details.WriteString("  •  " + speed)
				}
				details.WriteString("\n")
			}
			details.WriteString(fmt.Sprintf("\n⏱️  Total duration: %.2fs", result.Duration.Seconds()))
		} else {
			details.WriteString(fmt.Sprintf("📊 Tokens: %d  •  ⏱️  Duration: %.2fs", result.TokensUsed, result.Duration.Seconds()))
		}

		m.state.Append(session.Message{
			Role:       "assistant",
			Content:    response.String(),
			Details:    details.String(),
			FileSpeeds: speeds,
		})

		record := &sessionlog.Record{
			Timestamp:  time.Now(),
			Mode:       "interactive",
			Directory:  directory,
			Task:       question,
			Focus:      currentFocusedPath,
			Model:      client.GetModel(),
			TokensUsed: result.TokensUsed,
			FileTokens: result.FileTokens,
			Duration:   result.Duration,
			Findings:   result.Findings,
			Response:   result.Response,
			Files:      sessionlog.FilesFromTokens(result.FileTokens, currentFocusedPath),
		}

		if scanResult != nil {
			record.ScanSummary = &sessionlog.ScanSummary{
				TotalFiles:    scanResult.TotalFiles,
				FilteredFiles: scanResult.FilteredFiles,
				TotalSize:     scanResult.TotalSize,
				Duration:      scanResult.Duration,
			}
		}

		if _, err := sessionlog.Save(record); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to save session JSON: %v\n", err)
		}

		return processCompleteMsg{}
	}
}

// Simple helper to generate progress info that will be shown in processing area
func (m InteractiveModel) generateProcessingStatus(filesPtrs []*types.FileInfo) []string {
	var messages []string
	if llm.IsThinkingModel(m.state.Model()) {
		messages = append(messages, "🧠 Thinking mode enabled")
	}
	messages = append(messages, "📦 Processing files individually (one request per file)")

	tokenLimit := m.cfg.Agent.TokenLimit
	processable := 0
	skipped := 0

	for _, file := range filesPtrs {
		if file == nil || !file.IsReadable {
			continue
		}
		if file.TokenCount > tokenLimit {
			messages = append(messages, fmt.Sprintf("⚠️  Skipping %s (%d tokens exceeds limit of %d)",
				file.RelPath, file.TokenCount, tokenLimit))
			skipped++
		} else {
			processable++
		}
	}

	messages = append(messages, fmt.Sprintf("Processing %d files", processable))
	if skipped > 0 {
		messages = append(messages, fmt.Sprintf("%d files skipped (exceeds token limit)", skipped))
	}

	maxConcurrent := m.cfg.Agent.ConcurrentFiles
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if maxConcurrent > 1 && processable > 1 {
		messages = append(messages, fmt.Sprintf("Using %d concurrent workers", maxConcurrent))
	}

	return messages
}

func (m *InteractiveModel) handleFocusCommand(input string) bool {
	arg := ""
	if len(input) >= 5 {
		arg = strings.TrimSpace(input[5:])
	}

	focused := m.state.Focus()

	if arg == "" {
		if focused == "" {
			m.state.Reply("🎯 No focused file. All files will be analyzed.")
		} else {
			m.state.Reply(fmt.Sprintf("🎯 Currently focusing on %s. Use 'focus clear' to analyze all files.", focused))
		}
		return true
	}

	if strings.EqualFold(arg, "clear") || strings.EqualFold(arg, "all") || strings.EqualFold(arg, "reset") {
		if cleared := m.state.ClearFocus(); cleared == "" {
			m.state.Reply("🎯 Focus already cleared. Analyzing all files.")
		} else {
			m.state.Reply(fmt.Sprintf("🎯 Focus on %s cleared. Future questions will analyze all files.", cleared))
		}
		return true
	}

	matched, err := m.state.SetFocus(arg)
	if err != nil {
		m.state.Reply(err.Error())
		return true
	}

	m.state.Reply(fmt.Sprintf("🎯 Focus set to %s. Only this file will be analyzed until you run 'focus clear'.", matched))
	return true
}

// batchJobInteractive represents a batch processing job for interactive mode
type batchJobInteractive struct {
	batchNum int
	batch    []*types.FileInfo
}

// batchResultInteractive represents the result of processing a batch
type batchResultInteractive struct {
	batchNum int
	response *types.AnalysisResponse
	err      error
}

func (m InteractiveModel) analyzeBatchesForInteractive(ctx context.Context, client *llm.OllamaClient, files []*types.FileInfo, question string, analyzerEngine *analyzer.Analyzer, progressCh chan string) (*types.AnalysisResponse, string, error) {
	var processingInfo strings.Builder
	processingInfo.WriteString("📦 Processing files individually (one request per file)\n")

	// Prepare batches (one file per batch)
	batches := m.prepareBatchesForInteractive(files, &processingInfo)
	totalFiles := len(batches)

	if totalFiles == 0 {
		return &types.AnalysisResponse{
			Response: "No files to analyze",
			Model:    client.GetModel(),
		}, processingInfo.String(), nil
	}

	processingInfo.WriteString(fmt.Sprintf("   Processing %d files\n", totalFiles))

	// Determine concurrency level
	maxConcurrent := m.cfg.Agent.ConcurrentFiles
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}

	// If only 1 worker or 1 file, process sequentially
	if maxConcurrent == 1 || totalFiles == 1 {
		result, err := m.processSequentiallyForInteractive(ctx, client, batches, question, analyzerEngine, progressCh)
		return result, processingInfo.String(), err
	}

	processingInfo.WriteString(fmt.Sprintf("   Using %d concurrent workers\n", maxConcurrent))

	// Process batches concurrently
	result, err := m.processConcurrentlyForInteractive(ctx, client, batches, question, analyzerEngine, maxConcurrent, progressCh)
	return result, processingInfo.String(), err
}

func (m InteractiveModel) prepareBatchesForInteractive(files []*types.FileInfo, info *strings.Builder) [][]*types.FileInfo {
	var batches [][]*types.FileInfo
	tokenLimit := m.cfg.Agent.TokenLimit

	for _, file := range files {
		if file == nil || !file.IsReadable {
			continue
		}

		// Skip files that exceed token limit, unless they can be analyzed chunk-by-chunk
		if file.TokenCount > tokenLimit && !analyzer.NeedsChunkedAnalysis(file) {
			info.WriteString(fmt.Sprintf("   ⚠️  Skipping %s (%d tokens exceeds limit of %d)\n",
				file.RelPath, file.TokenCount, tokenLimit))
			continue
		}

		// Each file is its own batch
		batches = append(batches, []*types.FileInfo{file})
	}

	return batches
}

func (m InteractiveModel) processSequentiallyForInteractive(ctx context.Context, client *llm.OllamaClient, batches [][]*types.FileInfo, question string, analyzerEngine *analyzer.Analyzer, progressCh chan string) (*types.AnalysisResponse, error) {
	var allResponses []string
	fileTokens := make(map[string]int)
	var totalDuration time.Duration
	model := ""
	totalFiles := len(batches)

	for i, batch := range batches {
		if ctx.Err() != nil {
			break
		}
		fileName := batch[0].RelPath
		if progressCh != nil && llm.IsThinkingModel(client.GetModel()) {
			progressCh <- fmt.Sprintf("Analyzing: %s", fileName)
		}

		response, err := m.processBatchForInteractive(ctx, client, batch, question, analyzerEngine)
		if errors.Is(err, context.Canceled) {
			break
		}
		status := fmt.Sprintf("Reviewed %d/%d: %s", i+1, totalFiles, fileName)
		m.state.SetStatus(status)
		if progressCh != nil {
			progressCh <- status
		}
		if err != nil {
			allResponses = append(allResponses, fmt.Sprintf("=== %s ===\n%s", fileName, session.FormatResult("", "", err)))
		} else {
			allResponses = append(allResponses, fmt.Sprintf("=== %s ===\n%s", fileName, session.FormatResult(response.Response, response.ThinkingContent, nil)))
			fileTokens[fileName] = response.TokensUsed
			totalDuration += response.Duration
			if model == "" {
				model = response.Model
			}
		}
	}

	return &types.AnalysisResponse{
		Response:   strings.Join(allResponses, "\n\n"),
		Model:      model,
		FileTokens: fileTokens,
		Duration:   totalDuration,
	}, nil
}

func (m InteractiveModel) processConcurrentlyForInteractive(ctx context.Context, client *llm.OllamaClient, batches [][]*types.FileInfo, question string, analyzerEngine *analyzer.Analyzer, maxConcurrent int, progressCh chan string) (*types.AnalysisResponse, error) {
	totalFiles := len(batches)

	// Create file name mapping for tracking
	fileNames := make(map[int]string)
	for i, batch := range batches {
		fileNames[i+1] = batch[0].RelPath
	}

	// Create job and result channels
	jobs := make(chan batchJobInteractive, totalFiles)
	results := make(chan batchResultInteractive, totalFiles)

	// Start worker pool
	var wg sync.WaitGroup
	for w := 1; w <= maxConcurrent; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for job := range jobs {
				if err := ctx.Err(); err != nil {
					results <- batchResultInteractive{batchNum: job.batchNum, err: err}
					continue
				}
				if progressCh != nil && llm.IsThinkingModel(client.GetModel()) {
					progressCh <- fmt.Sprintf("Analyzing: %s", job.batch[0].RelPath)
				}
				response, err := m.processBatchForInteractive(ctx, client, job.batch, question, analyzerEngine)
				results <- batchResultInteractive{
					batchNum: job.batchNum,
					response: response,
					err:      err,
				}
			}
		}(w)
	}

	// Send jobs to workers
	for i, batch := range batches {
		jobs <- batchJobInteractive{
			batchNum: i + 1,
			batch:    batch,
		}
	}
	close(jobs)

	// Wait for all workers to finish in background
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	fileResults := make(map[int]*types.AnalysisResponse)
	fileTokens := make(map[string]int)
	var totalDuration time.Duration
	model := ""
	failedFiles := make(map[int]error)
	completed := 0

	for result := range results {
		if errors.Is(result.err, context.Canceled) {
			continue
		}
		completed++
		fileName := fileNames[result.batchNum]
		status := fmt.Sprintf("Reviewed %d/%d: %s", completed, totalFiles, fileName)
		m.state.SetStatus(status)
		if progressCh != nil {
			progressCh <- status
		}
		if result.err != nil {
			failedFiles[result.batchNum] = result.err
		} else {
			fileResults[result.batchNum] = result.response
			fileTokens[fileName] = result.response.TokensUsed
			totalDuration += result.response.Duration
			if model == "" {
				model = result.response.Model
			}
		}
	}

	// Aggregate results in order, including failed files
	var allResponses []string
	for i := 1; i <= totalFiles; i++ {
		fileName := fileNames[i]
		if response, ok := fileResults[i]; ok {
			// Successful file
			allResponses = append(allResponses, fmt.Sprintf("=== %s ===\n%s", fileName, session.FormatResult(response.Response, response.ThinkingContent, nil)))
		} else if err, failed := failedFiles[i]; failed {
			// Failed file - include error message
			allResponses = append(allResponses, fmt.Sprintf("=== %s ===\n%s", fileName, session.FormatResult("", "", err)))
		}
	}

	// Add summary of failures if any
	var responseText string
	if len(failedFiles) > 0 {
		responseText = fmt.Sprintf("⚠️  Warning: %d of %d files failed (see details below)\n\n", len(failedFiles), totalFiles)
		responseText += strings.Join(allResponses, "\n\n")
	} else {
		responseText = strings.Join(allResponses, "\n\n")
	}

	return &types.AnalysisResponse{
		Response:   responseText,
		Model:      model,
		FileTokens: fileTokens,
		Duration:   totalDuration,
	}, nil
}

func (m InteractiveModel) processBatchForInteractive(ctx context.Context, client *llm.OllamaClient, batch []*types.FileInfo, question string, analyzerEngine *analyzer.Analyzer) (response *types.AnalysisResponse, err error) {
	name := batch[0].RelPath
	m.state.FileStarted(name)
	defer func() {
		var body string
		if err != nil {
			body = session.FormatResult("", "", err)
		} else {
			body = session.FormatResult(response.Response, response.ThinkingContent, nil)
		}
		m.state.FileFinished(name, body, session.FormatSpeed(response))
	}()

	// Large files with multiple chunks are analyzed chunk-by-chunk to avoid sending
	// the entire extracted content (e.g. a long PDF) in a single oversized request.
	if len(batch) == 1 && analyzer.NeedsChunkedAnalysis(batch[0]) {
		return analyzerEngine.AnalyzeLargeFile(ctx, client, batch[0], question, m.cfg.LLM.Temperature)
	}

	content := analyzerEngine.PrepareForLLM(batch, m.cfg.Agent.TokenLimit)

	// Check if we have any actual content to analyze
	if len(content) < 100 {
		return nil, fmt.Errorf("no valid content to analyze after PrepareForLLM")
	}

	// For single file batches, add filename to question for clarity
	actualQuestion := question
	if len(batch) == 1 && batch[0] != nil {
		actualQuestion = fmt.Sprintf("Analyze the file '%s'. %s", batch[0].RelPath, question)
	}

	if llm.IsThinkingModel(client.GetModel()) {
		return client.AnalyzeThinkingWithContext(ctx, actualQuestion, content, m.cfg.LLM.Temperature)
	}
	return client.AnalyzeWithContext(ctx, actualQuestion, content, m.cfg.LLM.Temperature)
}

func isFileHeaderLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "===") && strings.HasSuffix(trimmed, "===") && len(trimmed) > 8
}

func (m InteractiveModel) wrapMessage(text string, width int) string {
	if width < 20 {
		width = 20
	}

	inputLines := strings.Split(text, "\n")
	var outputLines []string
	inCodeFence := false

	for i := 0; i < len(inputLines); i++ {
		inputLine := inputLines[i]
		trimmed := strings.TrimSpace(inputLine)

		if strings.HasPrefix(trimmed, "```") {
			inCodeFence = !inCodeFence
			outputLines = append(outputLines, inputLine)
			continue
		}

		if tableLines, consumed, ok := m.renderMarkdownTable(inputLines, i, width); ok {
			outputLines = append(outputLines, tableLines...)
			i += consumed - 1
			continue
		}

		if inCodeFence || trimmed == "" {
			outputLines = append(outputLines, inputLine)
			continue
		}

		outputLines = append(outputLines, wrapLine(inputLine, width)...)
	}

	return strings.Join(outputLines, "\n")
}

func (m InteractiveModel) renderMarkdownTable(lines []string, start, width int) ([]string, int, bool) {
	if start+1 >= len(lines) {
		return nil, 0, false
	}

	if !isLikelyTableRow(lines[start]) || !isMarkdownSeparatorRow(lines[start+1]) {
		return nil, 0, false
	}

	end := start + 2
	for end < len(lines) && isLikelyTableRow(lines[end]) {
		end++
	}

	bodyRows := lines[start+2 : end]
	if len(bodyRows) == 0 {
		return nil, 0, false
	}

	headers := parseMarkdownTableRow(lines[start])
	if len(headers) < 2 {
		return nil, 0, false
	}

	cols := len(headers)
	for i := range headers {
		headers[i] = strings.TrimSpace(headers[i])
		if headers[i] == "" {
			headers[i] = fmt.Sprintf("Column %d", i+1)
		}
	}

	rows := make([][]string, 0, len(bodyRows))
	for _, raw := range bodyRows {
		cells := normalizeCells(parseMarkdownTableRow(raw), cols)
		rows = append(rows, cells)
	}

	// Estimate whether a classic aligned table fits the viewport.
	tableWidth := 1
	colWidths := make([]int, cols)
	for i, h := range headers {
		colWidths[i] = len(h)
	}
	for _, row := range rows {
		for c := 0; c < cols; c++ {
			if len(row[c]) > colWidths[c] {
				colWidths[c] = len(row[c])
			}
		}
	}
	for _, w := range colWidths {
		tableWidth += w + 3
	}

	if tableWidth <= width {
		return renderAlignedTable(headers, rows, colWidths), end - start, true
	}

	return renderStackedTable(headers, rows, width), end - start, true
}

func isLikelyTableRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if strings.Count(trimmed, "|") < 1 {
		return false
	}
	return strings.HasPrefix(trimmed, "|") || strings.HasSuffix(trimmed, "|") || strings.Contains(trimmed, " | ")
}

func isMarkdownSeparatorRow(line string) bool {
	cells := parseMarkdownTableRow(line)
	if len(cells) < 2 {
		return false
	}
	for _, cell := range cells {
		part := strings.TrimSpace(cell)
		if part == "" || !strings.Contains(part, "-") {
			return false
		}
		for _, ch := range part {
			if ch != '-' && ch != ':' {
				return false
			}
		}
	}
	return true
}

func parseMarkdownTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "|") {
		trimmed = trimmed[1:]
	}
	if strings.HasSuffix(trimmed, "|") {
		trimmed = trimmed[:len(trimmed)-1]
	}

	parts := strings.Split(trimmed, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

func normalizeCells(cells []string, cols int) []string {
	if len(cells) >= cols {
		return cells[:cols]
	}
	normalized := make([]string, cols)
	copy(normalized, cells)
	return normalized
}

func renderAlignedTable(headers []string, rows [][]string, widths []int) []string {
	buildLine := func(cells []string) string {
		var b strings.Builder
		b.WriteString("|")
		for i, cell := range cells {
			pad := widths[i] - len(cell)
			if pad < 0 {
				pad = 0
			}
			b.WriteString(" ")
			b.WriteString(cell)
			b.WriteString(strings.Repeat(" ", pad))
			b.WriteString(" |")
		}
		return b.String()
	}

	divider := make([]string, len(widths))
	for i, w := range widths {
		divider[i] = strings.Repeat("-", max(3, w))
	}

	out := []string{buildLine(headers), buildLine(divider)}
	for _, row := range rows {
		out = append(out, buildLine(row))
	}
	return out
}

func renderStackedTable(headers []string, rows [][]string, width int) []string {
	out := make([]string, 0, len(rows)*4)
	out = append(out, "Table:")

	for i, row := range rows {
		out = append(out, fmt.Sprintf("- Row %d", i+1))
		for c, header := range headers {
			value := strings.TrimSpace(row[c])
			if value == "" {
				continue
			}
			line := fmt.Sprintf("  %s: %s", header, value)
			out = append(out, wrapLine(line, width)...)
		}
	}

	return out
}

func wrapLine(line string, width int) []string {
	if width < 20 {
		width = 20
	}

	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return []string{""}
	}

	words := strings.Fields(line)
	if len(words) == 0 {
		return []string{line}
	}

	var out []string
	var current strings.Builder

	for _, word := range words {
		if current.Len() == 0 {
			current.WriteString(word)
			continue
		}

		if current.Len()+1+len(word) <= width {
			current.WriteString(" ")
			current.WriteString(word)
			continue
		}

		out = append(out, current.String())
		current.Reset()
		current.WriteString(word)
	}

	if current.Len() > 0 {
		out = append(out, current.String())
	}

	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (m InteractiveModel) performRescan() tea.Cmd {
	directory := m.state.Directory()

	return func() tea.Msg {
		// Import needed here would cause circular dependency, so we duplicate the scan logic
		analyzer := analyzer.NewAnalyzer(m.cfg)
		filter, err := filter.NewFilter(m.cfg, directory)
		if err != nil {
			return rescanCompleteMsg{err: err}
		}
		validator := security.NewValidator()

		result := &types.ScanResult{
			RootPath: directory,
			Files:    make([]types.FileInfo, 0),
			Errors:   make([]types.ScanError, 0),
			Summary:  make(map[string]int),
		}

		visitedDirs := make(map[string]struct{})
		var filePaths []string

		var walk func(string, int)
		walk = func(current string, depth int) {
			info, err := os.Lstat(current)
			if err != nil {
				return
			}

			if info.Mode()&os.ModeSymlink != 0 {
				if !filter.ShouldFollowSymlink(current) {
					return
				}
				target, err := filepath.EvalSymlinks(current)
				if err != nil {
					return
				}
				targetAbs, _ := filepath.Abs(target)
				if _, seen := visitedDirs[targetAbs]; seen {
					return
				}
				info, err = os.Stat(targetAbs)
				if err != nil {
					return
				}
				current = targetAbs
			}

			if err := validator.ValidatePath(current); err != nil {
				return
			}

			if info.IsDir() {
				if !filter.IsWithinDepthLimit(depth) {
					return
				}
				absDir, _ := filepath.Abs(current)
				visitedDirs[absDir] = struct{}{}
				entries, err := os.ReadDir(current)
				if err != nil {
					return
				}
				for _, entry := range entries {
					childPath := filepath.Join(current, entry.Name())
					walk(childPath, depth+1)
				}
				return
			}

			if !filter.ShouldInclude(current, info) {
				result.FilteredFiles++
				return
			}

			filePaths = append(filePaths, current)
			result.TotalFiles++
			result.TotalSize += info.Size()
		}

		walk(directory, 0)

		fileInfos, errors := analyzer.AnalyzeFiles(filePaths, directory)
		for i, fileInfo := range fileInfos {
			if errors[i] == nil && fileInfo != nil {
				result.Files = append(result.Files, *fileInfo)
				result.Summary[string(fileInfo.Type)]++
				result.Summary[string(fileInfo.Category)]++
			}
		}

		return rescanCompleteMsg{scanResult: result}
	}
}
