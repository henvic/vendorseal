//go:build !windows

package ai

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// lookupProvider locates the provider CLI executable on non-Windows platforms.
func lookupProvider(tools tool.Path, id string) (providerCLI, error) {
	path, err := tools.Lookup(id)
	return providerCLI{path: path}, err
}

// platformEnv returns the minimal PATH environment variable for running cli on Unix.
func (cli providerCLI) platformEnv(tools tool.Path, root, home, tmp string) ([]string, error) {
	path, err := unixPath(tools, cli.path, root)
	return []string{"PATH=" + path}, err
}

// unixPath constructs a minimal PATH for running binary on Unix.
// When binary is a Node script launched via /usr/bin/env, it symlinks only
// the user's trusted node binary into root/bin so npm launchers can find Node
// without exposing unrelated commands from the user's PATH.
func unixPath(tools tool.Path, binary, root string) (string, error) {
	const systemPath = "/usr/bin:/bin"
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() {
		return systemPath, nil
	}
	f, err := os.Open(binary)
	if err != nil {
		return systemPath, nil // native executables may be execute-only
	}
	defer f.Close()
	var header [256]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) || !isNodeEnvShebang(string(header[:n])) {
		return systemPath, nil
	}
	node, err := tools.Lookup("node")
	if err != nil {
		// env can still find a system Node installation here even when
		// the process that launched Vendorseal omitted it from PATH.
		return systemPath, nil
	}
	bin := filepath.Join(root, "bin")
	if strings.ContainsRune(bin, os.PathListSeparator) {
		return "", errors.New("npm launchers require a TMPDIR without a PATH separator")
	}
	if err := os.Mkdir(bin, 0700); err != nil {
		return "", err
	}
	if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
		return "", err
	}
	return bin + ":" + systemPath, nil
}

// isNodeEnvShebang reports whether header begins with a #!/usr/bin/env node (or -S node) shebang line.
func isNodeEnvShebang(header string) bool {
	line, _, ok := strings.Cut(header, "\n")
	if !ok {
		return false
	}
	line, ok = strings.CutPrefix(line, "#!")
	if !ok {
		return false
	}
	fields := strings.FieldsFunc(strings.TrimSuffix(line, "\r"), func(r rune) bool { return r == ' ' || r == '\t' })
	if len(fields) < 2 || fields[0] != "/usr/bin/env" {
		return false
	}
	return fields[1] == "node" ||
		len(fields) >= 3 && fields[1] == "-S" && fields[2] == "node"
}
