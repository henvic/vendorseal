package tool

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// HelperCommand resolves a terminal or desktop helper outside the reviewed tree.
// The helper inherits the user's session environment, with a filtered PATH,
// and runs from the directory containing its executable.
func (p Path) HelperCommand(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	bin, err := p.Lookup(name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = filepath.Dir(bin)
	cmd.Env = append(cmd.Environ(), "PATH="+p.String())
	return cmd, nil
}

// Command makes a cancellable command using the platform process cleanup policy.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	configureProcess(cmd)
	cmd.WaitDelay = time.Second
	return cmd
}

// Output captures stdout and includes stderr in exit errors.
func Output(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && len(exit.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}
