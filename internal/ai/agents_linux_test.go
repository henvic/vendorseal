package ai

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestAgySessionBus(t *testing.T) {
	t.Parallel()
	project, home := t.TempDir(), t.TempDir()
	userHome := t.TempDir()
	temp := t.TempDir()
	runtimeDir := filepath.Join(temp, "runtime +,;~")
	if err := os.Mkdir(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(runtimeDir, "bus"), filepath.Join(project, "bus")} {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
	}
	redirect := filepath.Join(temp, "redirect")
	if err := os.Symlink(project, redirect); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(temp, "file")
	if err := os.WriteFile(regular, nil, 0600); err != nil {
		t.Fatal(err)
	}

	const guid = "0123456789abcdef0123456789abcdef"
	physicalTemp, err := filepath.EvalSymlinks(temp)
	if err != nil {
		t.Fatal(err)
	}
	bus := "unix:path=" + escapeBusValue(physicalTemp) + "/runtime%20%2B%2C%3B%7E/bus"
	for _, tc := range []struct{ name, address, runtimeDir, want string }{
		{"desktop runtime", "", runtimeDir, bus},
		{"path with guid", bus + ",guid=" + guid, "", bus + ",guid=" + guid},
		{"abstract with guid", "unix:guid=" + guid + ",abstract=desktop%2Cbus", "", "unix:abstract=desktop%2Cbus,guid=" + guid},
		{"relative runtime", "", "relative", ""},
		{"checkout socket", "", project, ""},
		{"redirect into checkout", "", redirect, ""},
		{"regular file", "unix:path=" + escapeBusValue(regular), "", ""},
		{"invalid encoding", "unix:abstract=%xx", "", ""},
		{"missing socket", "unix:path=" + escapeBusValue(temp) + "/missing", "", ""},
		{"relative socket", "unix:path=relative", "", ""},
		{"multiple sockets", bus + ",abstract=other", "", ""},
		{"invalid guid", bus + ",guid=bad", "", ""},
		{"alternative transport", bus + ";autolaunch:", "", ""},
		{"explicit remote", "tcp:host=localhost,port=123", runtimeDir, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Env{
				HomeDir:               userHome,
				DBusSessionBusAddress: tc.address,
				XDGRuntimeDir:         tc.runtimeDir,
			}
			base := []string{"HOME=" + home}
			got, err := agentLoginEnv(cfg, project, home, "agy", base)
			want := slices.Clone(base)
			if tc.want != "" {
				want = append(want, "DBUS_SESSION_BUS_ADDRESS="+tc.want)
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("login environment = %v, %v; want %v", got, err, want)
			}
		})
	}
}
