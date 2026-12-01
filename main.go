// Command vendorseal lets a developer review changes to Go dependencies.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

func main() {
	interactive := os.Getenv("TERM") != "dumb" && interactiveTerminal()
	if err := run(os.Args[1:], interactive, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "vendorseal:", safeText(err.Error()))
		if _, ok := err.(usageError); ok {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

type usageError struct{ error }

func run(args []string, interactive bool, out, stderr io.Writer) (err error) {
	web := len(args) > 0 && args[0] == "web"
	if web {
		args = args[1:]
	}
	flags := flag.NewFlagSet("vendorseal", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	base := flags.String("base", "", "Git revision to compare with the working tree (default HEAD)")
	module := flags.String("module", "", "review only the dependency with this module path")
	var printOnly, noOpen bool
	var port int
	if web {
		flags.BoolVar(&noOpen, "no-open", false, "print the local URL without opening a browser")
		flags.IntVar(&port, "port", 0, "local port to listen on (default: select a free port)")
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
		} else {
			fmt.Fprintln(stderr, "Usage: vendorseal [flags] [directory]")
			fmt.Fprintln(stderr, "       vendorseal web [flags] [directory]")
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
	r, err := openReviewFiles(flags.Arg(0), *base, web)
	if err != nil {
		return err
	}
	defer func() {
		if cleanup := r.Close(); cleanup != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	if web {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// Restore normal signal handling while active HTTP requests finish.
		context.AfterFunc(ctx, stop)
		return runWeb(ctx, r, *base, *module, port, noOpen, out, stderr)
	}
	if *module != "" {
		var selected []change
		for _, c := range r.Files {
			if c.Module == *module {
				selected = append(selected, c)
			}
		}
		r.Files = selected
	}
	if sources := r.sources(); sources != "" && (len(r.Files) == 0 || !interactive || printOnly) {
		if _, err := fmt.Fprintln(out, sources); err != nil {
			return err
		}
	}
	if len(r.Files) == 0 {
		if *module != "" {
			_, err = fmt.Fprintf(out, "No dependency changes for %s.\n", safeText(*module))
		} else {
			_, err = fmt.Fprintln(out, "No dependency changes.")
		}
		return err
	}
	notes, err := openNotebook(r.dir)
	if err != nil {
		return err
	}
	for _, problem := range notes.skipped {
		fmt.Fprintln(stderr, "vendorseal: skipped note:", safeText(problem.err.Error()))
	}
	if interactive && !printOnly {
		return runTUI(r, notes)
	}
	if err := printReview(out, r, notes); err != nil {
		return err
	}
	if len(notes.skipped) > 0 {
		return errors.New("incomplete report: some note files could not be loaded")
	}
	return nil
}

func openReview(path, base string) (*review, error) {
	return openReviewFiles(path, base, false)
}

func openReviewFiles(path, base string, all bool) (*review, error) {
	dir, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	var module string
	for {
		for _, marker := range []string{"go.work", "go.mod"} {
			if marker == "go.mod" && module != "" {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, marker))
			if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
				continue
			}
			if err != nil {
				return nil, err
			}
			if marker == "go.mod" {
				module = dir
				continue
			}
			if module != "" {
				use, err := useWorkspace(dir, module, base)
				if err != nil {
					return nil, err
				}
				if !use {
					return loadReviewFiles(module, base, all)
				}
			}
			return loadReviewFiles(dir, base, all)
		}
		parent := filepath.Dir(dir)
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil || dir == parent {
			break
		}
		dir = parent
	}
	if module != "" {
		return loadReviewFiles(module, base, all)
	}
	return nil, errors.New("no go.mod or go.work found in this directory or its parents within the repository")
}

// A module with its own vendor tree has a review of its own. Otherwise,
// members of a workspace share the dependency tree rooted beside go.work.
func useWorkspace(work, module, base string) (bool, error) {
	vendored, err := hasVendor(module, base)
	if err != nil || vendored {
		return false, err
	}
	manifest, err := workingManifest(work, "work")
	if err != nil {
		return false, err
	}
	info, err := os.Stat(module)
	if err != nil {
		return false, err
	}
	for _, entry := range manifest.Use {
		path := filepath.FromSlash(entry.DiskPath)
		if !filepath.IsAbs(path) {
			path = filepath.Join(work, path)
		}
		if member, err := os.Stat(path); err == nil && os.SameFile(info, member) {
			return true, nil
		}
	}
	return false, nil
}

func printReview(out io.Writer, r *review, notes *notebook) error {
	w := bufio.NewWriter(out)
	for i, c := range r.Files {
		view, err := r.File(c)
		if err != nil {
			return err
		}
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "[%s] %s  %s\n", safeText(c.Module), safeText(c.Status), safeText(c.Path))
		printPatch(w, view.Patch, notes.matching(c.Path, view.PatchID))
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func printPatch(w *bufio.Writer, patch string, notes []note) {
	if len(notes) == 0 {
		for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
			fmt.Fprintln(w, safeSource(line))
		}
		return
	}
	starts := indexNoteStarts(notes)
	for _, row := range diffRows(patch) {
		for _, n := range starts.at(row.old, row.new) {
			for line := range n.displayLines() {
				if line != "" {
					line = "   " + line
				}
				fmt.Fprintln(w, noteRule+line)
			}
		}
		if row.old != 0 || row.new != 0 {
			fmt.Fprint(w, noteGutter(notes, row.old, row.new), " ")
		}
		fmt.Fprintln(w, safeSource(row.text))
	}
}

// Keep tabs visible as code points in filenames, labels and diagnostics.
func safeText(s string) string {
	return strings.ReplaceAll(safeSource(s), "\t", "⟦U+0009⟧")
}

// Preserve horizontal tabs in source and comments. Escape other control
// characters and the opening bracket reserved for display markers.
func safeSource(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "⟦0x%02X⟧", s[0])
		case r != '\t' && escapedRune(r):
			fmt.Fprintf(&b, "⟦U+%04X⟧", r)
		default:
			b.WriteRune(r)
		}
		s = s[size:]
	}
	return b.String()
}

func escapedRune(r rune) bool {
	return r == '⟦' || r == '\u2800' || !unicode.IsPrint(r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) || unicode.Is(unicode.Variation_Selector, r)
}
