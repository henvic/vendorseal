package review

import (
	"os"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestMain(m *testing.M) {
	os.Exit(testrepo.Main(m))
}

func testEnv() Env {
	return Env{
		Path:         os.Getenv("PATH"),
		GitExecPath:  os.Getenv("GIT_EXEC_PATH"),
		ToolchainEnv: testrepo.ToolchainEnv(),
	}
}
