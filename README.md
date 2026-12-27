<div align="center">
<img src="assets/banner.png" alt="Banner">
</div>

---
<div align="center">
<h3>Cawder is a minimal coding agent harness designed for work with local models.</h3>
</div>

<div align="center">
<img src="demo/tldr.gif" alt="Cawder TUI Demo" width="800">
</div>

---

## Features

- **Agent Capabilities**: provides the model with tools for reading, writing, editing files, command execution, and persistent memory. Commands can run inside a bubblewrap sandbox.
- **Plug and Play Design**: supports most LLM inference engines that expose an OpenAI-compatible API, allowing for use with both local and cloud models. 
- **Simple Configuration**: uses one `conf.toml` file in your OS user config directory (`~/.config/cawder/`) for specifying models, servers, context window, API keys, and sandbox settings.
- **TUI & Headless CLI**: minimal TUI optimized for speed (markdown rendering, model selector, session resuming), plus a scriptable `-p` / piped-stdin mode with `text` or `jsonl` output.
- **Persistent Memory**: sessions are archived as JSONL transcripts, the agent maintains topic-keyed long-term memory, and old contexts are compacted automatically when they approach the window limit.
- **Built for Speed**: implemented in Go to leverage its concurrency capabilities and efficient I/O operations.
- **Minimal Dependencies**: utilizes the popular [Bubble Tea](https://github.com/charmbracelet/bubbletea) TUI framework and the official [OpenAI Go API Library](https://github.com/openai/openai-go). 

## Security

> **WARNING:** Don't use this in an environment containing anything you care about. Seriously. Cawder gives the LLM access to your filesystem and command execution. With sandbox mode enabled (`strict` or `auto`) commands run inside a bubblewrap container with only the project directory writable, but file tools and host-direct execution (`auto` fallback, `off` mode) can still read, modify, delete, or execute anything accessible to the Cawder process.

Cawder is an experimental, work-in-progress project intended for educational purposes and personal use. It has not been extensively tested. 

## Installation

**Requirements**: Go 1.24+, Git, a terminal emulator, and an OpenAI-compatible inference server.

The codebase is tiny, so building from source is the simplest way:

1) Clone the repo:
```sh
git clone https://github.com/pragmaticcs/cawder 
```

2) Run the installation script contained in the cloned repo:

```sh
./install.sh
```
> Support for Windows coming soon.

3) Run cawder in your project, which will initialize a new config file (`conf.toml`) in your OS user config directory (`~/.config/cawder/` on Linux):
```sh
cawder
```

Using the harness with a local model requires OpenAI-compatible server running on your machine or network. 

## Usage

```sh
cawder                                        # Launch interactive TUI
cawder -m qwen                                # TUI with a specific model profile
cawder -p "explain internal/core/parser"      # Headless one-shot
git diff | cawder -p "review for bugs"        # Combine prompt with piped stdin
cawder -p -c "fix the issue you found"        # Continue the latest project session
cawder -p --output jsonl "run the test suite" # Stream newline-delimited JSON events
```

In `text` mode, only the final response goes to `stdout` (progress, reasoning, and tool logs go to `stderr`; `-q` silences them). Headless runs persist to a session unless `--no-session` is set, skip untrusted project MCP servers, and deny MCP tools requiring approval unless `--allow-mcp` is passed (`require_approval = "never"` and `auto_approve` still run automatically).

<details>
<summary>CLI flags (<code>cawder -h</code>)</summary>

Flags must appear before any positional prompt.

| Flag | Description |
| :--- | :--- |
| `-p, --print` | Run headless (print response and exit) |
| `-m, --model <name>` | Model key from `conf.toml` to use |
| `-c, --continue` | Continue the most recent project session (headless) |
| `-s, --session <id>` | Resume a specific project session ID (headless) |
| `--no-session` | Do not persist the session transcript (headless) |
| `--output <fmt>` | Output format: `text` (default) or `jsonl` |
| `--no-mcp` | Disable MCP servers for this run (headless) |
| `--allow-mcp` | Auto-approve unsandboxed MCP tool calls (headless) |
| `-q, --quiet` | Suppress status, reasoning, and tool logs on `stderr` |

</details>

## Configuration

The main config lives in your OS user config directory (`~/.config/cawder/` on Linux). Add or remove model profiles and configure sandbox/sampling parameters by editing the `conf.toml` file there:

