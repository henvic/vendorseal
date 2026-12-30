//go:build !windows

package ai

import (
	"os"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestMain(m *testing.M) {
	os.Exit(testrepo.Main(m))
}
