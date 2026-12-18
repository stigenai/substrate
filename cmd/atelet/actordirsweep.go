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

// The actor directory sweep.
//
// The control plane can clear an actor's node while the actor's directories
// are still on it, for example when atelet was down during the release. Nothing
// else deletes them then. Each pass asks the control plane which actors it
// places on this node and removes the directories of every other actor.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/pflag"
	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/atelet/internal/actordirs"
	"go.ate.dev/substrate/cmd/atelet/internal/ateletpath"
	"go.ate.dev/substrate/cmd/atelet/internal/snapshottracker"
	"go.ate.dev/substrate/internal/nodepath"
	"k8s.io/utils/clock"
)

var (
	actorDirSweepPeriod = pflag.Duration("actor-dir-sweep-period", 10*time.Minute, "How often to remove the directories of actors that the control plane does not place on this node. 0 disables the sweep.")
	actorDirSweepMinAge = pflag.Duration("actor-dir-sweep-min-age", time.Hour, "Directories of an actor that changed more recently than this are never removed.")
	actorDirSweepDryRun = pflag.Bool("actor-dir-sweep-dry-run", false, "Log the actor directories the sweep would remove without removing them.")
)

// readNodeActorsTimeout bounds the ReadNodeActors call of one pass.
const readNodeActorsTimeout = time.Minute

func validateActorDirSweepFlags() error {
	if *actorDirSweepPeriod < 0 {
		return fmt.Errorf("--actor-dir-sweep-period %v must be >= 0", *actorDirSweepPeriod)
	}
	if *actorDirSweepMinAge < 0 {
		// A negative min age puts the cutoff in the future, which makes every
		// directory old enough to remove.
		return fmt.Errorf("--actor-dir-sweep-min-age %v must be >= 0", *actorDirSweepMinAge)
	}
	return nil
}

// actorDirSweeper removes the directories of actors the control plane does
// not place on this node.
type actorDirSweeper struct {
	atelet  *Atelet
	workers ateapi.WorkerServiceClient
	clock   clock.WithTicker
	period  time.Duration
	minAge  time.Duration
	dryRun  bool
}

func newActorDirSweeper(atelet *Atelet, workers ateapi.WorkerServiceClient, clk clock.WithTicker) *actorDirSweeper {
	return &actorDirSweeper{
		atelet:  atelet,
		workers: workers,
		clock:   clk,
		period:  *actorDirSweepPeriod,
		minAge:  *actorDirSweepMinAge,
		dryRun:  *actorDirSweepDryRun,
	}
}

// run sweeps once at start, then on each period until ctx ends.
func (w *actorDirSweeper) run(ctx context.Context) {
	w.pass(ctx)
	ticker := w.clock.NewTicker(w.period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
		}
		w.pass(ctx)
	}
}

// pass runs one sweep. It recovers from a panic so that a bug here does not
// stop atelet.
func (w *actorDirSweeper) pass(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "Actor directory sweep panicked; skipping this pass",
				slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
		}
	}()

	// A lifecycle RPC that locks an actor after this point may have started
	// from a placement that the answer below does not show.
	sentAt := w.atelet.lockSeq.Load()
	readCtx, cancel := context.WithTimeout(ctx, readNodeActorsTimeout)
	resp, err := w.workers.ReadNodeActors(readCtx, &ateapi.ReadNodeActorsRequest{})
	cancel()
	if err != nil {
		// Includes Unimplemented from an older ateapi. Without the answer
		// nothing is known to be orphaned.
		slog.WarnContext(ctx, "Actor directory sweep skipped: could not read the actors placed on this node", slog.Any("err", err))
		return
	}
	placed := make(map[string]bool, len(resp.GetActorUids()))
	for _, uid := range resp.GetActorUids() {
		placed[uid] = true
	}

	candidates := map[string]bool{}
	for _, root := range []string{nodepath.ActorsDir, nodepath.SnapshotsDir} {
		entries, err := os.ReadDir(root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.WarnContext(ctx, "Actor directory sweep: could not list a directory", slog.String("dir", root), slog.Any("err", err))
			}
			continue
		}
		for _, e := range entries {
			if isActorUID(e.Name()) && e.IsDir() && !placed[e.Name()] {
				candidates[e.Name()] = true
			}
		}
	}
	for uid := range candidates {
		if ctx.Err() != nil {
			return
		}
		w.sweepActor(ctx, uid, sentAt)
	}
}

// isActorUID reports whether name is a canonical UUID, the form of the
// directory names atelet creates.
func isActorUID(name string) bool {
	u, err := uuid.Parse(name)
	return err == nil && u.String() == name
}

func (w *actorDirSweeper) sweepActor(ctx context.Context, uid string, sentAt int64) {
	if !w.oldEnough(ctx, uid) {
		return
	}
	if w.dryRun {
		slog.InfoContext(ctx, "Dry run: would remove the directories of an actor not placed on this node", slog.String("actorUID", uid))
		return
	}

	// Not lockActor: that records a lock time, and the check below must see
	// only the RPCs.
	if !w.atelet.actorLocks.Lock(ctx, uid) {
		return
	}
	defer w.atelet.actorLocks.Unlock(uid)
	if w.atelet.lockedSince(uid, sentAt) {
		return
	}
	endTerminate := w.atelet.snapshots.BeginTerminate(uid)
	defer endTerminate()

	if err := w.atelet.snapshots.Forget(uid); err != nil {
		slog.WarnContext(ctx, "Actor directory sweep: could not delete snapshot state", slog.String("actorUID", uid), slog.Any("err", err))
		return
	}
	if err := snapshottracker.PruneLocalCheckpoints(ctx, uid); err != nil {
		slog.WarnContext(ctx, "Actor directory sweep: could not prune local checkpoints", slog.String("actorUID", uid), slog.Any("err", err))
		return
	}
	if err := actordirs.RemoveActorDirs(uid); err != nil {
		slog.WarnContext(ctx, "Actor directory sweep: could not remove the actor directories", slog.String("actorUID", uid), slog.Any("err", err))
		return
	}
	slog.InfoContext(ctx, "Removed the directories of an actor not placed on this node", slog.String("actorUID", uid))
}

// oldEnough reports whether the newest change under the actor's two
// directories, or their direct children, is older than the minimum age. It
// returns false when it cannot tell or when either path is not a directory.
func (w *actorDirSweeper) oldEnough(ctx context.Context, uid string) bool {
	var newest time.Time
	note := func(path string) bool {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			slog.WarnContext(ctx, "Actor directory sweep: could not read a modification time", slog.String("path", path), slog.Any("err", err))
			return false
		}
		newest = maxTime(newest, fi.ModTime())
		return true
	}
	for _, dir := range []string{ateletpath.ActorPath(uid), ateletpath.ActorSnapshotPath(uid)} {
		// A symlink or file in either root is not an atelet directory: keep it.
		if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
			return false
		}
		if !note(dir) {
			return false
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "Actor directory sweep: could not list an actor directory", slog.String("dir", dir), slog.Any("err", err))
			return false
		}
		for _, e := range entries {
			if !note(filepath.Join(dir, e.Name())) {
				return false
			}
		}
	}
	return w.clock.Since(newest) > w.minAge
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
