package analyzer

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"local-agent/config"
	"local-agent/llm"
	"local-agent/security"
	"local-agent/types"
)

// Analyzer orchestrates file analysis
type Analyzer struct {
	config    *config.Config
	detector  *Detector
	chunker   *Chunker
	validator *security.Validator
	tokenizer *llm.Tokenizer
}

func (a *Analyzer) readContentByType(path string, fileType types.FileType) (string, error) {
	switch fileType {
	case types.TypePDF:
		return a.detector.ReadPDFContent(path)
	case types.TypeDOC:
		return a.detector.ReadDOCContent(path)
	case types.TypeDOCX:
		return a.detector.ReadDOCXContent(path)
	case types.TypePPTX:
		return a.detector.ReadPPTXContent(path)
	case types.TypePCAP:
		return a.detector.ReadPCAPContent(path)
	default:
		return a.detector.ReadContent(path, 0)
	}
}

// NewAnalyzer creates a new file analyzer
func NewAnalyzer(cfg *config.Config) *Analyzer {
	return &Analyzer{
		config:    cfg,
		detector:  NewDetector(),
		chunker:   NewChunker(&cfg.Chunking),
		validator: security.NewValidator(),
		tokenizer: llm.NewTokenizer(),
	}
}

// AnalyzeFile performs complete analysis on a single file
func (a *Analyzer) AnalyzeFile(path string, rootPath string) (*types.FileInfo, error) {
	// Detect file metadata
	info, err := a.detector.DetectFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to detect file: %w", err)
	}

	// Mark obviously sensitive paths early
	if a.config.Security.DetectSecrets && a.validator.DetectSensitiveFile(path) {
		info.IsSensitive = true
	}

	// Calculate relative path
	relPath, err := filepath.Rel(rootPath, path)
	if err != nil {
		relPath = path
	}
	info.RelPath = relPath

	// Skip if not readable
	if !info.IsReadable {
		return info, nil
	}

	// Skip if too large
	if info.Size > int64(a.config.Agent.MaxFileSizeBytes) {
		return info, nil
	}

	// Read content based on category
	switch info.Category {
	case types.CategorySmall:
		// Read full content
		content, err := a.readContentByType(path, info.Type)

		if err != nil {
			return info, fmt.Errorf("failed to read content: %w", err)
		}
		info.Content = content
		info.TokenCount = a.tokenizer.EstimateTokensSimple(content)
		a.flagViolations(info, content)

	case types.CategoryMedium:
		// Read full content but prepare for chunking
		content, err := a.readContentByType(path, info.Type)

		if err != nil {
			return info, fmt.Errorf("failed to read content: %w", err)
		}
		info.Content = content
		info.TokenCount = a.tokenizer.EstimateTokensSimple(content)

		// Generate summary
		info.Summary = a.generateSummary(info)
		a.flagViolations(info, content)

	case types.CategoryLarge:
		// Skip large file content if token limit is too low
		if a.config.Agent.TokenLimit < 8000 {
			info.Summary = fmt.Sprintf("Large file skipped (AGENT_TOKEN_LIMIT=%d < 8000 required)", a.config.Agent.TokenLimit)
			return info, nil
		}

		// Read full content for analysis
		content, err := a.readContentByType(path, info.Type)

		if err != nil {
			return info, fmt.Errorf("failed to read content: %w", err)
		}
		info.Content = content

		// Generate summary
		info.Summary = a.generateSummary(info)

		// For formats requiring extraction (PDF/DOC/DOCX/PCAP), chunk extracted text; for others chunk raw file
		var chunks []types.FileChunk
		if info.Type == types.TypePDF || info.Type == types.TypeDOC || info.Type == types.TypeDOCX || info.Type == types.TypePCAP {
			chunks, err = a.chunker.ChunkContent(content)
		} else {
			chunks, err = a.chunker.ChunkFile(path)
		}
		if err != nil {
			return info, fmt.Errorf("failed to chunk file: %w", err)
		}
		info.Chunks = chunks

		// Calculate total tokens from content
		info.TokenCount = a.tokenizer.EstimateTokensSimple(content)
		a.flagViolations(info, content)
	}

	return info, nil
}

// AnalyzeFiles analyzes multiple files concurrently
func (a *Analyzer) AnalyzeFiles(paths []string, rootPath string) ([]*types.FileInfo, []error) {
	var wg sync.WaitGroup
	results := make([]*types.FileInfo, len(paths))
	errors := make([]error, len(paths))

	// Create semaphore for concurrent limit
	sem := make(chan struct{}, a.config.Agent.ConcurrentFiles)

	for i, path := range paths {
		wg.Add(1)
		go func(idx int, p string) {
			defer wg.Done()

			// Acquire semaphore
			sem <- struct{}{}
			defer func() { <-sem }()

			info, err := a.AnalyzeFile(p, rootPath)
			results[idx] = info
			errors[idx] = err
		}(i, path)
	}

	wg.Wait()
	return results, errors
}

