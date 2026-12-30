package webui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestTaskScopeLifecycle(t *testing.T) {
	t.Parallel()

	var scope taskScope
	if scope.stopping() {
		t.Fatal("fresh taskScope reported stopping")
	}

	doneBefore := scope.done()
	select {
	case <-doneBefore:
		t.Fatal("done closed before stop")
	default:
	}

	// Regular cancel unregisters itself from the cancel table.
	c1, cancel1 := scope.withCancel()
	cancel1()
	if !errors.Is(c1.Err(), context.Canceled) {
		t.Fatalf("c1.Err() = %v, want context.Canceled", c1.Err())
	}
	scope.mu.Lock()
	remaining := len(scope.cancels)
	scope.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("cancels map still has %d entries after cancel", remaining)
	}

	// Active derived contexts and goRun tasks are canceled by stop.
	parent, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	c2, cancel2 := scope.withTimeout(time.Hour)
	defer cancel2()
	c3, cancel3 := scope.deriveCancel(parent)
	defer cancel3()

	started := make(chan struct{})
	var goRunErr error
	scope.goRun(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		goRunErr = ctx.Err()
	})
	<-started

	scope.stop()
	scope.stop() // idempotent
	scope.wait()

	if !scope.stopping() {
		t.Fatal("taskScope did not report stopping after stop")
	}
	select {
	case <-doneBefore:
	default:
		t.Fatal("done channel from before stop was not closed")
	}
	select {
	case <-scope.done():
	default:
		t.Fatal("done channel after stop was not already closed")
	}
	for name, err := range map[string]error{"withTimeout": c2.Err(), "deriveCancel": c3.Err(), "goRun": goRunErr} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s err = %v, want context.Canceled", name, err)
		}
	}

	// Contexts and goRun started after stop still run cleanup with a canceled context.
	afterCtx, afterCancel := scope.withCancel()
	defer afterCancel()
	if !errors.Is(afterCtx.Err(), context.Canceled) {
		t.Fatalf("withCancel after stop = %v, want context.Canceled", afterCtx.Err())
	}
	var afterRunErr error
	scope.goRun(func(ctx context.Context) {
		afterRunErr = ctx.Err()
	})
	scope.wait()
	if !errors.Is(afterRunErr, context.Canceled) {
		t.Fatalf("goRun after stop = %v, want context.Canceled", afterRunErr)
	}
}

func TestWebSessionStopCancelsActiveTasksAndReload(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	userDir := t.TempDir()
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	base := testrepo.Tree(t, dir)

	reloadEntered := make(chan struct{})
	var reloadErr error
	var calls int
	open := func(ctx context.Context) (*webAPI, error) {
		calls++
		if calls > 1 {
			close(reloadEntered)
			<-ctx.Done()
			reloadErr = ctx.Err()
			return nil, ctx.Err()
		}
		r, err := review.Open(ctx, dir, review.Options{Base: base, IncludeUnchanged: true, Env: testReviewEnv()})
		if err != nil {
			return nil, err
		}
		return openWebAPI(ctx, r, apiConfig{
			project:         "example.org/app",
			base:            base,
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
		}), nil
	}
	session := newWebSession(open)
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("session.Close: %v", err)
		}
	})
	if err := session.openInitial(t.Context(), open); err != nil {
		t.Fatal(err)
	}

	taskStarted := make(chan struct{})
	taskCanceled := make(chan error, 1)
	session.current.api.tasks.goRun(func(ctx context.Context) {
		close(taskStarted)
		<-ctx.Done()
		taskCanceled <- ctx.Err()
	})
	<-taskStarted

	reloadDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		session.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
		reloadDone <- w
	}()
	<-reloadEntered

	session.stop()

	select {
	case err := <-taskCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("active task err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session.stop did not cancel active background task")
	}
	select {
	case <-reloadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("session.stop did not cancel in-flight reload")
	}
	if !errors.Is(reloadErr, context.Canceled) {
		t.Fatalf("reload loadCtx err = %v, want context.Canceled", reloadErr)
	}
}

