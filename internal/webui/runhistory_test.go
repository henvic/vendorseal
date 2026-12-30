package webui

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
)

func (s runStore) isLive(root *os.Root, id string) bool {
	if runLockKernelManaged {
		return isRunFileLocked(root, id+".lock")
	}
	return s.live.has(root, id)
}

func (s runStore) create(root *os.Root, record runRecord) error {
	_, err := s.createRun(root, record, false)
	return err
}

func TestRunStoreLifecycleAndActiveRuns(t *testing.T) {
	t.Parallel()
	userDir, repo := t.TempDir(), t.TempDir()
	checklist := reviewChecklist{userDir: userDir, repo: repo, project: repo}
	live := &activeRuns{}
	store := runStore{checklist: checklist, live: live}

	root, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const idA = "913bf04c-7332-4158-a7f3-a40e3da83c11"
	const idB = "913bf04c-7332-4158-a7f3-a40e3da83c12"
	now := time.Now().UTC().Truncate(time.Second)

	recA := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{ID: idA, Scope: "all", Provider: "codex", State: "running"},
			Started:  now.Add(-time.Minute),
			PID:      os.Getpid(),
		},
		runDetail: runDetail{
			Modules: []webAIJob{{ID: idA, Target: "example.org/dep", State: "running"}},
		},
	}
	releaseA, err := store.createLive(root, recA)
	if err != nil {
		t.Fatalf("createLive recA: %v", err)
	}
	if err := store.create(root, recA); !errors.Is(err, fs.ErrExist) {
		releaseA()
		t.Fatalf("duplicate create = %v, want fs.ErrExist", err)
	}

	// While owned by a live worker, reading keeps running state.
	gotLive, err := store.read(root, idA, true)
	if err != nil {
		releaseA()
		t.Fatal(err)
	}
	if gotLive.Job.State != "running" || gotLive.Job.Done || gotLive.Modules[0].State != "running" {
		releaseA()
		t.Fatalf("live run recovered prematurely: %+v", gotLive)
	}
	releaseA()

	// Fallback in-process activeRuns tracker compare-and-delete behavior.
	secondRoot, err := store.open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer secondRoot.Close()
	live.mark(root, idA)
	live.unmark(secondRoot, idA)
	if !live.has(root, idA) {
		t.Fatal("unmark with wrong root handle cleared active run")
	}
	live.unmark(root, idA)
	if live.has(root, idA) {
		t.Fatal("unmark with owner root did not clear active run")
	}

	// Once released, unfinished checkpoints recover as interrupted.
	gotRecovered, err := store.read(root, idA, true)
	if err != nil {
		t.Fatal(err)
	}
	if gotRecovered.Job.State != "interrupted" || !gotRecovered.Job.Done || gotRecovered.Modules[0].State != "interrupted" {
		t.Fatalf("released run = %+v, want interrupted", gotRecovered)
	}

	// Listing returns runs sorted newest-first and ignores corrupt siblings.
	recB := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{ID: idB, Scope: "all", Provider: "codex", State: "complete", webAIProgress: webAIProgress{Done: true}},
			Started:  now,
		},
	}
	if err := store.create(root, recB); err != nil {
		t.Fatalf("create recB: %v", err)
	}
	if err := root.WriteFile("913bf04c-7332-4158-a7f3-a40e3da83c99.json", []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	runs, err := store.list(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].ID != idB || runs[1].ID != idA {
		t.Fatalf("listed runs = %+v, want [%s, %s]", runs, idB, idA)
	}
}

