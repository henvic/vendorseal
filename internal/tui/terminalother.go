//go:build !unix

package tui

import (
	"context"
	"errors"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

func TerminalDevices() bool                       { return false }
func Interactive(context.Context, tool.Path) bool { return false }

func Run(context.Context, *review.Session, []review.Change, *review.Notebook, tool.Path, string) error {
	return errors.New("interactive mode requires a Unix terminal")
}
