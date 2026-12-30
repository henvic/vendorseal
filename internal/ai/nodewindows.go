//go:build windows

package ai

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// platformEnv returns the minimal Windows environment with SystemRoot, system PATH, and isolated profile and temp directories.
func (providerCLI) platformEnv(_ tool.Path, _, home, tmp string) ([]string, error) {
	system, err := tool.SystemDirectory()
	if err != nil {
		return nil, err
	}
	return []string{"SystemRoot=" + filepath.Dir(system), "PATH=" + system,
		"USERPROFILE=" + home, "APPDATA=" + filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA=" + filepath.Join(home, "AppData", "Local"), "TEMP=" + tmp, "TMP=" + tmp}, nil
}

// lookupProvider locates the provider CLI on Windows, accepting native executables or unwrapping standard npm .cmd shims without invoking cmd.exe.
func lookupProvider(tools tool.Path, id string) (providerCLI, error) {
	binary, err := tools.Lookup(id)
	if err != nil {
		return providerCLI{}, err
	}
	switch strings.ToLower(filepath.Ext(binary)) {
	case ".exe", ".com":
		return providerCLI{path: binary}, nil
	case ".cmd":
		shim, err := os.Open(binary)
		if err != nil {
			return providerCLI{}, err
		}
		defer shim.Close()
		const limit = 16 << 10
		body, err := io.ReadAll(io.LimitReader(shim, limit+1))
		if err != nil {
			return providerCLI{}, err
		}
		name, node, ok := npmTarget(string(body))
		if ok && len(body) <= limit {
			return npmProvider(tools, filepath.Dir(binary), name, node)
		}
	}
	return providerCLI{}, fmt.Errorf("install %s as a native executable or a standard npm launcher", id)
}

// npmProvider resolves and validates the native executable or Node script target referenced by a Windows npm .cmd shim.
func npmProvider(tools tool.Path, dir, name string, node bool) (providerCLI, error) {
	// A local npm .bin entry can contain .. components. Let Resolve check
	// each component before any lexical path cleaning.
	invocation := dir + string(filepath.Separator) + name
	target, err := tools.Resolve(invocation)
	if err != nil {
		return providerCLI{}, fmt.Errorf("npm target: %w", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		return providerCLI{}, err
	}
	if !info.Mode().IsRegular() {
		return providerCLI{}, errors.New("npm target must be a regular file")
	}
	if !node {
		if !strings.EqualFold(filepath.Ext(invocation), ".exe") || !strings.EqualFold(filepath.Ext(target), ".exe") {
			return providerCLI{}, errors.New("npm target must be a native executable")
		}
		// Start the checked physical executable, retaining the invocation name
		// in argv[0] for multicall binaries and version-manager shims.
		return providerCLI{path: target, argv0: invocation}, nil
	}

	interpreter := filepath.Join(dir, "node.exe")
	if _, err := os.Lstat(interpreter); errors.Is(err, fs.ErrNotExist) {
		interpreter, err = tools.Lookup("node.exe")
		if err != nil {
			return providerCLI{}, err
		}
	} else if err != nil {
		return providerCLI{}, err
	}
	physical, err := tools.Resolve(interpreter)
	if err != nil {
		return providerCLI{}, fmt.Errorf("npm interpreter: %w", err)
	}
	info, err = os.Stat(physical)
	if err != nil {
		return providerCLI{}, err
	}
	if !strings.EqualFold(filepath.Ext(interpreter), ".exe") || !strings.EqualFold(filepath.Ext(physical), ".exe") || !info.Mode().IsRegular() {
		return providerCLI{}, errors.New("npm launcher requires node.exe")
	}
	return providerCLI{path: physical, argv0: interpreter, script: target}, nil
}