func TestSameProcessServersShareActiveRuns(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	started := make(chan struct{})
	release := make(chan struct{})
	a.shared.aiBatchRun = func(ctx context.Context, _ string, _ ai.Options, _ ai.Batch) (map[int][]review.Note, string, error) {
		close(started)
		select {
		case <-release:
			return nil, "gpt-test", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	muxA := http.NewServeMux()
	a.routes(muxA)

	var job webAIJob
	webRequest(t, muxA, "/api/ai-review", webAIRequest{Scope: "all", Provider: "codex", Model: "gpt-test"}, http.StatusOK, &job)
	<-started

	// A second independent webAPI in the same process sharing the project must
	// see the live run as running and reject concurrent Continue requests.
	b := newWebAPI(t.Context(), a.shared.review, a.index.Base, "")
	b.shared.checklist = a.shared.checklist
	if !runLockKernelManaged {
		b.shared.activeRuns = a.shared.activeRuns
	}
	b.index.AIProviders = a.index.AIProviders
	b.shared.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
		t.Error("second server invoked provider concurrently for active run")
		return nil, "", nil
	}
	muxB := http.NewServeMux()
	b.routes(muxB)

	var seen runRecord
	webRequest(t, muxB, "/api/ai-runs?id="+job.ID, nil, http.StatusOK, &seen)
	if seen.Job.State != "running" || seen.Job.Done {
		t.Fatalf("second server misclassified active run: %+v", seen.Job)
	}
	webRequest(t, muxB, "/api/ai-job/continue", map[string]string{"id": job.ID}, http.StatusConflict, nil)

	close(release)
	a.tasks.wait()
	b.tasks.wait()

	var finished runRecord
	webRequest(t, muxB, "/api/ai-runs?id="+job.ID, nil, http.StatusOK, &finished)
	if finished.Job.State != "complete" || !finished.Job.Done {
		t.Fatalf("completed run seen by second server = %+v, want complete", finished.Job)
	}
}

func TestClaimContinuationAndCreateLiveMarkOwnershipUnderLock(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c20"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	storeA := a.runStore()
	rootA, err := storeA.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer rootA.Close()

	// createLive marks ownership before releasing the lock.
	const liveID = "913bf04c-7332-4158-a7f3-a40e3da83c21"
	releaseLive, err := storeA.createLive(rootA, runRecord{
		Job: runSummary{
			webAIJob: webAIJob{ID: liveID, Scope: "all", Provider: "codex", State: "running"},
			Started:  time.Now().UTC(),
			PID:      os.Getpid(),
		},
	})
	if err != nil {
		t.Fatalf("createLive: %v", err)
	}
	defer releaseLive()
	if !storeA.isLive(rootA, liveID) {
		t.Fatal("createLive returned without marking run live")
	}

	// claimContinuation marks ownership before releasing the lock, blocking a
	// second server even before prepareReviewJob runs.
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
	if err := storeA.create(rootA, rec); err != nil {
		t.Fatalf("create canceled run: %v", err)
	}
	_, _, _, releaseClaim, err := a.claimContinuation(t.Context(), storeA, rootA, id)
	if err != nil {
		t.Fatalf("claimContinuation A: %v", err)
	}
	defer releaseClaim()
	if !storeA.isLive(rootA, id) {
		t.Fatal("claimContinuation returned without marking run live")
	}

	b := newWebAPI(t.Context(), a.shared.review, a.index.Base, "")
	b.shared.checklist = a.shared.checklist
	if !runLockKernelManaged {
		b.shared.activeRuns = a.shared.activeRuns
	}
	b.index.AIProviders = a.index.AIProviders
	storeB := b.runStore()
	rootB, err := storeB.open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer rootB.Close()
	if _, _, _, _, err := b.claimContinuation(t.Context(), storeB, rootB, id); err == nil {
		t.Fatal("second server claimed run already owned after claimContinuation")
	} else if _, ok := errors.AsType[conflictError](err); !ok {
		t.Fatalf("second claim error = %v, want conflictError", err)
	}
}

func TestActiveRunsEquivalentDirectoryPaths(t *testing.T) {
	t.Parallel()
	parent, repo := t.TempDir(), t.TempDir()
	mixedDir := filepath.Join(parent, "MixedCase")
	if err := os.MkdirAll(mixedDir, 0700); err != nil {
		t.Fatal(err)
	}
	live := &activeRuns{}
	storeA := runStore{checklist: reviewChecklist{userDir: mixedDir, repo: repo, project: repo}, live: live}
	rootA, err := storeA.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer rootA.Close()

	const id = "913bf04c-7332-4158-a7f3-a40e3da83c30"
	rec := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{ID: id, Scope: "all", Provider: "codex", State: "running"},
			Started:  time.Now().UTC(),
			PID:      os.Getpid(),
		},
	}
	release, err := storeA.createLive(rootA, rec)
	if err != nil {
		t.Fatalf("createLive: %v", err)
	}
	defer release()

	checkAlias := func(t *testing.T, aliasDir string) {
		t.Helper()
		storeB := runStore{checklist: reviewChecklist{userDir: aliasDir, repo: repo, project: repo}, live: live}
		rootB, err := storeB.open(false)
		if err != nil {
			t.Fatal(err)
		}
		defer rootB.Close()
		got, err := storeB.read(rootB, id, true)
		if err != nil {
			t.Fatal(err)
		}
		if got.Job.State != "running" || got.Job.Done {
			t.Fatalf("alias path %q (root %q vs %q) misclassified active run: %+v", aliasDir, rootB.Name(), rootA.Name(), got.Job)
		}
	}

	// Symlinked config directory pointing to the same physical directory.
	linkDir := filepath.Join(parent, "alias-config")
	if err := os.Symlink(mixedDir, linkDir); err == nil {
		t.Run("symlink alias", func(t *testing.T) {
			checkAlias(t, linkDir)
		})
	}

	// Differently-cased path on case-insensitive filesystems (e.g. macOS APFS).
	lowerDir := filepath.Join(parent, strings.ToLower("MixedCase"))
	infoA, errA := os.Stat(mixedDir)
	infoB, errB := os.Stat(lowerDir)
	if errA == nil && errB == nil && os.SameFile(infoA, infoB) {
		t.Run("case-insensitive alias", func(t *testing.T) {
			checkAlias(t, lowerDir)
		})
	}
}

