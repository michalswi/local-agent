// Package session holds the interactive-mode state shared by the terminal and web UIs.
package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"local-agent/config"
	"local-agent/llm"
	"local-agent/types"
)

// ErrBusy is returned when an analysis is started while another one is running.
var ErrBusy = errors.New("analysis is already running")

// Message is one entry of the conversation history.
type Message struct {
	Role          string    `json:"role"` // "user" or "assistant"
	Content       string    `json:"content"`
	Timestamp     time.Time `json:"timestamp"`
	ReviewSummary string    `json:"reviewSummary,omitempty"`
	Details       string    `json:"-"` // terminal-only footer (token usage, timing)

	FileSpeeds map[string]string `json:"fileSpeeds,omitempty"` // file name → generation speed
}

// FileResult is the answer for one file of the current run.
type FileResult struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	Speed   string `json:"speed,omitempty"`
}

// Progress is the live state of the current run.
type Progress struct {
	Active     map[string]int64  `json:"active"` // name → Unix start ms
	Done       map[string]string `json:"done"`   // name → elapsed string
	Results    []FileResult      `json:"results"`
	StatusText string            `json:"statusText"`
	RunStartMs int64             `json:"runStartMs"`
}

// State is safe for concurrent use.
type State struct {
	cfg *config.Config

	mu        sync.RWMutex
	client    *llm.OllamaClient
	directory string
	scan      *types.ScanResult
	focus     string
	messages  []Message
	revision  uint64
	cancel    context.CancelFunc // non-nil while a run is active
	progress  Progress
	listeners []chan struct{}
}

// New creates the shared state. The welcome message survives ClearMessages.
func New(cfg *config.Config, client *llm.OllamaClient, directory string, scan *types.ScanResult, focus, welcome string) *State {
	return &State{
		cfg:       cfg,
		client:    client,
		directory: directory,
		scan:      scan,
		focus:     focus,
		messages:  []Message{{Role: "assistant", Content: welcome, Timestamp: time.Now()}},
	}
}

// Subscribe returns a channel that receives a signal after the state changes.
// Signals are coalesced while the subscriber is busy.
func (s *State) Subscribe() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan struct{}, 1)
	s.listeners = append(s.listeners, ch)
	return ch
}

func (s *State) notifyLocked() {
	for _, ch := range s.listeners {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Append adds a message to the history and returns it.
func (s *State) Append(msg Message) Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}
	s.messages = append(s.messages, msg)
	s.revision++
	s.notifyLocked()
	return msg
}

// Reply appends an assistant message.
func (s *State) Reply(content string) Message {
	return s.Append(Message{Role: "assistant", Content: content})
}

// ClearMessages drops the history except for the welcome message.
func (s *State) ClearMessages() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = s.messages[:1:1]
	s.revision++
	s.notifyLocked()
}

func (s *State) Messages() []Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.messages)
}

// Revision changes whenever the history does.
func (s *State) Revision() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

func (s *State) Directory() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.directory
}

// ScanResult returns the current scan. It is replaced on rescan, never mutated.
func (s *State) ScanResult() *types.ScanResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.scan
}

func (s *State) Focus() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.focus
}

func (s *State) Client() *llm.OllamaClient {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.client
}

func (s *State) Model() string {
	return s.Client().GetModel()
}

// SetModel switches both UIs to a new model and returns the previous one.
func (s *State) SetModel(model string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.client.GetModel()
	s.cfg.LLM.Model = model
	s.replaceClientLocked(model)
	return old
}

// ThinkingEnabled reports whether reasoning is allowed; Client().Thinking()
// tells whether the current model is explicitly asked for it.
func (s *State) ThinkingEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.cfg.LLM.NoThink
}

// SetThinking turns reasoning on or off for both UIs, starting with the next run.
func (s *State) SetThinking(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.LLM.NoThink = !enabled
	s.replaceClientLocked(s.client.GetModel())
}

func (s *State) replaceClientLocked(model string) {
	s.client = llm.NewOllamaClient(s.cfg.LLM.Endpoint, model, s.cfg.LLM.Timeout, s.cfg.LLM.CACert, s.cfg.LLM.InsecureSkipVerify, s.cfg.LLM.NoThink)
	s.notifyLocked()
}

// SetScan installs a new scan of directory. A focused file that is no longer part
// of it is unfocused and returned.
func (s *State) SetScan(directory string, scan *types.ScanResult) (droppedFocus string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.directory = directory
	s.scan = scan
	if s.focus != "" && s.focusedIndexLocked() < 0 {
		droppedFocus, s.focus = s.focus, ""
	}
	s.notifyLocked()
	return droppedFocus
}

