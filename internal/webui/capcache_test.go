package webui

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
	stage := func() *review.ScanProject {
		t.Helper()
		p, err := r.StageBase(t.Context(), t.TempDir())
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
	p := stage()
	original := key(p)
	mod := stage()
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
	if got := key(stage()); got != original {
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
	if got := key(p); got == last {
		t.Fatal("changed Go configuration reused the preceding key")
	}
}

func TestWorkingCache(t *testing.T) {
	cache, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	key := sha256.Sum256([]byte("working snapshot"))
	targets := []string{"example.org/dep", "example.org/empty"}
	scan := capabilityScan{
		chains: []chainLink{
			{unique.Make(webSymbol{Function: "os.Open"}), 0},
			{unique.Make(webSymbol{Function: "dep.Read", DocURL: "https://pkg.go.dev/example.org/dep#Read"}), 1},
		},
		packages: capabilityReports{
			targets[0]: {Platform: capabilityPlatform, LocationWarning: "Ambiguous call sites.", Capabilities: []webCapability{{
				Name: "FILES", Type: "transitive", Locations: []webCapabilityLocation{{
					webLocation: webLocation{Path: "example.org/dep/dep.go", Line: 5, Function: "dep.Load"}, Column: 12, ChainID: 2,
				}},
			}}},
			targets[1]: {Platform: capabilityPlatform, Capabilities: []webCapability{}},
		},
	}
	writeWorking(cache, key, targets, scan)
	if got := readWorking(cache, key, targets); !reflect.DeepEqual(got, scan) {
		t.Fatalf("restored scan = %+v, want %+v", got, scan)
	}
	for _, changed := range [][]string{targets[:1], {targets[0], "example.org/other"}} {
		if got := readWorking(cache, key, changed); got.packages != nil {
			t.Fatalf("restored scan with different roots %v", changed)
		}
	}
	other := key
	other[1]++ // same slot
	if got := readWorking(cache, other, targets); got.packages != nil {
		t.Fatal("restored scan from another snapshot")
	}
}

func TestInvalidWorkingCache(t *testing.T) {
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
			writeCacheEntry(cache, workingSlot(key), key, body.Bytes(), workingCacheLimit)
			if got := readWorking(cache, key, []string{"dep"}); got.packages != nil {
				t.Fatal("accepted invalid working report")
			}
		})
	}
}

func TestBaselineCache(t *testing.T) {
	repo, parent := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "new", "cache")
	cache := openCapabilityCache(dir, repo)
	if cache == nil {
		t.Fatal("could not create private cache")
	}
	defer cache.Close()
	base := capabilityBaseline{"example.org/dep": {Names: []string{"FILES"}}, "example.org/old": {Unavailable: "build constraints"}}
	key := sha256.Sum256([]byte("baseline"))
	other := key
	other[1]++ // same slot
	writeBaseline(cache, key, base)
	if got := readBaseline(cache, key); !reflect.DeepEqual(got, base) || readBaseline(cache, other) != nil {
		t.Fatalf("cache hit or key collision: %+v", got)
	}
	var writers sync.WaitGroup
	for range 4 {
		writers.Go(func() { writeBaseline(cache, other, capabilityBaseline{}) })
	}
	writers.Wait()
	if got := readBaseline(cache, other); got == nil || len(got) != 0 || readBaseline(cache, key) != nil {
		t.Fatalf("concurrent replacement: %+v", got)
	}
	writeBaseline(cache, key, base)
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
	if readBaseline(cache, key) != nil {
		t.Fatal("accepted corrupt baseline")
	}
	if openCapabilityCache(filepath.Join(repo, "cache"), repo) != nil {
		t.Fatal("accepted a cache inside the reviewed project")
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(parent, "project")
		if err := os.Symlink(repo, link); err != nil {
			t.Fatal(err)
		}
		if openCapabilityCache(filepath.Join(link, "new", "cache"), repo) != nil {
			t.Fatal("accepted a cache redirected into the project")
		}
		if _, err := os.Stat(filepath.Join(repo, "new")); !os.IsNotExist(err) {
			t.Fatalf("created a cache directory inside the project: %v", err)
		}
	}
}

func TestCapabilityCacheReadOnlyParent(t *testing.T) {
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
	cache := openCapabilityCache(dir, t.TempDir())
	if cache == nil {
		t.Fatal("could not open the existing cache under a read-only parent")
	}
	defer cache.Close()
	if err := cache.WriteFile("entry", []byte("scan"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilityCacheDirectoryLinks(t *testing.T) {
	repo, parent, target := t.TempDir(), t.TempDir(), t.TempDir()
	link := filepath.Join(parent, "os-cache")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	root := openCapabilityCache(link, repo)
	if root == nil {
		t.Fatal("could not use redirected OS cache")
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
			if root := openCapabilityCache(dir, repo); root != nil {
				root.Close()
				t.Fatal("followed a link below the OS cache directory")
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Fatalf("alias target after cache open: %v, %v", entries, err)
			}
		})
	}
}
