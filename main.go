// Command vendorseal lets a developer review changes to Go dependencies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/buildinfo"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/webui"
)

func main() {
	finishPipe := handleBrokenPipe()
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	finishPipe(err)
	if err != nil {
		switch err {
		case errScanInterrupted:
			os.Exit(128 + int(syscall.SIGINT))
		case errScanTerminated:
			os.Exit(128 + int(syscall.SIGTERM))
		}
		fmt.Fprintln(os.Stderr, "vendorseal:", strings.ReplaceAll(display.Diagnostic(err.Error()), "\n", "\n  "))
		if _, ok := errors.AsType[usageError](err); ok {
			os.Exit(2)
		}
		if errors.Is(err, errScanRedFlags) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

// usageError wraps a CLI argument or flag validation error that exits with status 2.
type usageError struct{ error }

// skipScanners records optional analyzers disabled by the -skip flag.
type skipScanners struct {
	capslock    bool
	govulncheck bool
}

// add parses a comma-separated -skip flag value and disables each named scanner.
func (s *skipScanners) add(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("expected capslock or govulncheck")
	}
	for part := range strings.SplitSeq(v, ",") {
		name := strings.TrimSpace(part)
		switch name {
		case "capslock":
			s.capslock = true
		case "govulncheck":
			s.govulncheck = true
		default:
			return fmt.Errorf("unknown scanner %q; expected capslock or govulncheck", name)
		}
	}
	return nil
}

// run parses CLI flags and dispatches either the local web UI or the scan subcommand.
func run(args []string, out, stderr io.Writer) error {
	return runWithEnv(args, readProcessEnv(), out, stderr)
}

// runWithEnv executes the CLI with explicit snapshotted environment configuration.
func runWithEnv(args []string, env processEnv, out, stderr io.Writer) (err error) {
	var command string
	if len(args) > 0 && args[0] == "scan" {
		command = args[0]
		args = args[1:]
	}
	flags := flag.NewFlagSet("vendorseal", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	base := flags.String("base", "", "Git revision to compare with the working tree (default HEAD)")
	revRange := flags.String("range", "", "Git revision range to compare (<base>..<target> or <base>...<target>)")
	module := flags.String("module", "", "review only the dependency with this module path")
	debug := flags.Bool("debug", false, "write structured debug logs to stderr")
	showVersion := flags.Bool("version", false, "print the vendorseal version and exit")
	var noBrowser bool
	var port int
	var target string
	var skip skipScanners
	var ci scanOptions
	client := env.aiClient()
	switch command {
	case "":
		flags.BoolVar(&client.LocalOnly, "local", false, "limit AI reviews to Ollama, LM Studio and VENDORSEAL_LOCAL_URL")
		flags.BoolVar(&noBrowser, "no-browser", false, "skip opening the local URL in a browser")
		flags.IntVar(&port, "port", 0, "local port to listen on (default: select a free port)")
		flags.StringVar(&target, "target", "", "Go analysis target platform GOOS/GOARCH (default: saved project target or host, cgo disabled)")
		flags.Func("skip", "skip optional analyzers: comma-separated `scanners` (capslock, govulncheck; repeatable)", skip.add)
	case "scan":
		flags.StringVar(&ci.Provider, "provider", "", "AI provider: codex (openai), claude (anthropic), agy (gemini), agent, ollama, lmstudio, or local (required)")
		flags.StringVar(&ci.Model, "model", "", "model ID to request from the provider (required)")
		flags.StringVar(&ci.format, "format", "text", "report format: text, jsonl (streaming), json, or markdown")
		flags.Func("include-module", "include module paths matching any supplied Go `regexp` (repeatable)", ci.include.add)
		flags.Func("exclude-module", "skip module paths matching any supplied Go `regexp` (repeatable, takes precedence)", ci.exclude.add)
		flags.BoolVar(&ci.allowCLI, "allow-cli", false, "allow invoking a local provider CLI when no direct API key is configured, or for Cursor Agent")
		flags.BoolVar(&ci.dryRun, "dry-run", false, "plan the scan without calling the AI provider")
		flags.BoolVar(&ci.failOnRedFlags, "fail-on-red-flags", false, "exit with status 3 if a completed scan reports a red flag")
	}
	if err := flags.Parse(args); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			return usageError{err}
		}
		flags.SetOutput(stderr)
		switch command {
		case "scan":
			fmt.Fprintln(stderr, "Usage: vendorseal scan --provider <provider> --model <model> [flags] [directory]")
			fmt.Fprintln(stderr, "Review changed dependency files and write a CI report to stdout.")
			fmt.Fprintln(stderr, "Text and JSONL stream findings as batches finish. JSONL ends with a summary. Use --debug for batch progress on stderr.")
			fmt.Fprintln(stderr, "Ollama and LM Studio use loopback ports 11434 and 1234. The local provider uses VENDORSEAL_LOCAL_URL (default "+ai.DefaultLocalURL+").")
		default:
			fmt.Fprintln(stderr, "Usage: vendorseal [flags] [directory]")
			fmt.Fprintln(stderr, "       vendorseal scan --provider <provider> --model <model> [flags] [directory]")
			fmt.Fprintln(stderr, "Open a local browser to review Go dependency changes. The private launch URL is printed to stdout.")
			fmt.Fprintln(stderr, "Projects without vendor/ use temporary dependency snapshots.")
		}
		flags.PrintDefaults()
		return nil
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("expected at most one directory")}
	}
	if port < 0 || port > 65535 {
		return usageError{errors.New("port must be between 0 and 65535")}
	}
	var baseSet, rangeSet, targetSet bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "base":
			baseSet = true
		case "range":
			rangeSet = true
		case "target":
			targetSet = true
		}
	})
	if baseSet && rangeSet {
		return usageError{errors.New("cannot use -base and -range together")}
	}
	if rangeSet {
		if _, err := review.ParseRange(*revRange); err != nil {
			return usageError{err}
		}
	}
	if targetSet {
		if _, err := review.ParseTarget(target); err != nil {
			return usageError{err}
		}
	}
	if *showVersion {
		_, err := fmt.Fprintln(out, "vendorseal", buildinfo.Read().Version)
		return err
	}
	logger := slog.New(slog.DiscardHandler)
	if *debug {
		logOut := stderr
		if logOut == nil {
			logOut = io.Discard
		}
		logger = slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	// Keep the two signals distinguishable for the scan exit status.
	term, stopTerm := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stopTerm()
	ctx, stop := signal.NotifyContext(term, os.Interrupt)
	defer stop()
	// A second signal can still force an exit during shutdown.
	context.AfterFunc(term, stopTerm)
	context.AfterFunc(ctx, stop)
	if command == "scan" {
		ci.env = env.review
		ci.client = client
		ci.logger = logger
		err := ci.run(ctx, flags.Arg(0), *base, *revRange, *module, out, stderr)
		if err == errScanInterrupted && term.Err() != nil {
			return errScanTerminated
		}
		return err
	}
	err = webui.Run(ctx, flags.Arg(0), webui.Options{
		Base: *base, Range: *revRange, Module: *module, Target: target, Port: port, NoBrowser: noBrowser,
		SkipCapslock: skip.capslock, SkipGovulncheck: skip.govulncheck,
		Env: env.review, GovulnDB: env.govulnDB,
		ConfigDir: env.configDir, CacheDir: env.cacheDir, AI: client, Logger: logger,
		Stdout: out, Stderr: stderr,
	})
	if errors.Is(err, review.ErrInvalidTarget) {
		return usageError{err}
	}
	return err
}