// SetFocus focuses the scanned file matching query: a relative path, or a bare
// file name that is unique. The focus is unchanged if nothing matches.
func (s *State) SetFocus(query string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := normalizePath(query)
	var exact string
	var byName []string
	for _, file := range s.scan.Files {
		if normalizePath(file.RelPath) == target {
			exact = file.RelPath
			break
		}
		if strings.EqualFold(filepath.Base(file.RelPath), target) {
			byName = append(byName, file.RelPath)
		}
	}

	switch {
	case exact != "":
		s.focus = exact
	case len(byName) == 1:
		s.focus = byName[0]
	case len(byName) > 1:
		return "", fmt.Errorf("⚠️  Multiple files match %q:\n   %s\nPlease provide a more specific path.", query, strings.Join(byName, "\n   "))
	default:
		return "", fmt.Errorf("⚠️  Could not find a file matching %q. Use 'files' to list available files.", query)
	}

	s.notifyLocked()
	return s.focus, nil
}

// ClearFocus removes the focus and returns the previously focused file.
func (s *State) ClearFocus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.focus
	s.focus = ""
	s.notifyLocked()
	return old
}

func (s *State) focusedIndexLocked() int {
	target := normalizePath(s.focus)
	for i := range s.scan.Files {
		if normalizePath(s.scan.Files[i].RelPath) == target {
			return i
		}
	}
	return -1
}

// ActiveFiles returns the files a question applies to.
func (s *State) ActiveFiles() []*types.FileInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.focus != "" {
		if i := s.focusedIndexLocked(); i >= 0 {
			return []*types.FileInfo{&s.scan.Files[i]}
		}
		return nil
	}

	files := make([]*types.FileInfo, len(s.scan.Files))
	for i := range s.scan.Files {
		files[i] = &s.scan.Files[i]
	}
	return files
}

// BeginRun reserves the single analysis slot. The caller must call finish.
// The context is cancelled by Stop.
func (s *State) BeginRun() (ctx context.Context, finish func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancel != nil {
		return nil, nil, ErrBusy
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.progress = Progress{
		Active:     make(map[string]int64),
		Done:       make(map[string]string),
		RunStartMs: time.Now().UnixMilli(),
	}
	s.notifyLocked()

	finish = sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		cancel()
		s.cancel = nil
		s.notifyLocked()
	})
	return ctx, finish, nil
}

// Stop cancels the active run, if any.
func (s *State) Stop() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cancel == nil {
		return false
	}
	s.cancel()
	return true
}

func (s *State) Running() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cancel != nil
}

func (s *State) FileStarted(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress.Active[name] = time.Now().UnixMilli()
	s.notifyLocked()
}

// FileFinished records a file of the current run and returns its elapsed time.
// An empty content means there is no result to show.
func (s *State) FileFinished(name, content, speed string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var elapsed time.Duration
	if start, ok := s.progress.Active[name]; ok {
		elapsed = time.Since(time.UnixMilli(start))
	}
	elapsedStr := fmt.Sprintf("%.2fs", elapsed.Seconds())
	delete(s.progress.Active, name)
	s.progress.Done[name] = elapsedStr
	if content != "" {
		s.progress.Results = append(s.progress.Results, FileResult{Name: name, Content: content, Speed: speed})
	}
	s.notifyLocked()
	return elapsedStr
}

func (s *State) SetStatus(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress.StatusText = text
	s.notifyLocked()
}

// Progress returns a copy of the current run's progress.
func (s *State) Progress() Progress {
	s.mu.RLock()
	defer s.mu.RUnlock()

	p := s.progress
	p.Active = maps.Clone(p.Active)
	p.Done = maps.Clone(p.Done)
	p.Results = slices.Clone(p.Results)
	return p
}

// FileSpeeds returns the generation speed of each file of the current run.
func (s *State) FileSpeeds() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	speeds := make(map[string]string)
	for _, result := range s.progress.Results {
		if result.Speed != "" {
			speeds[result.Name] = result.Speed
		}
	}
	return speeds
}

// FormatSpeed renders the generation speed of an answer. It is empty when Ollama
// reported no timing.
func FormatSpeed(resp *types.AnalysisResponse) string {
	if resp == nil || resp.OutputTokens <= 0 || resp.OutputDuration <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f tok/s", float64(resp.OutputTokens)/resp.OutputDuration.Seconds())
}

// FormatResult renders one file's answer. It is empty for a cancelled request.
func FormatResult(response, thinking string, err error) string {
	if errors.Is(err, context.Canceled) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("⚠️  FAILED: %v", err)
	}
	body := strings.TrimSpace(response)
	if thinking != "" {
		body = "[reasoning]\n" + strings.TrimSpace(thinking) + "\n[/reasoning]\n" + body
	}
	return body
}

func normalizePath(p string) string {
	if p == "" {
		return ""
	}
	clean := filepath.Clean(strings.ReplaceAll(p, "\\", string(filepath.Separator)))
	return filepath.ToSlash(clean)
}
