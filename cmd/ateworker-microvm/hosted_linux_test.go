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

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	"go.ate.dev/substrate/cmd/ateworker-microvm/internal/kata"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/ateworker/actornet"
	"go.ate.dev/substrate/internal/ateworker/cgroup"
	"go.ate.dev/substrate/internal/proto/ateworkerpb"
	"go.ate.dev/substrate/internal/roottest"
)

// cgroupRootWithLeaf is a cgroup root that holds actorUID's leaf with these files.
func cgroupRootWithLeaf(t *testing.T, actorUID string, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if files == nil {
		return root
	}
	leaf := filepath.Join(root, actorUID)
	if err := os.Mkdir(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(leaf, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// The leaves of a kill that fails at once, of one that succeeds, and of no leaf.
var (
	failedKillLeaf = map[string]string{"cgroup.kill": ""}
	emptyLeaf      = map[string]string{"cgroup.kill": "", "cgroup.events": "populated 0\n"}
	busyLeaf       = map[string]string{"cgroup.kill": "", "cgroup.events": "populated 1\n"}
)

// wantKillError checks that err reports the failed kill of actorUID's leaf as
// Internal. atelet removes the actor dirs on Unavailable.
func wantKillError(t *testing.T, err error, cgroupRoot, actorUID string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), filepath.Join(cgroupRoot, actorUID)) {
		t.Fatalf("err = %v, want the failed kill of the actor's cgroup", err)
	}
	if got := apierror.Code(err); got != codes.Internal {
		t.Errorf("apierror.Code(err) = %v, want %v", got, codes.Internal)
	}
}

func TestCleanupSandboxState(t *testing.T) {
	roottest.Require(t, "creates sandbox dirs under /run")
	for _, tc := range []struct {
		name     string
		leaf     map[string]string
		canceled bool
		// empties makes the leaf report empty once it is killed.
		empties bool
		wantErr error // nil when the dirs must go
	}{
		{name: "failed kill", leaf: failedKillLeaf, wantErr: os.ErrNotExist},
		{name: "no cgroup.kill", leaf: map[string]string{"cgroup.events": "populated 1\n"}, wantErr: os.ErrNotExist},
		{name: "kill deadline", leaf: busyLeaf, wantErr: context.DeadlineExceeded},
		{name: "empty leaf", leaf: emptyLeaf},
		{name: "missing leaf"},
		{name: "canceled caller", leaf: busyLeaf, canceled: true, empties: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := uuid.NewString()
			s := &AteWorkerService{cgroupRoot: cgroupRootWithLeaf(t, uid, tc.leaf)}
			dirs := []string{filepath.Join("/run/kata-containers/shared/sandboxes", uid), kata.VMDir(uid)}
			for _, dir := range dirs {
				t.Cleanup(func() { os.RemoveAll(dir) })
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			if tc.empties {
				leaf := filepath.Join(s.cgroupRoot, uid)
				done := make(chan struct{})
				stop := make(chan struct{})
				defer func() { close(stop); <-done }()
				go func() {
					defer close(done)
					for {
						if b, _ := os.ReadFile(filepath.Join(leaf, "cgroup.kill")); string(b) == "1" {
							break
						}
						select {
						case <-stop:
							return
						case <-time.After(time.Millisecond):
						}
					}
					if err := os.WriteFile(filepath.Join(leaf, "cgroup.events"), []byte("populated 0\n"), 0o644); err != nil {
						t.Error(err)
					}
				}()
			}

			err := s.cleanupSandboxState(ctx, uid)

			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("cleanupSandboxState: %v", err)
				}
			} else {
				wantKillError(t, err, s.cgroupRoot, uid)
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("err = %v, want it to wrap %v", err, tc.wantErr)
				}
			}
			for _, dir := range dirs {
				_, statErr := os.Stat(filepath.Join(dir, "file"))
				if kept := statErr == nil; kept != (tc.wantErr != nil) {
					t.Errorf("%s: kept = %v, want %v (%v)", dir, kept, tc.wantErr != nil, statErr)
				}
			}
		})
	}
}

