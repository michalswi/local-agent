<div align="center">

<img src="./img/local-agent.png" alt="logo" width="120">

# ai-powered analysis tool

[![stars](https://img.shields.io/github/stars/michalswi/local-agent?style=for-the-badge&color=353535)](https://github.com/michalswi/local-agent)
[![forks](https://img.shields.io/github/forks/michalswi/local-agent?style=for-the-badge&color=353535)](https://github.com/michalswi/local-agent/fork)
[![releases](https://img.shields.io/github/v/release/michalswi/local-agent?style=for-the-badge&color=353535)](https://github.com/michalswi/local-agent/releases)

**local-agent** is a Go-based CLI to scan, analyze, and chat with your code, documents, and files using local Ollama models. No data leaves your machine.

</div>


## ✨ Features

- 🔍 Smart file scanning
- 💬 Interactive mode (terminal UI + web UI at localhost:5050, configurable via `--ui-port`) with live rescan capability
- 🔒 Optional HTTPS for the Web UI via `--https <cert.pem>`
- ⚡ Concurrent batch processing for large projects
- 🔒 Privacy-first - all processing happens locally
- 🌐 Remote Ollama support via `--host` flag (e.g., `--host 192.168.1.100:11434`) or `OLLAMA_URL` (e.g., `OLLAMA_URL=https://ollama.example.com`), with `OLLAMA_CA_CERT`/`OLLAMA_INSECURE_SKIP_VERIFY` for HTTPS endpoints
- 📦 Standalone binary with embedded assets - no external dependencies
- 📊 PCAP file analysis - parse and analyze network traffic captures (.pcap, .pcapng, .cap)
- 📄 PDF file analysis - extract and analyze text from PDF files up to 10MB (requires `AGENT_TOKEN_LIMIT >= 8000`)
- 📄 DOC/DOCX file analysis - extract and analyze text from Word documents (.doc, .docx) up to 10MB (requires `AGENT_TOKEN_LIMIT >= 8000` for large files)

## 🚀 Quick Start

**Prerequisites:** Install and configure Ollama (see [Ollama Setup](#-ollama-setup) for recommended settings)

```bash
# Build
make build

# Standard analysis
./local-agent -dir ./myproject -task "find security issues"

# Interactive mode
./local-agent -dir ./myproject --interactive

# Connect to remote Ollama instance
./local-agent -dir ./myproject --host 192.168.1.100:11434 --interactive

# Use a custom Web UI port (default is 5050)
./local-agent -dir ./myproject --interactive --ui-port 8080

# Serve the Web UI over HTTPS (cert.pem must contain both certificate and private key)
./local-agent -dir ./myproject --interactive --https ./cert.pem

# Other commands
./local-agent --health         # Check LLM connection
./local-agent --list-models    # Show available models
```

Once you got familiar with [Ollama Setup](#-ollama-setup) you might try:
```bash
OLLAMA_NUM_PARALLEL=5 ollama serve

AGENT_CONCURRENT_FILES=5 ./local-agent -dir (...)

AGENT_CONCURRENT_FILES=5 ./local-agent --dir (...) --interactive
```

## 📋 Usage

### Standard Mode
```bash
./local-agent -dir . -task "give a one-line description of this file in format <filename>:<description>"

./local-agent -dir <full_path_to_dir> -task <prompt> --model codellama

./local-agent --focus ./cmd/main.go -task "review this file"

# Analyze PCAP files
./local-agent --focus /path/to/capture.pcap -task "summarize network traffic patterns"

# Connect to remote Ollama instance
./local-agent -dir . -task "analyze" --host 192.168.1.100:11434
./local-agent -dir . --interactive --host ollama.example.com:8080
```

### Interactive Mode
```bash
./local-agent -dir . --interactive

./local-agent -dir <full_path_to_dir> --interactive
```

**Web UI:** Opens automatically at http://localhost:5050 by default — use `--ui-port <port>` to change it, or `--https <cert.pem>` to serve it over HTTPS instead (the PEM file must contain both the certificate and private key) — see [API.md](API.md) for the full REST API reference.

The Web UI listens on the loopback interface only and rejects requests for other host names or from other websites. To reach it from another machine, use an SSH tunnel (`ssh -L 5050:127.0.0.1:5050 <host>`).

The terminal and Web UI share one session: conversation history, model, focus, directory, scan results and the running analysis. Only one analysis runs at a time, and each file's answer appears in the Web UI as soon as it is ready.

**Commands:** `help`, `model <name>`, `rescan`, `stats`, `files`, `focus <path>`, `clear`, `quit`

**Navigation:** `↑/↓` scroll, `Enter` send

**Focus:** `focus <filename>` limits analysis to a single scanned file until you run `focus clear`.

**Session Prompt:** In Web UI, open the collapsible **Session Prompt** panel to add optional instructions applied to every request in the current interactive session. Use **Apply** to enable or **Clear** to disable; it is not persisted after the session ends.

**Review summary (Web UI):** After every multi-file analysis a summary line appears in the chat, e.g. `✓ 4 files reviewed · 4m 18s wall · 8m 53s LLM`. Hover it for details.
- **Wall time** — real-world elapsed time from when you pressed Send until the answer arrived. This drops when files are processed concurrently.
- **LLM time** — sum of each file's individual LLM duration, added up regardless of whether files ran sequentially or in parallel. It reflects total model compute, not clock time, so it doesn't shrink with concurrency (e.g. 4 files running in parallel, each taking 2 min, still add up to 8 min LLM time even though wall time is only ~2 min).

**Tokens per second:** each file's header shows its generation speed (e.g. `23.4 tok/s`): output tokens divided by generation time, as reported by Ollama. Large files are averaged over their parts. With concurrent files, each value is that request's own speed.

**Web UI input:** `Enter` sends and `Shift+Enter` adds a new line. `↑`/`↓` walk through earlier questions once the cursor is at the start of the text. A multi-line message is always treated as a question, never as a command.

**Thinking button:** In Web UI, click **🧠 thinking** in the header to turn reasoning on or off for both UIs, starting with the next question. It shows `on`, `off`, or `auto` when the model's own default applies.

**Dir button:** In Web UI, click **Dir** (next to Stop) to change the working directory at runtime — overrides the `--dir` flag. The directory is rescanned immediately and the file count updates in the header.

**Clear button:** In Web UI, click **Clear** (next to Dir) to delete all visible chat messages, after a confirmation prompt.


## 🧠 Thinking / Reasoning

Thinking is **on by default** for thinking models, in both standard and interactive mode. The app requests it explicitly for Gemma4 and Qwen3.5; for other models Ollama's own default applies. Interactive mode shows the reasoning in a collapsible block, while standard mode prints only the answer.

Use `--no-think` to disable it from the start, including after `model <name>` switches. In interactive mode the Web UI's thinking button can change it at runtime. Answers are usually faster without it.

```bash
./local-agent -dir ./myproject -task "find security issues" --no-think
./local-agent -dir ./myproject --interactive --no-think
```

## 🔧 Ollama Setup

Connect to a remote or HTTPS-secured Ollama instance via environment variables (as an alternative to `--host`):

| Variable | Description |
|---|---|
| `OLLAMA_URL` | Full Ollama endpoint URL, e.g. `https://ollama.example.com` (default `http://localhost:11434`) |
| `OLLAMA_CA_CERT` | Path to a PEM file with a CA certificate to trust, for self-signed/private-CA HTTPS endpoints |
| `OLLAMA_INSECURE_SKIP_VERIFY` | Set to `true` to disable TLS certificate validation (testing only; takes precedence over `OLLAMA_CA_CERT`) |

```bash
# Install & start
curl https://ollama.ai/install.sh | sh


## Start ollama with recommended settings:
# match OLLAMA_CONTEXT_LENGTH with your AGENT_TOKEN_LIMIT
# match OLLAMA_NUM_PARALLEL with your AGENT_CONCURRENT_FILES
OLLAMA_CONTEXT_LENGTH=32768 OLLAMA_NUM_PARALLEL=10 ollama serve

# Set token limit and concurrent files
# AGENT_TOKEN_LIMIT >= 8000 is required to analyze large files (>100KB), including PDFs
# AGENT_CONCURRENT_FILES controls how many files are sent to Ollama in parallel.
# Each file is sent as a separate LLM request — AGENT_CONCURRENT_FILES=4 means
# 4 requests run simultaneously, not 4 files in one request.
AGENT_TOKEN_LIMIT=30000 AGENT_CONCURRENT_FILES=10 ./local-agent -dir . -task "..."
AGENT_TOKEN_LIMIT=30000 AGENT_CONCURRENT_FILES=10 ./local-agent -dir . --interactive


## OR
# use defaults (context=4096, parallel=1)
# Note: with default AGENT_TOKEN_LIMIT=4000, large files (>100KB) are skipped
ollama serve

# AGENT_TOKEN_LIMIT=4000
# AGENT_CONCURRENT_FILES=1
./local-agent -dir . -task "..."
./local-agent -dir . --interactive
```

## 📁 File Filtering

Default filters in [config/config.go](config/config.go): supports common source files (`.go`, `.js`, `.py`, etc.), configs (`.yaml`, `.json`), and docs (`.pdf`, `.doc`, `.docx`, `.pptx`, `.md`, `.txt`). Excludes `node_modules`, `.git`, `.env*`, build artifacts.

See [examples/](examples/) directory for sample configuration files:
- [config.yaml](examples/config.yaml) - Full configuration example with comments
- [.agentignore](examples/.agentignore) - Custom ignore patterns example

Customize in `.agent/config.yaml`:
```yaml
filters:
  respect_gitignore: true
  deny_patterns: ["node_modules/**", "*.log"]
  allow_patterns: ["*.go", "*.js"]  # If set, only these are included
```

### Configuration File

Create `.agent/config.yaml`:

```yaml
agent:
  token_limit: 8000     # Max tokens per request 
                        # (adjust based on OLLAMA_CONTEXT_LENGTH)
  concurrent_files: 10  # Number of concurrent batch requests to Ollama
                        # (adjust based on OLLAMA_NUM_PARALLEL)

llm:
  provider: "ollama"
  endpoint: "http://localhost:11434"
  model: "wizardlm2:7b"   # or codellama, mistral, etc.
  temperature: 0.1

filters:
  respect_gitignore: true
  deny_patterns:
    - "node_modules/**"
    - ".git/**"
    - "*.log"
  allow_patterns:
    - "*.go"
    - "*.js"
    - "*.md"

security:
  detect_secrets: false   # Disabled by default
  skip_binaries: true
  follow_symlinks: false
  max_depth: 20
```

**Increase token limit for local LLMs:**
```yaml
agent:
  token_limit: 32000  # (default is 4000)
  # Verify model's context window size and set accordingly
  # Note: token_limit >= 8000 is required to analyze large files (>100KB)
  # This includes PDF files (up to 10MB) and other large documents
```

**Speed up analysis with concurrent processing:**
```yaml
agent:
  concurrent_files: 10  # Number of concurrent batch requests (default is 1)
  # Set to 1 for sequential processing (OLLAMA_NUM_PARALLEL related)
  # Higher values = faster but more resource usage
```
- **1**: Sequential processing (safest, lowest resource usage)
- **2-4**: Light concurrency (good for laptops or low-resource systems)
- **5-10**: Balanced (recommended for most systems)
- **15-20**: Aggressive (requires powerful machine and Ollama parallel support)

**Adjust temperature for different tasks:**
```yaml
llm:
  temperature: 0.5  # default
```
- **0.0-0.3**: Best for code analysis, security audits, bug finding (deterministic)
- **0.4-0.7**: Good for documentation, explanations, suggestions (balanced)

**Customize the system prompt:**

The LLM's behavior is driven by [`llm/prompts/system.md`](llm/prompts/system.md). It sets the agent's tone, response style, and rules (e.g., "answer only from provided files", how to format code blocks, how to handle search tasks). Edit this file to change how the model responds to queries.

## 📝 Session Logs

After each run, a session log is saved to `~/.local-agent/` as a timestamped JSON file (e.g., `local-agent-20260424-114914.json`).

Each session log contains:

| Field | Description |
|---|---|
| `timestamp` | When the session started |
| `mode` | `standalone` or `interactive` |
| `directory` | Scanned directory path |
| `task` | The user's prompt/question sent to the LLM |
| `focus` | Focused file path (if `--focus` or `focus <file>` was used) |
| `model` | Ollama model used |
| `tokens_used` | Total tokens consumed |
| `file_tokens` | Per-file token breakdown |
| `duration` | Total processing time |
| `files` | List of files included in the analysis |
| `findings` | Security findings (if secret detection is enabled) |
| `response` | The LLM's full response |
| `scan_summary` | File scan stats (total files, filtered files, size, scan duration) |

> **Note:** Session files persist across reboots in `~/.local-agent/`.