```toml
selected = "qwen" # default model profile

[models]
    [models.qwen]
        name = "Qwen/Qwen3.6-35B-A3B" # model identifier
        url = "http://127.0.0.1:8888/v1" # API base URL
        key = "API_KEY" # API key (leave as empty "" when the inference server does not require authentication)
        context = 32000 # maximum context window Cawder assumes
        
        [models.qwen.params]
            temperature = 0.6
            top_p = 0.95
            top_k = 20
            min_p = 0.0
            repetition_penalty = 1.0
            presence_penalty = 0.0
            frequency_penalty = 0.0
            extra = {} # Additional model-specific parameters

    [models.mistral]
        name = "mistral-medium-3-5"
        url = "https://api.mistral.ai/v1"
        key = "API_KEY"
        context = 256000
        # Use default sampling parameters if omitted

[sandbox]
    mode = "strict" # Command sandbox mode: "strict" (bubblewrap required), "auto" (fall back to host-direct if unavailable), or "off"
    network = false # Allow network access from the agent
    auto_toolchains = true # Automatically mount available toolchains into the sandbox
    protect_git_hooks = true # Protects against malicious Git hook execution
    ro_paths = ["./data"] # List of paths the agent can only read
    rw_paths = ["./output"] # List of paths the agent can read and write
    pass_env = ["MY_SECRET_VAR"] # Environment variables to pass into the sandbox
```

> **NOTE**: This won't automatically download the model for you. The model has to be loaded in the inference engine of your choice before you can use it in the harness. Configuration is only needed so that the harness knows how to communicate correctly with the API.

MCP servers are configured under the `[mcp]` section:

```toml
[mcp]
    tool_timeout_seconds = 60 # Default timeout for MCP tool calls

    [mcp.servers.github]
        transport = "stdio" # "stdio", "http", "sse", or "auto"
        command = "npx"
        args = ["-y", "@modelcontextprotocol/server-github"]
        env = { GITHUB_TOKEN = "API_KEY" }
        require_approval = "unlisted" # "", "always", "unlisted", or "never"
        auto_approve = ["get_file"]
```

The command sandbox is implemented with [bubblewrap](https://github.com/containers/bubblewrap) and currently only works on Linux. `strict` mode refuses to start without bwrap; `auto` falls back to host-direct execution with a warning; `off` disables command sandboxing entirely.

### Project overrides

A project can ship a `.cawder/conf.toml` that is merged on top of the global config. For safety, only `selected` (if the model exists in the global config) and `[mcp]` are honored; `models` and `sandbox` in project configs are ignored. Project-declared MCP servers stay disabled until you approve them in the TUI, which stores a fingerprint of the server definitions so changed configs require re-approval.

### MCP servers

Optional MCP server definitions can also live in a standalone `mcp.toml` next to the global `conf.toml`. Each server supports stdio, HTTP, and SSE transports, per-server tool timeouts, tool allow/deny lists, approval policies, and environment passthrough.

### System prompt

Setting the system prompt is done by creating a `SYSTEM.md` file, either in the user config directory (global instructions) or in the project's `.cawder` directory (additional instructions). Both are appended to the minimal default system instructions.

## Memory

Cawder persists everything it needs to resume work across sessions, all under your OS user data directory (`~/.local/share/cawder/` on Linux):

- **Sessions**: every conversation is appended to a JSONL transcript, one file per session, organized per project. Past sessions can be resumed from the session menu.
- **Long-term memory**: the agent has a `memory` tool that stores durable facts (build commands, repo conventions, gotchas) under short topic keys in two scopes: project and global. Memories are plain Markdown files (`MEMORY.md`, `global.md`) you can inspect and edit by hand. The agent can also search past session transcripts.
- **Context compaction**: when a conversation approaches the configured context window, older tool output is masked away first, and if that isn't enough, older exchanges are summarized by the model. Durable facts extracted during compaction are saved into project memory automatically.

## Choosing a local LLM inference server 

Here are some LLM inference servers that expose an OpenAI-compatible API: 
- [Llama.cpp](https://github.com/ggml-org/llama.cpp)
- [Unsloth Studio](https://unsloth.ai/docs/new/studio)
- [LM Studio](https://lmstudio.ai/) 
- [Mistral.rs](https://github.com/ericlbuehler/mistral.rs)
- [vLLM](https://vllm.ai/)

## Limitations and Roadmap

The following features are not yet implemented but are on my roadmap:
- Skills support
- Web search tool
- Sub-agents

## FAQ

**Q: Why "Cawder"?**

A: The name cawder was inspired by the `Caw! Caw!` sound that crows make. Because large language models are just like crows: very smart, like collecting coins but you shouldn't trust them with managing your production codebase.

**Q: Is this harness better in any way than my favourite harness?**

A: Probably not. Unless your favourite harness has been compromised by some massive supply-chain attack as a result of a zero-day in one of its dependencies (just a joke btw, can happen to anybody). 

**Q: Then why create your own harness?**

A: Because most other harnesses still require customization in the form of writing or downloading plugins to get to an acceptable level of real productivity. So if I am forced to write extensions, I'd rather write them for my own harness. The goal of this project isn't to outperform established harnesses but to provide a small, understandable codebase with a minimal dependency footprint that I can audit and modify myself.

## Acknowledgements

Inspired by these projects:
- [codehamr](https://codehamr.com/)
- [pi](https://pi.dev/)
- [minion](https://github.com/Sentdex/minion)

## License

This project is licensed under the MIT License. See the [LICENSE](LICENSE) file for details.