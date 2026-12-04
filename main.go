// Command vendorseal lets a developer review changes to Go dependencies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/henvic/vendorseal/internal/buildinfo"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
	"github.com/henvic/vendorseal/internal/tui"
	"github.com/henvic/vendorseal/internal/webui"
)

func main() {
	finishPipe := handleBrokenPipe()
	err := run(os.Args[1:], os.Getenv("TERM") != "dumb", os.Stdout, os.Stderr)
	finishPipe(err)
	if err != nil {
		fmt.Fprintln(os.Stderr, "vendorseal:", display.Text(err.Error()))
		if _, ok := errors.AsType[usageError](err); ok {
			os.Exit(2)
		}
		if err == errScanRedFlags {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

type usageError struct{ error }

func run(args []string, interactive bool, out, stderr io.Writer) (err error) {
	web := len(args) > 0 && args[0] == "web"
	scan := len(args) > 0 && args[0] == "scan"
	if web || scan {
		args = args[1:]
	}
	flags := flag.NewFlagSet("vendorseal", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	base := flags.String("base", "", "Git revision to compare with the working tree (default HEAD)")
	module := flags.String("module", "", "review only the dependency with this module path")
	showVersion := flags.Bool("version", false, "print the vendorseal version and exit")
	var printOnly, noBrowser bool
	var port int
	var ci scanOptions
	if web {
		flags.BoolVar(&noBrowser, "no-browser", false, "skip opening the local URL in a browser")
		flags.IntVar(&port, "port", 0, "local port to listen on (default: select a free port)")
	} else if scan {
		flags.StringVar(&ci.Provider, "provider", "", "AI provider: codex, claude, agy, or agent (required)")
		flags.StringVar(&ci.Model, "model", "", "model ID to request from the provider (required)")
		flags.StringVar(&ci.format, "format", "text", "report format: text or json")
		flags.Func("include-module", "include module paths matching any supplied Go `regexp` (repeatable)", ci.include.add)
		flags.Func("exclude-module", "skip module paths matching any supplied Go `regexp` (repeatable, takes precedence)", ci.exclude.add)
		flags.BoolVar(&ci.dryRun, "dry-run", false, "plan the scan and estimate its cost without calling the AI provider")
		flags.BoolVar(&ci.failOnRedFlags, "fail-on-red-flags", false, "exit with status 3 if a completed scan reports a red flag")
	} else {
		flags.BoolVar(&printOnly, "print", false, "print file diffs and their review notes")
	}
	if err := flags.Parse(args); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			return usageError{err}
		}
		flags.SetOutput(stderr)
		if web {
			fmt.Fprintln(stderr, "Usage: vendorseal web [flags] [directory]")
			fmt.Fprintln(stderr, "Open a local browser to review changes, browse dependency source, and annotate lines.")
		} else if scan {
			fmt.Fprintln(stderr, "Usage: vendorseal scan --provider <provider> --model <model> [flags] [directory]")
			fmt.Fprintln(stderr, "Review changed dependency files and write a CI report to stdout.")
		} else {
			fmt.Fprintln(stderr, "Usage: vendorseal [flags] [directory]")
			fmt.Fprintln(stderr, "       vendorseal web [flags] [directory]")
			fmt.Fprintln(stderr, "       vendorseal scan --provider <provider> --model <model> [flags] [directory]")
			fmt.Fprintln(stderr, "Review Go dependency changes. Projects without vendor/ use temporary dependency snapshots.")
			fmt.Fprintln(stderr, "Piping the output prints the review.")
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
	if *showVersion {
		_, err := fmt.Fprintln(out, "vendorseal", buildinfo.Read().Version)
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second signal can still force an exit during shutdown.
	context.AfterFunc(ctx, stop)
	if scan {
		return ci.run(ctx, flags.Arg(0), *base, *module, out)
	}
	interactive = interactive && !web && !printOnly && tui.TerminalDevices()
	r, err := review.Open(ctx, flags.Arg(0), review.Options{Base: *base, IncludeUnchanged: web || interactive})
	if err != nil {
		return err
	}
	defer func() {
		if cleanup := r.Close(); cleanup != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	if web {
		return webui.Run(ctx, r, webui.Options{
			Base: *base, Module: *module, Port: port, NoBrowser: noBrowser,
			Stdout: out, Stderr: stderr,
		})
	}
	var helpers tool.Path
	if interactive {
		helpers = tool.SearchPath(r.RepoRoot())
		interactive = tui.Interactive(ctx, helpers)
	}
	files := r.Changes
	if interactive {
		files = r.Inventory
	}
	if *module != "" {
		var scoped []review.Change
		for _, c := range files {
			if c.Module == *module {
				scoped = append(scoped, c)
			}
		}
		files = scoped
	}
	var notes *review.Notebook
	if interactive || len(files) != 0 {
		notes, err = review.OpenNotebook(ctx, r.Dir)
		if err != nil {
			return err
		}
		for _, problem := range notes.Skipped {
			fmt.Fprintln(stderr, "vendorseal: skipped note:", display.Text(problem.Err.Error()))
		}
	}
	if interactive && len(files) == 0 {
		list, err := notes.List(ctx, r, files, *module)
		if err != nil {
			return err
		}
		interactive = len(list.OtherDiffs) != 0
	}
	if interactive {
		return tui.Run(ctx, r, files, notes, helpers, *module)
	}
	if sources := display.SourceSummary(r.Sources()); sources != "" {
		if _, err := fmt.Fprintln(out, sources); err != nil {
			return err
		}
	}
	if len(files) == 0 {
		if *module != "" {
			_, err = fmt.Fprintf(out, "No dependency changes for %s.\n", display.Text(*module))
		} else {
			_, err = fmt.Fprintln(out, "No dependency changes.")
		}
		return err
	}
	if err := printReview(ctx, out, r, files, notes); err != nil {
		return err
	}
	if len(notes.Skipped) > 0 {
		return errors.New("incomplete report: some note files could not be loaded")
	}
	return nil
}
