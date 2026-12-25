//go:build linux

package nativebroker

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Only the disposable fixture supplies these numeric identities. This never
// changes ownership in an operator's live app trees.
func TestNormalizeLive(t *testing.T) {
	if os.Getenv("NATIVE_BROKER_TEST_ROOT") != "1" || os.Geteuid() != 0 {
		t.Skip("disposable root fixture is not configured")
	}
	const control, app, gid = 22100, 22101, 22101
	t.Run("controller hardlink cannot widen secret permissions", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "app")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		secret := filepath.Join(base, "secret")
		if err := os.WriteFile(secret, []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(secret, control, control); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(secret, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if err := normalize(root, control, app, gid); err == nil {
			t.Fatal("private controller hardlink was accepted")
		}
		info, err := os.Stat(secret)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatal("secret permissions changed")
		}
	})
	t.Run("symlink target remains private", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "app")
		os.Mkdir(root, 0700)
		secret := filepath.Join(base, "secret")
		os.WriteFile(secret, []byte("synthetic"), 0600)
		if err := os.Symlink(secret, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if err := normalize(root, control, app, gid); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(secret)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("symlink target permissions changed")
		}
	})
	t.Run("app hardlinks retain controller backup access", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "a")
		os.WriteFile(file, []byte("synthetic"), 0600)
		os.Chown(file, app, gid)
		if err := os.Link(file, filepath.Join(root, "b")); err != nil {
			t.Fatal(err)
		}
		if err := normalize(root, control, app, gid); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0660 {
			t.Fatal("app hardlink permissions incorrect")
		}
	})
	t.Run("sockets and FIFOs an app left behind are skipped", func(t *testing.T) {
		root := t.TempDir()
		fifo, sock, file := filepath.Join(root, "a-fifo"), filepath.Join(root, "b.sock"), filepath.Join(root, "c-file")
		if err := unix.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		os.WriteFile(file, []byte("synthetic"), 0600)
		for _, path := range []string{fifo, sock, file} {
			if err := os.Chown(path, app, gid); err != nil {
				t.Fatal(err)
			}
		}
		if err := normalize(root, control, app, gid); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0660 {
			t.Fatalf("file beside them was not prepared: %v %v", info, err)
		}
	})
	t.Run("device nodes are refused", func(t *testing.T) {
		root := t.TempDir()
		if err := unix.Mknod(filepath.Join(root, "null"), unix.S_IFCHR|0600, int(unix.Mkdev(1, 3))); err != nil {
			t.Skipf("fixture cannot create device nodes: %v", err)
		}
		if err := normalize(root, control, app, gid); err == nil {
			t.Fatal("device node was accepted")
		}
	})
	t.Run("one app's contents do not fail preparation", func(t *testing.T) {
		base, err := os.MkdirTemp("/var/lib", "shinyhub-prepare-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
		if err := os.Chmod(base, 0711); err != nil {
			t.Fatal(err)
		}
		server := &Server{policy: Policy{ControlUID: control}}
		for id := range int64(2) {
			var roots [3]string
			for i, kind := range []string{"bundle", "data", "cache"} {
				roots[i] = filepath.Join(base, fmt.Sprintf("%d-%s", id, kind))
				if err := os.Mkdir(roots[i], 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chown(roots[i], control, control); err != nil {
					t.Fatal(err)
				}
			}
			server.policy.Apps = append(server.policy.Apps, App{ID: id + 1, UID: app, GID: gid, BundleRoot: roots[0], DataRoot: roots[1], CacheRoot: roots[2]})
		}
		foreign := filepath.Join(server.policy.Apps[0].DataRoot, "foreign")
		healthy := filepath.Join(server.policy.Apps[1].DataRoot, "healthy")
		for path, owner := range map[string]int{foreign: 22102, healthy: app} {
			if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(path, owner, owner); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := server.dispatch(t.Context(), Request{Op: "prepare"}, nil); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if info, err := os.Stat(healthy); err != nil || info.Mode().Perm() != 0660 {
			t.Errorf("healthy app was not prepared: %v %v", info, err)
		}
		if info, err := os.Stat(foreign); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("foreign file was changed: %v %v", info, err)
		}
	})
	t.Run("another app's inodes are refused", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "foreign")
		os.WriteFile(file, []byte("synthetic"), 0600)
		os.Chown(file, 22102, 22102)
		if err := normalize(root, control, app, gid); err == nil {
			t.Fatal("foreign inode was accepted")
		}
	})
}