func TestRemainingReviewRespectsRequestContext(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	rec := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{
				Scope: "file", Target: dep, Provider: "codex",
				webAIProgress: webAIProgress{Total: 1, Model: "gpt-test"},
			},
			FilePath: dep + "/a.go",
		},
		runDetail: runDetail{
			Checkpoint: &runCheckpoint{
				Files:   map[string]bool{a.shared.files[0].ComparisonID(): false},
				PatchID: "patch-1",
				Model:   "gpt-test",
			},
			Modules: []webAIJob{{Target: dep, State: "canceled", webAIProgress: webAIProgress{Total: 1}}},
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := a.remainingReview(ctx, &rec); !errors.Is(err, context.Canceled) {
		t.Fatalf("remainingReview with canceled ctx = %v, want context.Canceled", err)
	}
}

func TestAttachedSingleFileReviewShutdownVsClientCancel(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	for _, tc := range []struct {
		name      string
		shutdown  bool
		wantState string
	}{
		{"shutdown interrupts", true, "interrupted"},
		{"client disconnect cancels", false, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
			started := make(chan struct{})
			a.shared.aiFileRun = func(ctx context.Context, _ string, _ ai.Options, _ review.Change, _ review.View, _ []string) ([]review.Note, string, error) {
				close(started)
				<-ctx.Done()
				return nil, "", ctx.Err()
			}
			mux := http.NewServeMux()
			a.routes(mux)
			v, err := a.shared.review.CachedFile(t.Context(), a.shared.files[0])
			if err != nil {
				t.Fatal(err)
			}

			reqCtx, cancelReq := context.WithCancel(t.Context())
			defer cancelReq()
			body := `{"file":0,"patchID":"` + v.PatchID + `","provider":"codex","model":"gpt-test"}`
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/ai-review", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				mux.ServeHTTP(rec, req)
			}()
			select {
			case <-started:
			case <-done:
				t.Fatalf("request exited before invoking aiFileRun: %d %s", rec.Code, rec.Body)
			}

			if tc.shutdown {
				a.tasks.stop()
				cancelReq()
			} else {
				cancelReq()
			}
			<-done
			a.tasks.wait()

			var runs []runSummary
			webRequest(t, mux, "/api/ai-runs", nil, http.StatusOK, &runs)
			if len(runs) != 1 || runs[0].State != tc.wantState {
				t.Fatalf("persisted runs = %+v, want single %q run", runs, tc.wantState)
			}
		})
	}
}

func TestContinueRunCanceledRequestSkipsProvider(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c60"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	var invoked atomic.Bool
	a.shared.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
		invoked.Store(true)
		return nil, "gpt-test", nil
	}

	store := a.runStore()
	root, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rec := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{
				ID: id, Scope: "all", Provider: "codex", State: "canceled",
				webAIProgress: webAIProgress{Total: 1, Model: "gpt-test", Done: true},
			},
			Started: time.Now().UTC(),
			PID:     os.Getpid(),
		},
		runDetail: runDetail{
			Checkpoint: &runCheckpoint{Files: map[string]bool{a.shared.files[0].ComparisonID(): false}, Model: "gpt-test"},
			Modules:    []webAIJob{{ID: id, Target: dep, State: "canceled", webAIProgress: webAIProgress{Total: 1, Done: true}}},
		},
	}
	if err := store.create(root, rec); err != nil {
		t.Fatalf("create run: %v", err)
	}

	mux := http.NewServeMux()
	a.routes(mux)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(canceledCtx, http.MethodPost, "/api/ai-job/continue", strings.NewReader(`{"id":"`+id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	a.tasks.wait()

	if w.Code == http.StatusOK {
		t.Fatalf("POST /api/ai-job/continue with canceled ctx returned 200: %s", w.Body)
	}
	if invoked.Load() {
		t.Fatal("canceled continuation request invoked the AI provider")
	}
	got, err := store.read(root, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Job.State != "canceled" || !got.Job.Done {
		t.Fatalf("persisted run after canceled continue = %+v, want canceled", got.Job)
	}

	// claimContinuation directly also rejects a canceled context for multi-file runs.
	if _, _, _, _, err := a.claimContinuation(canceledCtx, store, root, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("claimContinuation with canceled ctx = %v, want context.Canceled", err)
	}
}
