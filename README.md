# vendorseal

<img align="right" src="internal/webui/static/vendorseal.svg" width="140" alt="Vendorseal mascot">

[![Go Reference](https://pkg.go.dev/badge/github.com/henvic/vendorseal.svg)](https://pkg.go.dev/github.com/henvic/vendorseal)
[![Build Status](https://github.com/henvic/vendorseal/workflows/Tests/badge.svg)](https://github.com/henvic/vendorseal/actions?query=workflow%3ATests)
[![Coverage Status](https://coveralls.io/repos/henvic/vendorseal/badge.svg)](https://coveralls.io/r/henvic/vendorseal)

vendorseal helps you review Go modules updates with AI and your own eyes.
Inspect diffs and investigate findings in your browser, or scan changes in CI.

Go uses `go.sum` to verify the integrity of downloaded modules. Even when
the checksum matches, an update can introduce malicious code, unexpected
behavior, or subtle API changes.

vendorseal works **with or without vendored modules**. Without `vendor/`, Go uses its module cache and follows your
`GOPROXY` settings for downloads.

```sh
vendorseal
vendorseal -range origin/main...HEAD
vendorseal scan --range origin/main...upgrade-pgtools --provider gemini --model gemini-4-neon
```

Review a Go module upgrade with AI agents and verify the findings in the diff.

https://github.com/user-attachments/assets/717e7c16-4756-4e6c-90a0-9790dafb020e

Run `vendorseal scan` from your terminal with a local model in Ollama.

https://github.com/user-attachments/assets/7cc70eb4-6528-4dd2-b0a0-2bc60f2b4145

[Watch the terminal recording on asciinema](https://asciinema.org/a/1277783).

## Installation

Requires Go 1.27 or later:

```sh
go install github.com/henvic/vendorseal@latest
```

## Usage

```text
$ vendorseal -help
Usage: vendorseal [flags] [directory]
       vendorseal scan --provider <provider> --model <model> [flags] [directory]
Open a local browser to review Go dependency changes. The private launch URL is printed to stdout.
Projects without vendor/ use temporary dependency snapshots.
  -base string
    	Git revision to compare with the working tree (default HEAD)
  -debug
    	write structured debug logs to stderr
  -local
        limit AI reviews to Ollama, LM Studio and VENDORSEAL_LOCAL_URL
  -module string
    	review only the dependency with this module path
  -no-browser
    	skip opening the local URL in a browser
  -port int
    	local port to listen on (default: select a free port)
  -range string
    	Git revision range to compare (<base>..<target> or <base>...<target>)
  -skip scanners
    	skip optional analyzers: comma-separated scanners (capslock, govulncheck; repeatable)
  -target string
    	Go analysis target platform GOOS/GOARCH (default: saved project target or host, cgo disabled)
  -version
    	print the vendorseal version and exit
```

## Scanning from the command line

`vendorseal scan` prints findings as each batch finishes and ends with a
summary. Add `--debug` to see per-batch progress on stderr.

```sh
vendorseal scan --provider ollama --model qwen2.5-coder:14b --format jsonl
```

Run `vendorseal scan -help` for all scan flags.

## Optional analyzers

- **[Capslock](https://github.com/google/capslock)** highlights newly gained
  capabilities inline with call chains and doc links.
- **[govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck)**
  reports called and imported vulnerabilities.

## AI-assisted review

Uses direct HTTPS APIs when an API key is set (no CLI required), or your locally
installed CLI after confirmation in the web UI (verify terms of service of your AI provider).

- **OpenAI / Codex** (`OPENAI_API_KEY` or `codex` CLI)
- **Anthropic / Claude** (`ANTHROPIC_API_KEY` or `claude` CLI)
- **Google Gemini / Antigravity** (`GEMINI_API_KEY` or `agy` CLI)
- **Cursor Agent** (`CURSOR_API_KEY` or `agent` CLI)
- **Local models** (Ollama on `127.0.0.1:11434`, LM Studio on `127.0.0.1:1234`, or any loopback OpenAI-compatible server via `VENDORSEAL_LOCAL_URL` and optional `VENDORSEAL_LOCAL_API_KEY`; pass `-local` to restrict the web UI to local servers and ensure the server's context window fits the reviewed diffs)

> [!WARNING]
> Vendorseal is early alpha software, and most of the code here is AI generated.
> It has been verified to work correctly, but it is not human handcrafted.

## Credits

Renee French’s [Go gopher](https://go.dev/blog/gopher) inspired the vendorseal
mascot. The original gopher artwork is licensed under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
