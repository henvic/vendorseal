//go:build unix

package analysis

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
)

func TestPrivateCacheDirectory(t *testing.T) {
	t.Parallel()
	userCacheDir := t.TempDir()
	dir := filepath.Join(userCacheDir, "vendorseal", "capslock")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil || !review.IsPrivateDir(info) {
		t.Fatalf("private cache directory: %v", err)
	}
	// Use a stat snapshot to check a different owner without requiring chown.
	info.Sys().(*syscall.Stat_t).Uid++
	if review.IsPrivateDir(info) {
		t.Fatal("accepted a private directory owned by a different user")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if root, err := openCapabilityCache(userCacheDir, t.TempDir()); root != nil || err == nil {
		if root != nil {
			root.Close()
		}
		t.Fatalf("accepted a readable cache directory: err=%v", err)
	}
}
