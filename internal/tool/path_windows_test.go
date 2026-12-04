package tool

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectoryJunction(t *testing.T) {
	t.Setenv("GODEBUG", "winsymlink=1")
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	bin := filepath.Join(store, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, ".git"), []byte("gitdir: fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "node.exe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	system, err := SystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	// Pass only fixed names to cmd.exe, independent of the temporary path.
	cmd := exec.CommandContext(t.Context(), filepath.Join(system, "cmd.exe"), "/d", "/c", "mklink", "/J", "current", `store\bin`)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating directory junction: %v: %s", err, out)
	}
	alias := filepath.Join(dir, "current")
	storeInfo, err := os.Stat(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{alias, filepath.Join(alias, "node.exe"), alias + `\..\..`} {
		if !InsideTree(path, storeInfo) {
			t.Errorf("InsideTree(%q) missed the store", path)
		}
		if _, err := ResolveOutside(path, storeInfo); err == nil {
			t.Errorf("ResolveOutside(%q) accepted a path through the store", path)
		}
	}
	want, err := PhysicalDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	physical, root, err := Boundary(alias)
	if err != nil || physical != want || !os.SameFile(root, storeInfo) {
		t.Fatalf("Boundary(%q) = %q, %v, %v; want %q under the store", alias, physical, root, err, want)
	}
	t.Setenv("PATH", alias)
	tools := SearchPath(t.TempDir())
	for _, file := range []string{"", "node.exe"} {
		name := filepath.Join(alias, file)
		resolved, err := tools.Resolve(name)
		if err != nil || !strings.EqualFold(resolved, filepath.Join(want, file)) {
			t.Errorf("Resolve(%q) = %q, %v; want %q", name, resolved, err, filepath.Join(want, file))
		}
	}
	if got, err := tools.Lookup("node.exe"); err != nil || !strings.EqualFold(got, filepath.Join(want, "node.exe")) {
		t.Errorf("Lookup through junction = %q, %v", got, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := tools.Resolve(alias + `\..\bin`); err == nil {
		t.Errorf("accepted ambiguous parent of junction as %q", got)
	}
}
