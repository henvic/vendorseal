package review

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestSessionStaleManifests(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	origGoMod := "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.0.0\n"
	origModulesTxt := "# example.org/dep v1.0.0\n## explicit\nexample.org/dep\n"
	testrepo.Write(t, dir, "go.mod", origGoMod)
	testrepo.Write(t, dir, "vendor/modules.txt", origModulesTxt)
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 1\n")
	base := testrepo.Tree(t, dir)

	s, err := Open(t.Context(), dir, Options{Base: base, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if got := s.StaleManifests(); len(got) != 0 {
		t.Fatalf("initial StaleManifests() = %v, want empty", got)
	}

	// Same-length byte edit (v1.0.0 -> v1.0.1) is detected regardless of filesystem mtime granularity.
	editedGoMod := "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.0.1\n"
	testrepo.Write(t, dir, "go.mod", editedGoMod)
	if got := s.StaleManifests(); !slices.Equal(got, []string{"go.mod"}) {
		t.Fatalf("after editing go.mod: StaleManifests() = %v, want [go.mod]", got)
	}

	// Creating go.sum and modifying vendor/modules.txt reports all changed manifests in order.
	testrepo.Write(t, dir, "go.sum", "example.org/dep v1.0.1 h1:abc=\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.1\n## explicit\nexample.org/dep\n")
	if got, want := s.StaleManifests(), []string{"go.mod", "go.sum", "vendor/modules.txt"}; !slices.Equal(got, want) {
		t.Fatalf("after editing multiple manifests: StaleManifests() = %v, want %v", got, want)
	}

	// Reverting back to the original bytes clears staleness automatically.
	testrepo.Write(t, dir, "go.mod", origGoMod)
	if err := os.Remove(filepath.Join(dir, "go.sum")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "vendor/modules.txt", origModulesTxt)
	if got := s.StaleManifests(); len(got) != 0 {
		t.Fatalf("after reverting manifests: StaleManifests() = %v, want empty", got)
	}

	// Creating a new go.work is detected when workspaces are enabled.
	testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse .\n")
	if got := s.StaleManifests(); !slices.Equal(got, []string{"go.work"}) {
		t.Fatalf("after creating go.work: StaleManifests() = %v, want [go.work]", got)
	}
}

func TestSessionStaleManifestsGoworkOffAndWorkspaceMembers(t *testing.T) {
	t.Parallel()
	newWorkspaceRepo := func(t *testing.T) (string, string) {
		t.Helper()
		dir := testrepo.New(t)
		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./svc\n")
		testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.24\n")
		testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
		testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
		base := testrepo.Tree(t, dir)
		return dir, base
	}

	// Workspace enabled: editing member svc/go.mod is detected.
	t.Run("workspace enabled", func(t *testing.T) {
		t.Parallel()
		dir, base := newWorkspaceRepo(t)
		s, err := Open(t.Context(), filepath.Join(dir, "svc"), Options{Base: base, Env: testEnv()})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.24\n\nrequire example.org/dep v1.1.0\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"svc/go.mod"}) {
			t.Fatalf("StaleManifests() = %v, want [svc/go.mod]", got)
		}
	})

	// GOWORK=off: standalone nested module ignores go.work and uses project-relative go.mod label.
	t.Run("gowork off", func(t *testing.T) {
		t.Parallel()
		dir, _ := newWorkspaceRepo(t)
		env := testEnv()
		env.DisableWorkspace = true
		testrepo.Write(t, dir, "svc/vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
		testrepo.Write(t, dir, "svc/vendor/example.org/dep/a.go", "package dep\n")
		nestedBase := testrepo.Tree(t, dir)

		s, err := Open(t.Context(), filepath.Join(dir, "svc"), Options{Base: nestedBase, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		testrepo.Write(t, dir, "svc/go.work", "go 1.24\n\nuse .\n")
		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("with GOWORK=off, go.work change reported %v, want empty", got)
		}
		testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.24\n// changed\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"go.mod"}) {
			t.Fatalf("nested module StaleManifests() = %v, want [go.mod]", got)
		}
	})
}

func TestSessionStaleManifestsRangeAlwaysEmpty(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst V = 1\n")
	c1 := commitAll(t, dir, "v1")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst V = 2\n")
	c2 := commitAll(t, dir, "v2")

	s, err := Open(t.Context(), dir, Options{Range: c1 + ".." + c2, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n// dirty working tree\n")
	if got := s.StaleManifests(); len(got) != 0 {
		t.Fatalf("range StaleManifests() = %v, want empty", got)
	}
}

func TestSessionStaleManifestsRejectsEscapingSymlink(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.mod")
	if err := os.WriteFile(outsideFile, []byte("module outside\n"), 0600); err != nil {
		t.Fatal(err)
	}

	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	base := testrepo.Tree(t, dir)

	s, err := Open(t.Context(), dir, Options{Base: base, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "go.mod")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := s.StaleManifests(); !slices.Equal(got, []string{"go.mod"}) {
		t.Fatalf("escaping symlink StaleManifests() = %v, want [go.mod]", got)
	}
}

func TestSessionStaleManifestsAncestorGoWork(t *testing.T) {
	t.Parallel()
	workOn := testEnv()
	workOff := workOn
	workOff.DisableWorkspace = true
	newNestedRepo := func(t *testing.T) (string, string) {
		t.Helper()
		dir := testrepo.New(t)
		testrepo.Write(t, dir, "a/svc/go.mod", testrepo.GoMod("v1.0.0", "../../dep"))
		testrepo.Write(t, dir, "a/svc/app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
		base := testrepo.Tree(t, dir)
		return dir, base
	}

	t.Run("detects new parent and root go.work", func(t *testing.T) {
		t.Parallel()
		dir, base := newNestedRepo(t)
		s, err := Open(t.Context(), filepath.Join(dir, "a", "svc"), Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("initial StaleManifests() = %v, want empty", got)
		}

		// Creating a repository-root go.work makes the nested non-vendored module stale
		// with a project-relative label distinct from the module-local go.work.
		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./a/svc\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"../../go.work"}) {
			t.Fatalf("after creating root go.work: StaleManifests() = %v, want [../../go.work]", got)
		}

		// Creating an intermediate ancestor go.work and a local go.work produces distinct labels.
		testrepo.Write(t, dir, "a/go.work", "go 1.24\n\nuse ./svc\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"../go.work", "../../go.work"}) {
			t.Fatalf("after creating a/go.work and go.work: StaleManifests() = %v, want [../go.work ../../go.work]", got)
		}
		testrepo.Write(t, dir, "a/svc/go.work", "go 1.24\n\nuse .\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"go.work", "../go.work", "../../go.work"}) {
			t.Fatalf("after creating local, parent, and root go.work: StaleManifests() = %v, want [go.work ../go.work ../../go.work]", got)
		}

		// Removing all three clears staleness.
		for _, name := range []string{"a/svc/go.work", "a/go.work", "go.work"} {
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("after removing ancestor go.work files: StaleManifests() = %v, want empty", got)
		}
	})

	t.Run("distinct labels for direct child module and repo root go.work", func(t *testing.T) {
		t.Parallel()
		dir := testrepo.New(t)
		testrepo.Write(t, dir, "svc/go.mod", testrepo.GoMod("v1.0.0", "../dep"))
		testrepo.Write(t, dir, "svc/app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
		base := testrepo.Tree(t, dir)

		s, err := Open(t.Context(), filepath.Join(dir, "svc"), Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./svc\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"../go.work"}) {
			t.Fatalf("after creating root go.work: StaleManifests() = %v, want [../go.work]", got)
		}
		testrepo.Write(t, dir, "svc/go.work", "go 1.24\n\nuse .\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"go.work", "../go.work"}) {
			t.Fatalf("after also creating svc/go.work: StaleManifests() = %v, want [go.work ../go.work]", got)
		}
	})

	t.Run("detects nearer go.work created inside an active workspace", func(t *testing.T) {
		t.Parallel()
		dir := testrepo.New(t)
		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./a/svc\n")
		testrepo.Write(t, dir, "a/svc/go.mod", testrepo.GoMod("v1.0.0", "../../dep"))
		testrepo.Write(t, dir, "a/svc/app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
		base := testrepo.Tree(t, dir)

		// Launched from workspace member a/svc: resolves to root go.work,
		// so creating a/svc/go.work or a/go.work switches workspaces on reload.
		s, err := Open(t.Context(), filepath.Join(dir, "a", "svc"), Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("initial StaleManifests() = %v, want empty", got)
		}
		testrepo.Write(t, dir, "a/go.work", "go 1.24\n\nuse ./svc\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"a/go.work"}) {
			t.Fatalf("after creating a/go.work: StaleManifests() = %v, want [a/go.work]", got)
		}
		testrepo.Write(t, dir, "a/svc/go.work", "go 1.24\n\nuse .\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"a/svc/go.work", "a/go.work"}) {
			t.Fatalf("after creating a/svc/go.work: StaleManifests() = %v, want [a/svc/go.work a/go.work]", got)
		}

		// Launching from the workspace root itself is unaffected by a nested go.work.
		if err := os.Remove(filepath.Join(dir, "a", "go.work")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "a", "svc", "go.work")); err != nil {
			t.Fatal(err)
		}
		sRoot, err := Open(t.Context(), dir, Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer sRoot.Close()

		testrepo.Write(t, dir, "a/go.work", "go 1.24\n\nuse ./svc\n")
		if got := sRoot.StaleManifests(); len(got) != 0 {
			t.Fatalf("root workspace reported %v after creating nested a/go.work, want empty", got)
		}
	})

	t.Run("stops at nearest existing ancestor go.work", func(t *testing.T) {
		t.Parallel()
		dir, _ := newNestedRepo(t)
		testrepo.Write(t, dir, "a/other/go.mod", "module example.org/other\n\ngo 1.24\n")
		testrepo.Write(t, dir, "a/go.work", "go 1.24\n\nuse ./other\n")
		base := testrepo.Tree(t, dir)

		s, err := Open(t.Context(), filepath.Join(dir, "a", "svc"), Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		// A higher go.work behind an existing intermediate go.work cannot affect Locate.
		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./a/svc\n")
		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("root go.work shadowed by a/go.work reported %v, want empty", got)
		}

		// Editing the nearest ancestor go.work triggers staleness.
		testrepo.Write(t, dir, "a/go.work", "go 1.24\n\nuse (\n\t./other\n\t./svc\n)\n")
		if got := s.StaleManifests(); !slices.Equal(got, []string{"../go.work"}) {
			t.Fatalf("after editing a/go.work: StaleManifests() = %v, want [../go.work]", got)
		}
	})

	t.Run("ignores ancestor go.work when vendored or GOWORK=off", func(t *testing.T) {
		t.Parallel()
		dir := testrepo.New(t)
		testrepo.Write(t, dir, "a/svc/go.mod", "module example.org/svc\n\ngo 1.24\n")
		testrepo.Write(t, dir, "a/svc/vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
		testrepo.Write(t, dir, "a/svc/vendor/example.org/dep/a.go", "package dep\n")
		base := testrepo.Tree(t, dir)

		s, err := Open(t.Context(), filepath.Join(dir, "a", "svc"), Options{Base: base, Env: workOn})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		testrepo.Write(t, dir, "go.work", "go 1.24\n\nuse ./a/svc\n")
		if got := s.StaleManifests(); len(got) != 0 {
			t.Fatalf("vendored nested module reported %v after creating root go.work, want empty", got)
		}

		dir2, base2 := newNestedRepo(t)
		s2, err := Open(t.Context(), filepath.Join(dir2, "a", "svc"), Options{Base: base2, Env: workOff})
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()

		testrepo.Write(t, dir2, "go.work", "go 1.24\n\nuse ./a/svc\n")
		if got := s2.StaleManifests(); len(got) != 0 {
			t.Fatalf("GOWORK=off reported %v after creating root go.work, want empty", got)
		}
	})
}