func TestRunStoreLockRecoversFromStaleLockFileAndRejectsLiveContention(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c40"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	store := a.runStore()
	root, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Publish an interrupted run and leave an unlocked .lock file behind,
	// simulating a process crashing between creating the lock and releasing it.
	rec := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{
				ID: id, Scope: "all", Provider: "codex", State: "running",
				webAIProgress: webAIProgress{Total: 1, Model: "gpt-test"},
			},
			Started: time.Now().UTC(),
			PID:     os.Getpid(),
		},
		runDetail: runDetail{
			Checkpoint: &runCheckpoint{Files: map[string]bool{a.shared.files[0].ComparisonID(): false}, Model: "gpt-test"},
			Modules:    []webAIJob{{ID: id, Target: dep, State: "running", webAIProgress: webAIProgress{Total: 1}}},
		},
	}
	if err := store.create(root, rec); err != nil {
		t.Fatalf("create interrupted run: %v", err)
	}
	if err := root.WriteFile(id+".lock", nil, 0600); err != nil {
		t.Fatalf("write stale lock file: %v", err)
	}

	// While another holder owns the OS lock, contention must return fs.ErrExist / 409.
	unlock, err := store.lock(root, id)
	if err != nil {
		t.Fatalf("lock over stale unlocked file failed: %v", err)
	}
	if _, err := store.lock(root, id); !errors.Is(err, fs.ErrExist) {
		unlock()
		t.Fatalf("concurrent lock = %v, want fs.ErrExist", err)
	}
	if _, _, _, _, err := a.claimContinuation(t.Context(), store, root, id); err == nil {
		unlock()
		t.Fatal("claimContinuation succeeded while lock held")
	} else if _, ok := errors.AsType[conflictError](err); !ok {
		unlock()
		t.Fatalf("claimContinuation while locked = %v, want conflictError", err)
	}
	unlock()

	// After the lock holder releases (or dies), the leftover .lock file must
	// not block continuing the interrupted run.
	_, _, _, release, err := a.claimContinuation(t.Context(), store, root, id)
	if err != nil {
		t.Fatalf("claimContinuation after stale lock release: %v", err)
	}
	release()
}

func TestRecoverStateIgnoresRecycledPIDWithoutOSLock(t *testing.T) {
	t.Parallel()
	if !runLockKernelManaged {
		t.Skip("requires kernel-managed run locks")
	}
	const dep = "example.org/dep"
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c50"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	store := a.runStore()
	root, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Use the parent PID as an unrelated live process to simulate PID recycling
	// after an earlier vendorseal worker crashed and the kernel released its lock.
	otherLivePID := os.Getppid()
	if otherLivePID <= 0 || otherLivePID == os.Getpid() {
		t.Skip("no distinct live parent PID available")
	}
	rec := runRecord{
		Job: runSummary{
			webAIJob: webAIJob{
				ID: id, Scope: "all", Provider: "codex", State: "running",
				webAIProgress: webAIProgress{Total: 1, Model: "gpt-test"},
			},
			Started: time.Now().UTC(),
			PID:     otherLivePID,
		},
		runDetail: runDetail{
			Checkpoint: &runCheckpoint{Files: map[string]bool{a.shared.files[0].ComparisonID(): false}, Model: "gpt-test"},
			Modules:    []webAIJob{{ID: id, Target: dep, State: "running", webAIProgress: webAIProgress{Total: 1}}},
		},
	}
	if err := store.create(root, rec); err != nil {
		t.Fatalf("create recycled-PID checkpoint: %v", err)
	}

	got, err := store.read(root, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Job.Done || got.Job.State != "interrupted" || got.Modules[0].State != "interrupted" {
		t.Fatalf("recycled-PID checkpoint without OS lock = %+v, want interrupted", got.Job)
	}

	_, _, _, release, err := a.claimContinuation(t.Context(), store, root, id)
	if err != nil {
		t.Fatalf("claimContinuation for recycled-PID interrupted run: %v", err)
	}
	defer release()

	live, err := store.read(root, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if live.Job.Done || live.Job.State != "running" {
		t.Fatalf("claimed run while OS lock held = %+v, want running", live.Job)
	}
}