// generateSummary creates a summary for a file
func (a *Analyzer) generateSummary(info *types.FileInfo) string {
	var parts []string

	// Add file type information
	parts = append(parts, fmt.Sprintf("File: %s", info.RelPath))
	parts = append(parts, fmt.Sprintf("Type: %s", info.Type))
	parts = append(parts, fmt.Sprintf("Size: %s", formatFileSize(info.Size)))

	// Add language/extension
	if info.Extension != "" {
		parts = append(parts, fmt.Sprintf("Extension: %s", info.Extension))
	}

	// Try to detect language
	lang := detectLanguage(info.Extension)
	if lang != "" {
		parts = append(parts, fmt.Sprintf("Language: %s", lang))
	}

	// Add line count if text file
	if info.Type == types.TypeText && info.Content != "" {
		lineCount := strings.Count(info.Content, "\n") + 1
		parts = append(parts, fmt.Sprintf("Lines: %d", lineCount))
	}

	// Add chunk information for large files
	if len(info.Chunks) > 0 {
		parts = append(parts, fmt.Sprintf("Chunks: %d", len(info.Chunks)))
	}

	return strings.Join(parts, " | ")
}

// PrepareForLLM prepares file content for sending to LLM
// Enforces maxTokens limit by including files until limit is reached
func (a *Analyzer) PrepareForLLM(files []*types.FileInfo, maxTokens int) string {
	var builder strings.Builder

	// Redact sensitive content before sending to LLM
	sanitize := func(text string) string {
		if a.validator == nil {
			return text
		}
		return a.validator.SanitizeContent(text)
	}

	// Determine which files can fit within token limit
	var includedFiles []*types.FileInfo
	var skippedFiles []*types.FileInfo
	currentTokens := 0

	for _, file := range files {
		if file == nil || !file.IsReadable || file.IsSensitive {
			continue
		}

		// Skip files that exceed token limit entirely
		if file.TokenCount > maxTokens {
			skippedFiles = append(skippedFiles, file)
			continue
		}

		// Stop if adding this file would exceed limit (unless it's the first file)
		if currentTokens+file.TokenCount > maxTokens && len(includedFiles) > 0 {
			break
		}

		includedFiles = append(includedFiles, file)
		currentTokens += file.TokenCount
	}

	// Add summary header
	builder.WriteString("# Project Files Summary\n\n")
	builder.WriteString(fmt.Sprintf("Total files to analyze: %d\n\n", len(includedFiles)))
	if len(skippedFiles) > 0 {
		builder.WriteString(fmt.Sprintf("⚠️  Skipped %d files (exceed token limit)\n\n", len(skippedFiles)))
	}
	builder.WriteString("## File List:\n")
	for _, file := range includedFiles {
		builder.WriteString(fmt.Sprintf("- %s\n", file.RelPath))
	}
	builder.WriteString("\n---\n\n")
	builder.WriteString("## File Contents:\n\n")

	// Add content for included files only
	for _, file := range includedFiles {
		// Add file header
		builder.WriteString(fmt.Sprintf("### File: %s\n", file.RelPath))

		// Skip sensitive files
		if file.IsSensitive {
			builder.WriteString("[SENSITIVE FILE - SKIPPED]\n\n")
			continue
		}

		// Add content based on category
		switch file.Category {
		case types.CategorySmall, types.CategoryMedium:
			if file.Content != "" {
				safeContent := sanitize(file.Content)
				builder.WriteString(fmt.Sprintf("```%s\n%s\n```\n\n", getLanguageIdentifier(file.Extension), safeContent))
			} else {
				builder.WriteString("[Empty file]\n\n")
			}

		case types.CategoryLarge:
			// For single file analysis, include full content
			if len(includedFiles) == 1 && file.Content != "" {
				safeContent := sanitize(file.Content)
				builder.WriteString(fmt.Sprintf("```%s\n%s\n```\n\n", getLanguageIdentifier(file.Extension), safeContent))
			} else {
				// For multi-file batches, show summary and first chunk
				builder.WriteString(fmt.Sprintf("[Large file - %s]\n", file.Summary))
				if len(file.Chunks) > 0 && file.Chunks[0].Content != "" {
					safeContent := sanitize(file.Chunks[0].Content)
					builder.WriteString(fmt.Sprintf("\n**Preview (Chunk 1/%d):**\n```%s\n%s\n```\n",
						len(file.Chunks), getLanguageIdentifier(file.Extension), safeContent))
				}
			}
			builder.WriteString("\n")
		}
	}

	return builder.String()
}

// NeedsChunkedAnalysis reports whether a file should be analyzed chunk-by-chunk
// instead of sending its full extracted content in a single request. This avoids
// oversized requests that upstream proxies/gateways may reject or time out.
func NeedsChunkedAnalysis(file *types.FileInfo) bool {
	return file != nil && file.Category == types.CategoryLarge && len(file.Chunks) > 1
}