// A failed kill can leave the guest alive, so its processes are killed by
// command line all the same.
func TestCleanupSandboxStateKillsProcesses(t *testing.T) {
	uid := uuid.NewString()
	s := &AteWorkerService{cgroupRoot: cgroupRootWithLeaf(t, uid, failedKillLeaf)}
	// virtiofsd starts a shell that looks like a virtiofsd and runs until
	// its stdin closes.
	virtiofsd := func(arg string) (*exec.Cmd, func() error) {
		cmd := exec.Command("/bin/sh", "-c", "read x; exit 0", arg)
		cmd.Args[0] = "virtiofsd"
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, func() error {
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
			return cmd.Wait()
		}
	}
	_, waitOwn := virtiofsd(uid)
	_, waitOther := virtiofsd(uuid.NewString())

	if err := s.cleanupSandboxState(t.Context(), uid); err == nil {
		t.Error("cleanupSandboxState = nil, want the failed kill")
	}

	var exit *exec.ExitError
	if err := waitOwn(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Errorf("the actor's process: Wait = %v, want it killed", err)
	}
	if err := waitOther(); err != nil {
		t.Errorf("another actor's process: Wait = %v, want it alive", err)
	}
}

// The upper dir can be under a live overlay until the guest is gone.
func TestFailedKillKeepsRootfsUpper(t *testing.T) {
	paths := []struct {
		name    string
		cleanup func(t *testing.T, s *AteWorkerService, uid string, dirs *ateworkerpb.ActorDirs, wantKept bool)
	}{
		{"teardown", func(t *testing.T, s *AteWorkerService, uid string, dirs *ateworkerpb.ActorDirs, wantKept bool) {
			err := s.teardownActor(t.Context(), uid, dirs, nil)
			if wantKept {
				wantKillError(t, err, s.cgroupRoot, uid)
			} else if err != nil {
				t.Errorf("teardownActor: %v", err)
			}
		}},
		{"failed restore", func(t *testing.T, s *AteWorkerService, uid string, dirs *ateworkerpb.ActorDirs, _ bool) {
			s.cleanupFailedRestoreRootfs(t.Context(), uid, dirs)
		}},
	}
	for _, path := range paths {
		for _, tc := range []struct {
			name     string
			leaf     map[string]string
			overlays bool
			wantKept bool
		}{
			{name: "failed kill", leaf: failedKillLeaf, wantKept: true},
			{name: "failed kill with overlays", leaf: failedKillLeaf, overlays: true, wantKept: true},
			{name: "empty leaf", leaf: emptyLeaf},
			{name: "missing leaf"},
		} {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				if tc.overlays {
					roottest.Require(t, "mounts the bundle rootfs overlay")
				}
				uid := uuid.NewString()
				dirs := failedRestoreRootfs(t, uid, tc.overlays)
				s := &AteWorkerService{cgroupRoot: cgroupRootWithLeaf(t, uid, tc.leaf)}

				path.cleanup(t, s, uid, dirs, tc.wantKept)

				_, err := os.Stat(filepath.Join(rootfsUpperDir(dirs), "app", "data", "state"))
				if kept := err == nil; kept != tc.wantKept {
					t.Errorf("rootfs upper content: kept = %v, want %v (%v)", kept, tc.wantKept, err)
				}
				if got := mountsUnder(t, dirs.GetOciBundleDir()); len(got) != 0 {
					t.Errorf("mounts under the bundle dir = %v, want none", got)
				}
			})
		}
	}
}

// A start must not reset the upper dir while the previous guest can be alive.
func TestStartFailsWhenKillFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(t *testing.T, s *AteWorkerService, p actorBootParams) error
	}{
		{"cold boot", func(t *testing.T, s *AteWorkerService, p actorBootParams) error {
			return s.coldBootActor(t.Context(), p)
		}},
		{"memory restore", func(t *testing.T, s *AteWorkerService, p actorBootParams) error {
			return s.restoreMemoryFidelity(t.Context(), p, ateworkerpb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, t.TempDir(), false, time.Now())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := uuid.NewString()
			dirs := failedRestoreRootfs(t, uid, false)
			s := &AteWorkerService{tunnel: testTunnel(t), cgroupRoot: cgroupRootWithLeaf(t, uid, failedKillLeaf)}
			p := actorBootParams{
				actorUID:   uid,
				actorDirs:  dirs,
				assetPaths: map[string]string{assetKernel: "/nonexistent/kernel", assetImage: "/nonexistent/image"},
			}

			wantKillError(t, tc.start(t, s, p), s.cgroupRoot, uid)

			if _, err := os.Stat(filepath.Join(rootfsUpperDir(dirs), "app", "data", "state")); err != nil {
				t.Errorf("rootfs upper content: %v, want it kept", err)
			}
		})
	}
}

func TestNewServiceCgroupRoot(t *testing.T) {
	s := NewService("", "", false, 1, nil, nil, "", actornet.IPFamilies(0))
	if s.cgroupRoot != cgroup.Root {
		t.Errorf("cgroupRoot = %q, want %q", s.cgroupRoot, cgroup.Root)
	}
}
