package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestWebUsage(t *testing.T) {
	var help strings.Builder
	if err := run([]string{"web", "-h"}, false, io.Discard, &help); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"vendorseal web", "-base", "-module", "-port", "-no-browser"} {
		if !strings.Contains(help.String(), flag) {
			t.Errorf("missing %q in web help", flag)
		}
	}
	for _, args := range [][]string{{"web", "-port", "65536"}, {"web", "-print"}, {"web", "one", "two"}} {
		err := run(args, false, io.Discard, io.Discard)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("run(%q) = %v, want usageError", args, err)
		}
	}
}
