//go:build linux

// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kata

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"go.ate.dev/substrate/internal/nodepath"
	"go.ate.dev/substrate/internal/roottest"
)

func TestMountinfoOpenFailure(t *testing.T) {
	roottest.Require(t, "bind mounts")
	path := t.TempDir()
	socket := filepath.Join(path, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	mountinfo := fmt.Sprintf("/proc/%d/mountinfo", os.Getpid())
	snapshot, err := selfMountPoints()
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(socket, mountinfo, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(mountinfo, unix.MNT_DETACH); err != nil {
			t.Error(err)
		}
	})

	sandbox := t.TempDir()
	removeSandboxDirs(context.Background(), []string{sandbox})
	if _, err := os.Lstat(sandbox); err != nil {
		t.Fatalf("sandbox must stay when mountinfo cannot open: %v", err)
	}
	removeSandboxDirsFromSnapshot(context.Background(), []string{sandbox}, snapshot)
	if _, err := os.Lstat(sandbox); err != nil {
		t.Fatalf("sandbox must stay when the second mountinfo read fails: %v", err)
	}
}

func TestIsSandboxProcess(t *testing.T) {
	const id = "0e16c0fa-5c06-4b48-8742-4068635c08c1"
	// atelet stages each actor's VMM under that actor's own directory.
	staged := nodepath.ActorsDir + "/" + id + "/sandbox-assets/cloud-hypervisor"
	const other = "7d3b1a9c-2e4f-4a6b-9c8d-0f1e2d3c4b5a"
	otherStaged := nodepath.ActorsDir + "/" + other + "/sandbox-assets/cloud-hypervisor"
	argv := func(args ...string) string { return strings.Join(args, "\x00") + "\x00" }
	for _, tc := range []struct {
		name    string
		cmdline string
		exe     string
		want    bool
	}{
		{"staged VMM", argv(staged, "--api-socket", "/run/vc/vm/"+id+"/clh-api.sock"), staged, true},
		{"staged virtiofsd", argv(staged, "--socket-path=/run/vc/vm/"+id+"/virtiofsd.sock"), staged, true},
		{"VMM by name", argv("cloud-hypervisor", "--api-socket", "/run/vc/vm/"+id+"/clh-api.sock"), "/usr/bin/cloud-hypervisor", true},
		{"another sandbox", argv(otherStaged, "--api-socket", "/run/vc/vm/"+other+"/clh-api.sock"), otherStaged, false},
		{"another sandbox's VMM naming the id", argv(otherStaged, "--api-socket", "/run/vc/vm/"+other+"/clh-api.sock", "--log", "/tmp/"+id), otherStaged, false},
		{"unrelated process naming the id", argv("/bin/sh", "-c", "echo "+id), "/bin/busybox", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSandboxProcess(id, tc.cmdline, tc.exe); got != tc.want {
				t.Errorf("isSandboxProcess() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRemoveSandboxDirsDeepTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox")
	if err := os.MkdirAll(filepath.Join(path, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(filepath.Join(path, "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for range 1500 {
		if err := dir.Mkdir("d", 0o755); err != nil {
			t.Fatal(err)
		}
		child, err := dir.OpenRoot("d")
		if err != nil {
			t.Fatal(err)
		}
		dir.Close()
		dir = child
	}
	dir.Close()
	var old unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	low := old
	low.Cur = 256
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &old); err != nil {
			t.Error(err)
		}
	})
	removeSandboxDirs(context.Background(), []string{path})
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("path still exists: %v", err)
	}
}

func TestRemoveSandboxDirsRecheck(t *testing.T) {
	roottest.Require(t, "bind mounts")
	root := t.TempDir()
	for _, name := range []string{"sandbox", "sandbox-other", "child", "stale", "clean"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	child := filepath.Join(root, "child", "volume")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{filepath.Join(root, "sandbox-other"), child} {
		if err := unix.Mount(t.TempDir(), target, "", unix.MS_BIND, ""); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Unmount(target, unix.MNT_DETACH) })
	}
	stale := filepath.Join(root, "stale")
	removeSandboxDirsFromSnapshot(context.Background(), []string{
		filepath.Join(root, "sandbox"), filepath.Join(root, "sandbox-other"),
		filepath.Join(root, "child"), stale, filepath.Join(root, "clean"),
	}, []string{filepath.Join(stale, "absent", "volume")})
	for _, name := range []string{"sandbox-other", "child", "stale"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("%s must stay: %v", name, err)
		}
	}
	for _, name := range []string{"sandbox", "clean"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("%s must be removed: %v", name, err)
		}
	}
}

func TestRemoveSandboxDirsMounts(t *testing.T) {
	roottest.Require(t, "bind mounts")
	for _, tc := range []struct {
		name, mountpoint string
		cover, wantDir   bool
	}{
		{name: "detached", mountpoint: "vol"},
		{name: "space", mountpoint: "my vol"},
		{name: "tab", mountpoint: "my\tvol"},
		{name: "newline", mountpoint: "my\nvol"},
		{name: "backslash", mountpoint: "my\\040vol"},
		{name: "unescaped white space", mountpoint: "my\u00a0\rvol"},
		// The mount over a hides the deeper mount point, so its unmount fails.
		{name: "not detached", mountpoint: "vol", cover: true, wantDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			keep := filepath.Join(src, "keep")
			if err := os.WriteFile(keep, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "sandbox")
			parent := filepath.Join(path, "shared", "a")
			mp := filepath.Join(parent, tc.mountpoint)
			if err := os.MkdirAll(mp, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mount(src, mp, "", unix.MS_BIND, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = unix.Unmount(mp, unix.MNT_DETACH) })
			if tc.cover {
				if err := unix.Mount(t.TempDir(), parent, "", unix.MS_BIND, ""); err != nil {
					t.Fatal(err)
				}
				// Cleanups run last first, so the cover comes off before mp.
				t.Cleanup(func() { _ = unix.Unmount(parent, unix.MNT_DETACH) })
			}
			removeSandboxDirs(context.Background(), []string{path})
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("bind source: %v", err)
			}
			if _, err := os.Lstat(path); (err == nil) != tc.wantDir {
				t.Errorf("Lstat(sandbox) = %v, want dir kept %v", err, tc.wantDir)
			}
		})
	}
}
