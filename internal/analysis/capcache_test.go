package analysis

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"unique"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestCapabilityCacheKey(t *testing.T) {
	dir := testrepo.New(t)
	t.Setenv("GODEBUG", "")
	const pkg = "example.org/dep"
	testrepo.Write(t, dir, "go.mod", "module example.org/project\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n"+pkg+"\n")
	base := testrepo.Tree(t, dir)
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stage := func(target review.Target) *review.ScanProject {
		t.Helper()
		p, err := r.StageBase(t.Context(), t.TempDir(), target)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	bin := filepath.Join(t.TempDir(), "capslock")
	testrepo.Write(t, filepath.Dir(bin), "capslock", "scanner v1")
	key := func(p *review.ScanProject) [sha256.Size]byte {
		t.Helper()
		inputs := scanInputs{tools: &scanIdentity{binary: bin}, project: p}
		k, err := inputs.cacheKey(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	p := stage(review.Target{})
	original := key(p)
	mod := stage(review.Target{})
	inputs := scanInputs{tools: &scanIdentity{binary: bin}, project: mod}
	standalone, err := inputs.settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := mod.UseModules(t.Context()); err != nil {
		t.Fatal(err)
	}
	settings, err := inputs.settings(t.Context())
	if err != nil || bytes.Equal(standalone, settings) {
		t.Fatalf("expected module-specific Go settings: %v", err)
	}
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package working\n")
	if got := key(stage(review.Target{})); got != original {
		t.Fatal("working edits or the temporary stage path changed the baseline key")
	}
	last := original
	for _, tc := range []struct{ name, dir, path, text string }{
		{"module configuration", p.Project, "go.mod", "module example.org/other\n"},
		{"workspace configuration", p.Project, "go.work", "go 1.24\nuse ./app\n"},
		{"local replacement", p.Project, "dep/dep.go", "package dep\nconst Version = 2\n"},
		{"dependency bytes", p.VendorDir(), pkg + "/dep.go", "package old\n"},
		{"package roots", p.VendorDir(), "modules.txt", "# " + pkg + " v1.0.0\n" + pkg + "/other\n"},
		{"scanner binary", filepath.Dir(bin), "capslock", "scanner v2"},
	} {
		testrepo.Write(t, tc.dir, tc.path, tc.text)
		got := key(p)
		if got == last {
			t.Errorf("%s edit reused the preceding key", tc.name)
		}
		last = got
	}
	t.Setenv("GODEBUG", "gocacheverify=1")
	got := key(p)
	if got == last {
		t.Fatal("changed Go configuration reused the preceding key")
	}
	last = got
	workOffEnv := testReviewEnv()
	workOffEnv.DisableWorkspace = true
	rOff, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: workOffEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer rOff.Close()
	pOff, err := rOff.StageBase(t.Context(), t.TempDir(), review.Target{})
	if err != nil {
		t.Fatal(err)
	}
	// Reset pOff's staged bytes to match p so only WorkspaceDisabled differs.
	if err := os.WriteFile(filepath.Join(pOff.Project, "go.mod"), []byte("module example.org/other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pOff.Project, "go.work"), []byte("go 1.24\nuse ./app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, pOff.Project, "dep/dep.go", "package dep\nconst Version = 2\n")
	testrepo.Write(t, pOff.VendorDir(), pkg+"/dep.go", "package old\n")
	testrepo.Write(t, pOff.VendorDir(), "modules.txt", "# "+pkg+" v1.0.0\n"+pkg+"/other\n")
	if got := key(pOff); got == last {
		t.Fatal("GOWORK=off reused the preceding capability cache key")
	}
}

func TestCapabilityCachePlatformIsolation(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	const pkg = "example.org/dep"
	testrepo.Write(t, dir, "go.mod", "module example.org/project\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n"+pkg+"\n")
	base := testrepo.Tree(t, dir)
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	bin := filepath.Join(t.TempDir(), "capslock")
	testrepo.Write(t, filepath.Dir(bin), "capslock", "scanner v1")
	keyFor := func(target review.Target) [sha256.Size]byte {
		t.Helper()
		p, err := r.StageBase(t.Context(), t.TempDir(), target)
		if err != nil {
			t.Fatal(err)
		}
		k, err := (&scanInputs{tools: &scanIdentity{binary: bin}, project: p}).cacheKey(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}

	linux := review.Target{GOOS: "linux", GOARCH: "amd64"}
	darwin := review.Target{GOOS: "darwin", GOARCH: "arm64"}
	linuxKey := keyFor(linux)
	darwinKey := keyFor(darwin)
	if linuxKey == darwinKey {
		t.Fatalf("linux/amd64 and darwin/arm64 shared capability cache key %x", linuxKey)
	}
	// Repeat staging on the same target to ensure deterministic keys across switches.
	if got := keyFor(linux); got != linuxKey {
		t.Fatalf("repeated linux/amd64 cache key differed: %x != %x", got, linuxKey)
	}

	cache, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	linuxBase := capabilityBaseline{pkg: {Names: []string{"NETWORK"}}}
	darwinBase := capabilityBaseline{pkg: {Names: []string{"FILES"}}}
	if err := writeBaseline(cache, linuxKey, linuxBase); err != nil {
		t.Fatal(err)
	}
	if err := writeBaseline(cache, darwinKey, darwinBase); err != nil {
		t.Fatal(err)
	}
	if got, err := readBaseline(cache, darwinKey); err != nil || !reflect.DeepEqual(got, darwinBase) {
		t.Fatalf("darwin baseline = %+v (err=%v), want %+v", got, err, darwinBase)
	}
	if baselineSlot(linuxKey) != baselineSlot(darwinKey) {
		if got, err := readBaseline(cache, linuxKey); err != nil || !reflect.DeepEqual(got, linuxBase) {
			t.Fatalf("linux baseline = %+v (err=%v), want %+v", got, err, linuxBase)
		}
	}

	targets := []string{pkg}
	linuxScan := CapabilityScan{
		Platform: linux.String(),
		Packages: CapabilityReports{pkg: {Platform: linux.String(), Capabilities: []Capability{{Name: "NETWORK", Type: "direct", Locations: []CapabilityLocation{}}}}},
	}
	darwinScan := CapabilityScan{
		Platform: darwin.String(),
		Packages: CapabilityReports{pkg: {Platform: darwin.String(), Capabilities: []Capability{{Name: "FILES", Type: "direct", Locations: []CapabilityLocation{}}}}},
	}
	if err := writeWorking(cache, linuxKey, targets, linuxScan); err != nil {
		t.Fatal(err)
	}
	if got := readWorking(cache, darwinKey, targets, darwin.String()); got.Packages != nil {
		t.Fatalf("darwin lookup reused linux working cache: %+v", got)
	}
	if err := writeWorking(cache, darwinKey, targets, darwinScan); err != nil {
		t.Fatal(err)
	}
	if got := readWorking(cache, darwinKey, targets, darwin.String()); !reflect.DeepEqual(got, darwinScan) {
		t.Fatalf("darwin working scan = %+v, want %+v", got, darwinScan)
	}
	if workingSlot(linuxKey) != workingSlot(darwinKey) {
		if got := readWorking(cache, linuxKey, targets, linux.String()); !reflect.DeepEqual(got, linuxScan) {
			t.Fatalf("linux working scan = %+v, want %+v", got, linuxScan)
		}
	}
}

func TestWorkingCache(t *testing.T) {
	t.Parallel()
	cache, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	key := sha256.Sum256([]byte("working snapshot"))
	targets := []string{"example.org/dep", "example.org/empty"}
	platform := review.HostTarget().String()
	scan := CapabilityScan{
		Platform: platform,
		chains: []chainLink{
			{unique.Make(Symbol{Function: "os.Open"}), 0},
			{unique.Make(Symbol{Function: "dep.Read", DocURL: "https://pkg.go.dev/example.org/dep#Read"}), 1},
		},
		Packages: CapabilityReports{
			targets[0]: {Platform: platform, LocationWarning: "Ambiguous call sites.", Capabilities: []Capability{{
				Name: "FILES", Type: "transitive", Locations: []CapabilityLocation{{
					Location: Location{Path: "example.org/dep/dep.go", Line: 5, Function: "dep.Load"}, Column: 12, ChainID: 2,
				}},
			}}},
			targets[1]: {Platform: platform, Capabilities: []Capability{}},
		},
	}
	if err := writeWorking(cache, key, targets, scan); err != nil {
		t.Fatal(err)
	}
	if got := readWorking(cache, key, targets, platform); !reflect.DeepEqual(got, scan) {
		t.Fatalf("restored scan = %+v, want %+v", got, scan)
	}
	for _, changed := range [][]string{targets[:1], {targets[0], "example.org/other"}} {
		if got := readWorking(cache, key, changed, platform); got.Packages != nil {
			t.Fatalf("restored scan with different roots %v", changed)
		}
	}
	other := key
	other[1]++ // same slot
	if got := readWorking(cache, other, targets, platform); got.Packages != nil {
		t.Fatal("restored scan from another snapshot")
	}
}

func TestInvalidWorkingCache(t *testing.T) {
	t.Parallel()
	cache, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	key := sha256.Sum256([]byte("working snapshot"))
	const empty = `{"Path":"dep","Capabilities":[]}`
	noLinks := fmt.Sprintf(`{"Version":%d,"Links":0}`, workingVersion)
	oneLink := fmt.Sprintf(`{"Version":%d,"Links":1}`, workingVersion)
	for _, tc := range []struct{ name, records string }{
		{"old working coordinates", "0\n" + empty},
		{"old line directive interpretation", `{"Version":2,"Links":0}` + "\n" + empty},
		{"vendor-relative directive filenames", `{"Version":3,"Links":0}` + "\n" + empty},
		{"unselected replacement versions", `{"Version":4,"Links":0}` + "\n" + empty},
		{"unselected workspace versions", `{"Version":5,"Links":0}` + "\n" + empty},
		{"missing package", noLinks},
		{"cyclic chain", oneLink + "\n" + `{"Symbol":{"Function":"os.Open"},"Next":1}` + "\n" + empty},
		{"unknown chain", noLinks + "\n" + `{"Path":"dep","Capabilities":[{"locations":[{"chainID":1}]}]}`},
		{"extra record", noLinks + "\n" + empty + "\n{}"},
		{"damaged trailer", noLinks + "\n" + empty},
		{"oversized after decompression", noLinks + "\n" + empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			z := gzip.NewWriter(&body)
			if _, err := z.Write([]byte(tc.records)); err != nil {
				t.Fatal(err)
			}
			if tc.name == "oversized after decompression" {
				padding := bytes.Repeat([]byte(" "), 32<<10)
				for range workingJSONLimit / len(padding) {
					if _, err := z.Write(padding); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.name == "damaged trailer" {
				body.Truncate(body.Len() - 1)
			}
			if err := writeCacheEntry(cache, workingSlot(key), key, body.Bytes(), workingCacheLimit); err != nil {
				t.Fatal(err)
			}
			if got := readWorking(cache, key, []string{"dep"}, review.HostTarget().String()); got.Packages != nil {
				t.Fatal("accepted invalid working report")
			}
		})
	}
}

func TestBaselineCache(t *testing.T) {
	t.Parallel()
	repo, parent := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "new", "cache")
	cache, err := openCapabilityCache(dir, repo)
	if err != nil || cache == nil {
		t.Fatalf("could not create private cache: %v", err)
	}
	defer cache.Close()
	base := capabilityBaseline{"example.org/dep": {Names: []string{"FILES"}}, "example.org/old": {Unavailable: "build constraints"}}
	key := sha256.Sum256([]byte("baseline"))
	other := key
	other[1]++ // same slot
	if err := writeBaseline(cache, key, base); err != nil {
		t.Fatal(err)
	}
	if got, err := readBaseline(cache, key); err != nil || !reflect.DeepEqual(got, base) {
		t.Fatalf("cache hit: %+v, %v", got, err)
	}
	if got, err := readBaseline(cache, other); err != nil || got != nil {
		t.Fatalf("key collision: %+v, %v", got, err)
	}
	var writers sync.WaitGroup
	for range 4 {
		writers.Go(func() { _ = writeBaseline(cache, other, capabilityBaseline{}) })
	}
	writers.Wait()
	if got, err := readBaseline(cache, other); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("concurrent replacement: %+v, %v", got, err)
	}
	if got, err := readBaseline(cache, key); err != nil || got != nil {
		t.Fatalf("stale key after replacement: %+v, %v", got, err)
	}
	if err := writeBaseline(cache, key, base); err != nil {
		t.Fatal(err)
	}
	name := baselineSlot(key)
	data, err := cache.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// A damaged but still valid JSON document must not change the comparison.
	data = bytes.Replace(data, []byte("FILES"), []byte("OTHER"), 1)
	if err := cache.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readBaseline(cache, key); err != nil || got != nil {
		t.Fatalf("accepted corrupt baseline: %+v, %v", got, err)
	}
	if err := writeCacheEntry(cache, baselineSlot(key), key, []byte("{"), baselineLimit); err != nil {
		t.Fatal(err)
	}
	if got, err := readBaseline(cache, key); got != nil || err == nil {
		t.Fatalf("accepted malformed baseline JSON: base=%+v err=%v", got, err)
	}
	if root, err := openCapabilityCache(filepath.Join(repo, "cache"), repo); root != nil || err == nil {
		t.Fatalf("accepted a cache inside the reviewed project: root=%v err=%v", root, err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(parent, "project")
		if err := os.Symlink(repo, link); err != nil {
			t.Fatal(err)
		}
		if root, err := openCapabilityCache(filepath.Join(link, "new", "cache"), repo); root != nil || err == nil {
			t.Fatalf("accepted a cache redirected into the project: root=%v err=%v", root, err)
		}
		if _, err := os.Stat(filepath.Join(repo, "new")); !os.IsNotExist(err) {
			t.Fatalf("created a cache directory inside the project: %v", err)
		}
	}
}

func TestCapabilityCacheReadOnlyParent(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix directory permissions")
	}
	dir := t.TempDir()
	parent := filepath.Join(dir, "vendorseal")
	if err := os.MkdirAll(filepath.Join(parent, "capslock"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0700); err != nil {
			t.Error(err)
		}
	})
	cache, err := openCapabilityCache(dir, t.TempDir())
	if err != nil || cache == nil {
		t.Fatalf("could not open the existing cache under a read-only parent: %v", err)
	}
	defer cache.Close()
	if err := cache.WriteFile("entry", []byte("scan"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilityCacheDirectoryLinks(t *testing.T) {
	t.Parallel()
	repo, parent, target := t.TempDir(), t.TempDir(), t.TempDir()
	link := filepath.Join(parent, "os-cache")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	root, err := openCapabilityCache(link, repo)
	if err != nil || root == nil {
		t.Fatalf("could not use redirected OS cache: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "vendorseal", "capslock")); err != nil {
		t.Fatalf("cache missing from OS cache directory: %v", err)
	}
	for _, path := range []string{"vendorseal", "vendorseal/capslock"} {
		t.Run(path, func(t *testing.T) {
			dir, target := t.TempDir(), t.TempDir()
			if err := os.Chmod(target, 0700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, filepath.FromSlash(path))
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if root, err := openCapabilityCache(dir, repo); root != nil || err == nil {
				if root != nil {
					root.Close()
				}
				t.Fatalf("followed a link below the OS cache directory: err=%v", err)
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Fatalf("alias target after cache open: %v, %v", entries, err)
			}
		})
	}
}
