package webui

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/henvic/vendorseal/internal/review"
)

func (a *webAPI) serveModuleVersions(w http.ResponseWriter, r *http.Request) {
	files := a.files
	if query := r.URL.Query(); query.Has("module") {
		dep, ok := a.index.ModuleDependencies[query.Get("module")]
		if !ok || dep.base {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown working module")})
			return
		}
		// All current files of a module share the same captured version.
		i := slices.IndexFunc(files, func(c review.Change) bool {
			return c.Module == dep.name && c.NewVersion != ""
		})
		if i < 0 {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("no current version for this module")})
			return
		}
		files = files[i : i+1]
	}
	defer pauseWriteDeadline(w)()
	ctx, cancel := context.WithTimeout(r.Context(), webScanTimeout)
	defer cancel()
	select {
	case a.versions <- struct{}{}:
		defer func() { <-a.versions }()
	case <-ctx.Done():
		webJSON(w, nil, ctx.Err())
		return
	}
	result, err := a.review.NewerVersions(ctx, files)
	webJSON(w, result, err)
}