// AnalyzeLargeFile analyzes a large file's chunks individually (rather than sending
// the full extracted content in one request) and combines the per-chunk answers into
// a single response.
func (a *Analyzer) AnalyzeLargeFile(ctx context.Context, client *llm.OllamaClient, file *types.FileInfo, task string, temperature float64) (*types.AnalysisResponse, error) {
	if file == nil || len(file.Chunks) == 0 {
		return nil, fmt.Errorf("file has no chunks to analyze")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sanitize := func(text string) string {
		if a.validator == nil {
			return text
		}
		return a.validator.SanitizeContent(text)
	}

	isThinking := llm.IsThinkingModel(client.GetModel())
	total := len(file.Chunks)

	var chunkAnswers []string
	var thinkingParts []string
	var totalTokens, outputTokens int
	var totalDuration, outputDuration time.Duration
	model := ""

	for _, chunk := range file.Chunks {
		content := fmt.Sprintf("File: %s (Part %d/%d, Lines %d-%d)\n\n```%s\n%s\n```",
			file.RelPath, chunk.Index+1, total, chunk.StartLine, chunk.EndLine,
			getLanguageIdentifier(file.Extension), sanitize(chunk.Content))

		chunkTask := fmt.Sprintf("Analyze part %d/%d of the file '%s'. %s", chunk.Index+1, total, file.RelPath, task)

		var resp *types.AnalysisResponse
		var err error
		if isThinking {
			resp, err = client.AnalyzeThinkingWithContext(ctx, chunkTask, content, temperature)
		} else {
			resp, err = client.AnalyzeWithContext(ctx, chunkTask, content, temperature)
		}
		if err != nil {
			return nil, fmt.Errorf("part %d/%d failed: %w", chunk.Index+1, total, err)
		}

		chunkAnswers = append(chunkAnswers, fmt.Sprintf("**Part %d/%d (lines %d-%d):**\n%s",
			chunk.Index+1, total, chunk.StartLine, chunk.EndLine, strings.TrimSpace(resp.Response)))
		if resp.ThinkingContent != "" {
			thinkingParts = append(thinkingParts, resp.ThinkingContent)
		}
		totalTokens += resp.TokensUsed
		totalDuration += resp.Duration
		outputTokens += resp.OutputTokens
		outputDuration += resp.OutputDuration
		if model == "" {
			model = resp.Model
		}
	}

	return &types.AnalysisResponse{
		Response:        strings.Join(chunkAnswers, "\n\n"),
		ThinkingContent: strings.Join(thinkingParts, "\n\n"),
		Model:           model,
		TokensUsed:      totalTokens,
		Duration:        totalDuration,
		OutputTokens:    outputTokens,
		OutputDuration:  outputDuration,
	}, nil
}

func (a *Analyzer) flagViolations(info *types.FileInfo, content string) {
	if a.validator == nil || info == nil || !a.config.Security.DetectSecrets {
		return
	}

	// Detect secrets and PII
	violations := a.validator.ScanForSecrets(content, info.Path)
	violations = append(violations, a.validator.ScanForPII(content, info.Path)...)

	if len(violations) > 0 {
		info.IsSensitive = true
		info.Violations = append(info.Violations, violations...)
	}
}

// Helper functions

func formatFileSize(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(size)/float64(div), "KMGTPE"[exp])
}

func detectLanguage(ext string) string {
	languages := map[string]string{
		".go":     "Go",
		".py":     "Python",
		".js":     "JavaScript",
		".ts":     "TypeScript",
		".java":   "Java",
		".c":      "C",
		".cpp":    "C++",
		".h":      "C/C++ Header",
		".rs":     "Rust",
		".rb":     "Ruby",
		".php":    "PHP",
		".swift":  "Swift",
		".kt":     "Kotlin",
		".scala":  "Scala",
		".sh":     "Shell",
		".sql":    "SQL",
		".doc":    "Word Document",
		".docx":   "Word Document",
		".pcap":   "Network Capture",
		".pcapng": "Network Capture",
		".cap":    "Network Capture",
	}

	return languages[ext]
}

func getLanguageIdentifier(ext string) string {
	identifiers := map[string]string{
		".go":     "go",
		".py":     "python",
		".js":     "javascript",
		".ts":     "typescript",
		".java":   "java",
		".c":      "c",
		".cpp":    "cpp",
		".rs":     "rust",
		".rb":     "ruby",
		".php":    "php",
		".sh":     "bash",
		".sql":    "sql",
		".md":     "markdown",
		".json":   "json",
		".yaml":   "yaml",
		".yml":    "yaml",
		".xml":    "xml",
		".doc":    "text",
		".docx":   "text",
		".pcap":   "text",
		".pcapng": "text",
		".cap":    "text",
	}

	if id, ok := identifiers[ext]; ok {
		return id
	}
	return ""
}
