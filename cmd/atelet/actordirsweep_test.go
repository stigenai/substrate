// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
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
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/atelet/internal/ateletpath"
	"go.ate.dev/substrate/cmd/atelet/internal/snapshottracker"
	"go.ate.dev/substrate/internal/actorlock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	sweepUIDA = "1b4e28ba-2fa1-4d3b-a0b5-40c7f2d9e111"
	sweepUIDB = "2c5f39cb-3fb2-4e4c-b1c6-51d8a3eaf222"
)

// fakeNodeActors answers ReadNodeActors as the control plane would.
type fakeNodeActors struct {
	ateapi.WorkerServiceClient
	uids  []string
	err   error
	calls chan struct{}
	// onRead runs inside the call, as an RPC that races the sweep would.
	onRead func()
}

func (f *fakeNodeActors) ReadNodeActors(_ context.Context, _ *ateapi.ReadNodeActorsRequest, _ ...grpc.CallOption) (*ateapi.ReadNodeActorsResponse, error) {
	if f.calls != nil {
		f.calls <- struct{}{}
	}
	if f.onRead != nil {
		f.onRead()
	}
	if f.err != nil {
		return nil, f.err
	}
	return &ateapi.ReadNodeActorsResponse{ActorUids: f.uids}, nil
}

var sweepStart = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// seedActorDirs creates the directories of the actor in both trees, as a Run
// and a Checkpoint leave them, last changed age before sweepStart. A name that
// is not a UUID is created as given.
func seedActorDirs(t *testing.T, uid string, age time.Duration, trees ...string) {
	t.Helper()
	for _, tree := range trees {
		dir := ateletpath.ActorPath(uid)
		if tree == "snapshots" {
			dir = ateletpath.ActorSnapshotPath(uid)
		}
		file := filepath.Join(dir, "data", "f")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		when := sweepStart.Add(-age)
		for _, p := range []string{file, filepath.Dir(file), dir} {
			if err := os.Chtimes(p, when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func pathExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

const linkSentinel = "sentinel"

// linkTarget is the directory that the last linkActorDir call linked to.
var linkTarget string

// linkActorDir makes path a symlink to a directory that holds a sentinel file
// last changed long ago.
func linkActorDir(t *testing.T, path string) {
	t.Helper()
	linkTarget = t.TempDir()
	f := filepath.Join(linkTarget, linkSentinel)
	if err := os.WriteFile(f, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	when := sweepStart.Add(-2 * time.Hour)
	for _, p := range []string{f, linkTarget} {
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, path); err != nil {
		t.Fatal(err)
	}
}

func wantLinkTargetIntact(t *testing.T) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(linkTarget, linkSentinel)); err != nil || string(b) != "keep" {
		t.Errorf("symlink target content = %q, %v; want it intact", b, err)
	}
}

func newTestSweeper(t *testing.T, workers *fakeNodeActors, dryRun bool) (*actorDirSweeper, *Atelet) {
	t.Helper()
	s := &Atelet{snapshots: snapshottracker.New(t.Context(), nil, clock.RealClock{})}
	return &actorDirSweeper{
		atelet:  s,
		workers: workers,
		clock:   clocktesting.NewFakeClock(sweepStart),
		period:  10 * time.Minute,
		minAge:  time.Hour,
		dryRun:  dryRun,
	}, s
}

func TestActorDirSweep(t *testing.T) {
	const old = 2 * time.Hour
	both := []string{"actors", "snapshots"}
	tests := []struct {
		name string
		// seed creates the node's directories.
		seed func(t *testing.T)
		// workers is the control plane's answer.
		workers *fakeNodeActors
		dryRun  bool
		// prepare, if set, runs before the pass.
		prepare func(s *Atelet, w *fakeNodeActors)
		// step moves the clock forward before the pass.
		step        time.Duration
		wantRemoved bool
		// extra, if set, checks the node after the pass.
		extra func(t *testing.T)
	}{
		{
			name:        "unplaced and old",
			seed:        func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			workers:     &fakeNodeActors{},
			wantRemoved: true,
		},
		{
			name:        "only the snapshots directory",
			seed:        func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, "snapshots") },
			workers:     &fakeNodeActors{},
			wantRemoved: true,
		},
		{
			name:    "placed",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			workers: &fakeNodeActors{uids: []string{sweepUIDA}},
		},
		{
			name:    "unplaced and young",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, time.Minute, both...) },
			workers: &fakeNodeActors{},
		},
		{
			name: "one young file keeps the directory",
			seed: func(t *testing.T) {
				seedActorDirs(t, sweepUIDA, old, both...)
				p := filepath.Join(ateletpath.ActorPath(sweepUIDA), "fresh")
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				when := sweepStart.Add(-time.Minute)
				if err := os.Chtimes(p, when, when); err != nil {
					t.Fatal(err)
				}
			},
			workers: &fakeNodeActors{},
		},
		{
			name:    "read fails",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			workers: &fakeNodeActors{err: status.Error(codes.Unavailable, "down")},
		},
		{
			name:    "older ateapi without the RPC",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			workers: &fakeNodeActors{err: status.Error(codes.Unimplemented, "unknown method")},
		},
		{
			name:    "name is not a UUID",
			seed:    func(t *testing.T) { seedActorDirs(t, "not-an-actor", old, both...) },
			workers: &fakeNodeActors{},
		},
		{
			name:    "noncanonical UUID",
			seed:    func(t *testing.T) { seedActorDirs(t, strings.ToUpper(sweepUIDA), old, both...) },
			workers: &fakeNodeActors{},
		},
		{
			name: "file named as a UID",
			seed: func(t *testing.T) {
				seedActorDirs(t, sweepUIDA, old, "snapshots")
				if err := os.MkdirAll(filepath.Dir(ateletpath.ActorPath(sweepUIDA)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ateletpath.ActorPath(sweepUIDA), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			workers: &fakeNodeActors{},
		},
		{
			name: "symlink in actors, directory in snapshots",
			seed: func(t *testing.T) {
				seedActorDirs(t, sweepUIDA, old, "snapshots")
				linkActorDir(t, ateletpath.ActorPath(sweepUIDA))
			},
			workers: &fakeNodeActors{},
			// The link's own mtime is new: only the type check keeps it.
			step:  48 * time.Hour,
			extra: wantLinkTargetIntact,
		},
		{
			name: "symlink in snapshots, directory in actors",
			seed: func(t *testing.T) {
				seedActorDirs(t, sweepUIDA, old, "actors")
				linkActorDir(t, ateletpath.ActorSnapshotPath(sweepUIDA))
			},
			workers: &fakeNodeActors{},
			step:    48 * time.Hour,
			extra:   wantLinkTargetIntact,
		},
		{
			name:    "age is exactly the minimum",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, time.Hour, both...) },
			workers: &fakeNodeActors{},
		},
		{
			name: "RPC released the lock just before the request",
			seed: func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			prepare: func(s *Atelet, w *fakeNodeActors) {
				unlock, err := s.lockActor(context.Background(), sweepUIDA)
				if err != nil {
					panic(err)
				}
				unlock()
			},
			workers:     &fakeNodeActors{},
			wantRemoved: true,
		},
		{
			name:    "dry run",
			seed:    func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			workers: &fakeNodeActors{},
			dryRun:  true,
		},
		{
			name: "RPC locked the actor during the pass",
			seed: func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			prepare: func(s *Atelet, w *fakeNodeActors) {
				w.onRead = func() {
					unlock, err := s.lockActor(context.Background(), sweepUIDA)
					if err != nil {
						panic(err)
					}
					unlock()
				}
			},
			workers: &fakeNodeActors{},
		},
		{
			name: "RPC in flight when the pass starts",
			seed: func(t *testing.T) { seedActorDirs(t, sweepUIDA, old, both...) },
			prepare: func(s *Atelet, w *fakeNodeActors) {
				unlock, err := s.lockActor(context.Background(), sweepUIDA)
				if err != nil {
					panic(err)
				}
				w.onRead = func() { go unlock() }
			},
			workers: &fakeNodeActors{},
		},
		{
			name: "volume still mounted",
			seed: func(t *testing.T) {
				seedActorDirs(t, sweepUIDA, old, both...)
				p := filepath.Join(ateletpath.ExternalVolumeMountsDir(sweepUIDA), "vol", "data")
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("keep"), 0o644); err != nil {
					t.Fatal(err)
				}
				when := sweepStart.Add(-old)
				for _, q := range []string{filepath.Dir(p), filepath.Dir(filepath.Dir(p)), ateletpath.ActorPath(sweepUIDA)} {
					if err := os.Chtimes(q, when, when); err != nil {
						t.Fatal(err)
					}
				}
			},
			workers: &fakeNodeActors{},
			extra: func(t *testing.T) {
				p := filepath.Join(ateletpath.ExternalVolumeMountsDir(sweepUIDA), "vol", "data")
				if b, err := os.ReadFile(p); err != nil || string(b) != "keep" {
					t.Errorf("mount content = %q, %v; want it intact", b, err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useTempNodeDirs(t)
			tt.seed(t)
			sw, s := newTestSweeper(t, tt.workers, tt.dryRun)
			sw.clock.(*clocktesting.FakeClock).Step(tt.step)
			if tt.prepare != nil {
				tt.prepare(s, tt.workers)
			}
			var seeded []string
			for _, uid := range []string{sweepUIDA, strings.ToUpper(sweepUIDA), "not-an-actor"} {
				for _, p := range []string{ateletpath.ActorPath(uid), ateletpath.ActorSnapshotPath(uid)} {
					if pathExists(t, p) {
						seeded = append(seeded, p)
					}
				}
			}
			if len(seeded) == 0 {
				t.Fatal("seeded nothing")
			}
			sw.pass(t.Context())
			for _, p := range seeded {
				if got := pathExists(t, p); got == tt.wantRemoved {
					t.Errorf("%s exists = %v, want %v", p, got, !tt.wantRemoved)
				}
			}
			if tt.extra != nil {
				tt.extra(t)
			}
		})
	}
}

// An actor whose worker pod died while its atelet was down, and which then
// restored on another node: once ateapi no longer places it here, a pass
// removes its directories and leaves those of an actor that is still placed.
func TestActorDirSweep_ActorMovedWhileAteletDown(t *testing.T) {
	useTempNodeDirs(t)
	seedActorDirs(t, sweepUIDA, 5*time.Minute, "actors", "snapshots")
	seedActorDirs(t, sweepUIDB, 5*time.Minute, "actors", "snapshots")
	workers := &fakeNodeActors{uids: []string{sweepUIDA, sweepUIDB}}
	sw, _ := newTestSweeper(t, workers, false)

	// A is released, reverted and resumed on node B.
	workers.uids = []string{sweepUIDB}
	fake := sw.clock.(*clocktesting.FakeClock)
	sw.pass(t.Context())
	if !pathExists(t, ateletpath.ActorPath(sweepUIDA)) {
		t.Fatal("directories removed inside the minimum age")
	}
	fake.Step(2 * time.Hour)
	sw.pass(t.Context())

	for _, p := range []string{ateletpath.ActorPath(sweepUIDA), ateletpath.ActorSnapshotPath(sweepUIDA)} {
		if pathExists(t, p) {
			t.Errorf("%s exists, want it removed", p)
		}
	}
	for _, p := range []string{ateletpath.ActorPath(sweepUIDB), ateletpath.ActorSnapshotPath(sweepUIDB)} {
		if !pathExists(t, p) {
			t.Errorf("%s was removed, want it kept", p)
		}
	}
}

func TestActorDirSweep_RunsAtStart(t *testing.T) {
	useTempNodeDirs(t)
	workers := &fakeNodeActors{calls: make(chan struct{}, 4)}
	sw, _ := newTestSweeper(t, workers, false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sw.run(ctx)
	}()
	<-workers.calls
	// The ticker exists once the first pass ends.
	fake := sw.clock.(*clocktesting.FakeClock)
	for !fake.HasWaiters() {
		runtime.Gosched()
	}
	fake.Step(sw.period)
	<-workers.calls
	cancel()
	<-done
}

// A pass that starts after ctx ends removes nothing.
func TestActorDirSweep_Canceled(t *testing.T) {
	useTempNodeDirs(t)
	seedActorDirs(t, sweepUIDA, 2*time.Hour, "actors", "snapshots")
	sw, _ := newTestSweeper(t, &fakeNodeActors{}, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sw.pass(ctx)
	if !pathExists(t, ateletpath.ActorPath(sweepUIDA)) {
		t.Error("directories removed after cancel")
	}
}

// sweepLog records each log message and whether the actor lock was held when
// the sweep wrote it.
type sweepLog struct {
	slog.Handler
	locks *actorlock.Locks
	msgs  []string
	busy  []bool
}

func (l *sweepLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *sweepLog) Handle(_ context.Context, r slog.Record) error {
	l.msgs = append(l.msgs, r.Message)
	l.busy = append(l.busy, l.locks.Busy(sweepUIDA))
	return nil
}

func captureSweepLog(t *testing.T, s *Atelet) *sweepLog {
	t.Helper()
	l := &sweepLog{locks: &s.actorLocks}
	old := slog.Default()
	slog.SetDefault(slog.New(l))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

// The sweep holds the actor lock until the removal ends.
func TestActorDirSweep_HoldsLockWhileRemoving(t *testing.T) {
	useTempNodeDirs(t)
	seedActorDirs(t, sweepUIDA, 2*time.Hour, "actors", "snapshots")
	sw, s := newTestSweeper(t, &fakeNodeActors{}, false)
	l := captureSweepLog(t, s)
	sw.pass(t.Context())
	if len(l.msgs) != 1 || !strings.HasPrefix(l.msgs[0], "Removed") {
		t.Fatalf("log = %q, want one removal", l.msgs)
	}
	if !l.busy[0] {
		t.Error("actor lock was free when the removal ended")
	}
}

// A directory that atelet cannot list stays, and the sweep stops at the age
// check.
func TestActorDirSweep_UnreadableDirectory(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any directory")
	}
	useTempNodeDirs(t)
	seedActorDirs(t, sweepUIDA, 2*time.Hour, "actors", "snapshots")
	dir := ateletpath.ActorPath(sweepUIDA)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	sw, s := newTestSweeper(t, &fakeNodeActors{}, false)
	l := captureSweepLog(t, s)
	sw.pass(t.Context())
	if len(l.msgs) != 1 || !strings.Contains(l.msgs[0], "could not list an actor directory") {
		t.Errorf("log = %q, want one list warning", l.msgs)
	}
}

// A missing root is normal and logs nothing. A root that atelet cannot list
// logs one warning.
func TestActorDirSweep_RootListing(t *testing.T) {
	useTempNodeDirs(t)
	sw, s := newTestSweeper(t, &fakeNodeActors{}, false)
	l := captureSweepLog(t, s)
	sw.pass(t.Context())
	if len(l.msgs) != 0 {
		t.Errorf("missing roots: log = %q, want none", l.msgs)
	}
	if os.Getuid() == 0 {
		t.Skip("root reads any directory")
	}
	root := filepath.Dir(ateletpath.ActorPath(sweepUIDA))
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	sw.pass(t.Context())
	if len(l.msgs) != 1 || !strings.Contains(l.msgs[0], "could not list a directory") {
		t.Errorf("unreadable root: log = %q, want one list warning", l.msgs)
	}
}

func TestValidateActorDirSweepFlags(t *testing.T) {
	tests := []struct {
		name           string
		period, minAge time.Duration
		wantErr        bool
	}{
		{"defaults", 10 * time.Minute, time.Hour, false},
		{"period 0 disables", 0, time.Hour, false},
		{"negative period", -time.Nanosecond, time.Hour, true},
		{"negative min age", time.Minute, -time.Nanosecond, true},
		{"min age 0 is valid", time.Minute, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origP, origA := *actorDirSweepPeriod, *actorDirSweepMinAge
			t.Cleanup(func() { *actorDirSweepPeriod, *actorDirSweepMinAge = origP, origA })
			*actorDirSweepPeriod, *actorDirSweepMinAge = tt.period, tt.minAge
			if err := validateActorDirSweepFlags(); (err != nil) != tt.wantErr {
				t.Errorf("validateActorDirSweepFlags() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
