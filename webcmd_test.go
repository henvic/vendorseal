package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestWebUsage(t *testing.T) {
	t.Parallel()
	var help strings.Builder
	if err := run([]string{"-h"}, io.Discard, &help); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"vendorseal scan", "-base", "-local", "-module", "-port", "-no-browser", "-skip"} {
		if !strings.Contains(help.String(), flag) {
			t.Errorf("missing %q in web help", flag)
		}
	}
	if strings.Contains(help.String(), "vendorseal diff") {
		t.Errorf("unexpected diff command in help: %s", &help)
	}
	for _, args := range [][]string{
		{"-port", "65536"}, {"-port", "-1"}, {"-print"}, {"one", "two"},
		{"web", "-no-browser"}, {"diff", "-no-browser"},
		{"-skip", ""}, {"-skip", "unknown"}, {"-skip", "capslock,"}, {"-skip", "capslock,unknown"},
		{"scan", "-skip", "capslock"}, {"scan", "-local"},
	} {
		err := run(args, io.Discard, io.Discard)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("run(%q) = %v, want usageError", args, err)
		}
	}
}

func TestSkipScanners(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		values             []string
		wantCaps, wantVuln bool
	}{
		{[]string{"capslock"}, true, false},
		{[]string{"govulncheck"}, false, true},
		{[]string{"capslock,govulncheck"}, true, true},
		{[]string{"govulncheck, capslock"}, true, true},
		{[]string{"capslock", "govulncheck"}, true, true},
	} {
		var skip skipScanners
		for _, v := range tc.values {
			if err := skip.add(v); err != nil {
				t.Fatalf("skip.add(%q) unexpected error: %v", v, err)
			}
		}
		if skip.capslock != tc.wantCaps || skip.govulncheck != tc.wantVuln {
			t.Errorf("skip(%v) = %+v, want capslock=%t govulncheck=%t", tc.values, skip, tc.wantCaps, tc.wantVuln)
		}
	}
}
