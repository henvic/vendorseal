package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// npm's Unix launchers find Node through /usr/bin/env. Give them the user's
// trusted Node installation without exposing its other commands to the CLI.
func aiUnixPath(dir, binary, root string) (string, error) {
	const systemPath = "/usr/bin:/bin"
	const shebang = "#!/usr/bin/env node\n"
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() {
		return systemPath, nil
	}
	f, err := os.Open(binary)
	if err != nil {
		return systemPath, nil // native executables may be execute-only
	}
	defer f.Close()
	var prefix [len(shebang)]byte
	if _, err := io.ReadFull(f, prefix[:]); err != nil || string(prefix[:]) != shebang {
		return systemPath, nil
	}
	node, err := aiBinary(dir, "node")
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
