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

package functionaltest

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/functionaltest/harness"
	"go.ate.dev/substrate/internal/proto/ateletpb"
)

// loseRestoreReply resumes ref and drops the reply of its Restore, so the
// sandbox runs on node while the actor stays RESUMING.
func loseRestoreReply(t *testing.T, h *harness.Harness, node *harness.Node, ref *ateapi.ObjectRef) {
	t.Helper()
	gate := node.Atelet.On(harness.AteletRestore).BlockReply()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resumed := make(chan error, 1)
	go func() {
		_, err := h.Control.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref})
		resumed <- err
	}()
	gate.Wait(t)
	cancel()
	if err := <-resumed; status.Code(err) != codes.Canceled {
		t.Fatalf("ResumeActor with a lost Restore reply = %v, want Canceled", err)
	}
	if got := h.GetActor(ref).GetStatus().GetState(); got != ateapi.ActorState_ACTOR_STATE_RESUMING {
		t.Fatalf("actor is %v after a lost Restore reply, want RESUMING", got)
	}
}

// crashByResume resumes ref, which ate-api answers with a crash.
func crashByResume(t *testing.T, h *harness.Harness, ref *ateapi.ObjectRef) {
	t.Helper()
	// A crash for an ineligible worker fails with ABORTED, as a held lease
	// does, so the retries end only after the actor is CRASHED.
	_, _ = h.ResumeActorWithRetries(t.Context(), &ateapi.ResumeActorRequest{Actor: ref})
	if got := h.GetActor(ref).GetStatus().GetState(); got != ateapi.ActorState_ACTOR_STATE_CRASHED {
		t.Fatalf("actor is %v after the resume, want CRASHED", got)
	}
}

// makeIneligible relabels w, so it no longer matches the placement of its actors.
func makeIneligible(t *testing.T, h *harness.Harness, w *harness.Worker) {
	t.Helper()
	relabeled := mutated(h.GetWorker(w), func(wk *ateapi.Worker) {
		wk.Labels = map[string]string{"pool": "other"}
	})
	if _, err := h.Control.UpdateWorker(t.Context(), &ateapi.UpdateWorkerRequest{Worker: relabeled}); err != nil {
		t.Fatalf("UpdateWorker: %v", err)
	}
}

// sandboxUIDs returns the UIDs of the actors with a sandbox on node.
func sandboxUIDs(node *harness.Node) []string {
	var uids []string
	for _, s := range node.Atelet.Sandboxes() {
		uids = append(uids, s.ActorUID)
	}
	return uids
}

// A Restore starts the sandbox and its reply is lost. The next resume crashes
// the actor, which releases the worker, and the stop at the crash fails. A
// revert or a delete then stops the sandbox on that worker, and leaves the
// sandbox of another actor on it.
func TestCrashedResume_StopsSandboxOnItsWorker(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cleanup func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error
	}{{
		name: "revert",
		cleanup: func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error {
			_, err := h.Control.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: ref})
			return err
		},
	}, {
		name: "delete",
		cleanup: func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error {
			if _, err := h.Control.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref}); err != nil {
				return err
			}
			if _, err := h.Control.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref}); status.Code(err) != codes.NotFound {
				return fmt.Errorf("GetActor of the deleted actor = %v, want NotFound", err)
			}
			return nil
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := harness.New(t)
			as := h.CreateAtespace("team-a")
			pool := h.CreateWorkerPool("pool1", nil)
			node := h.Node("a")
			w := h.AddWorker(pool, node, harness.WithActorCapacity(2))
			tmpl := h.NewTemplate(as, pool)
			other := h.RunningActor(as, tmpl)
			ref := harness.ActorRef(h.NewActor(as, tmpl))
			loseRestoreReply(t, h, node, ref)
			makeIneligible(t, h, w)
			// The stop at the crash fails, so the cleanup must stop the sandbox.
			node.Atelet.On(harness.AteletStopWorkload).FailNext(harness.ErrUnavailable)
			crashByResume(t, h, ref)
			rec := node.Atelet.RecordCalls()

			if err := tt.cleanup(t.Context(), h, ref); err != nil {
				t.Fatal(err)
			}

			if got := onlyCall[*ateletpb.TerminateRequest](t, rec).GetWorkerPodUid(); got != w.Name {
				t.Errorf("Terminate names worker %q, want %q", got, w.Name)
			}
			if diff := cmp.Diff([]string{other.GetMetadata().GetUid()}, sandboxUIDs(node)); diff != "" {
				t.Errorf("sandboxes on the node (-want +got):\n%s", diff)
			}
		})
	}
}

// The same sequence for a protected supervisor whose template is made again.
// The revert names the crash worker and sends no supervisor activation, which
// the worker refuses for a spec that changed.
func TestCrashedResume_StopsProtectedSandbox(t *testing.T) {
	t.Parallel()
	h := harness.New(t)
	as := h.CreateAtespace("team-a")
	pool := h.CreateWorkerPool("pool1", nil)
	node := h.Node("a")
	w := h.AddWorker(pool, node)
	old := h.NewTemplate(as, pool, protectedSupervisor)
	ref := harness.ActorRef(h.SuspendedActor(as, old))
	loseRestoreReply(t, h, node, ref)
	remakeTemplate(t, h, pool, node, old, protectedSupervisor)
	node.Atelet.On(harness.AteletStopWorkload).FailNext(harness.ErrUnavailable)
	crashByResume(t, h, ref)
	rec := node.Atelet.RecordCalls()

	if _, err := h.Control.RevertActor(t.Context(), &ateapi.RevertActorRequest{Actor: ref}); err != nil {
		t.Fatalf("RevertActor: %v", err)
	}

	req := onlyCall[*ateletpb.TerminateRequest](t, rec)
	if got := req.GetWorkerPodUid(); got != w.Name {
		t.Errorf("Terminate names worker %q, want %q", got, w.Name)
	}
	if got := req.GetSpec().GetSupervisorActivation(); got != nil {
		t.Errorf("Terminate has supervisor activation %v, want none", got)
	}
	if got := sandboxUIDs(node); len(got) != 0 {
		t.Errorf("sandboxes on the node = %v, want none", got)
	}
}

// A Terminate that fails leaves the crashed actor REVERTING with its crash
// record, so the next revert names the same worker.
func TestCrashedResume_RevertRetryNamesSameWorker(t *testing.T) {
	t.Parallel()
	h := harness.New(t)
	as := h.CreateAtespace("team-a")
	pool := h.CreateWorkerPool("pool1", nil)
	node := h.Node("a")
	w := h.AddWorker(pool, node)
	ref := harness.ActorRef(h.NewActor(as, h.NewTemplate(as, pool)))
	loseRestoreReply(t, h, node, ref)
	makeIneligible(t, h, w)
	node.Atelet.On(harness.AteletStopWorkload).FailNext(harness.ErrUnavailable)
	crashByResume(t, h, ref)
	crash := h.GetActor(ref).GetStatus().GetCrash()
	node.Atelet.On(harness.AteletTerminate).FailNext(harness.ErrSandboxFailed)

	_, err := h.Control.RevertActor(t.Context(), &ateapi.RevertActorRequest{Actor: ref})
	if status.Code(err) != codes.Internal {
		t.Fatalf("RevertActor with a failing Terminate = %v, want Internal", err)
	}
	reverting := h.GetActor(ref).GetStatus()
	if got := reverting.GetState(); got != ateapi.ActorState_ACTOR_STATE_REVERTING {
		t.Errorf("actor is %v after a failed Terminate, want REVERTING", got)
	}
	if diff := cmp.Diff(crash, reverting.GetCrash(), protocmp.Transform()); diff != "" {
		t.Errorf("crash record after a failed Terminate (-want +got):\n%s", diff)
	}
	rec := node.Atelet.RecordCalls()

	if _, err := h.Control.RevertActor(t.Context(), &ateapi.RevertActorRequest{Actor: ref}); err != nil {
		t.Fatalf("RevertActor retry: %v", err)
	}
	if got := onlyCall[*ateletpb.TerminateRequest](t, rec).GetWorkerPodUid(); got != w.Name {
		t.Errorf("Terminate of the retry names worker %q, want %q", got, w.Name)
	}
	if got := sandboxUIDs(node); len(got) != 0 {
		t.Errorf("sandboxes on the node = %v, want none", got)
	}
}

// A Restore starts the sandbox and its reply is lost. The next resume crashes
// the actor. Without a revert or a delete, ate-api stops the sandbox on the
// worker of the crash. The node keeps the actor's local snapshot, and the
// sandbox of another actor on the worker stays.
func TestCrash_StopsSandboxAndKeepsSnapshot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		protected bool
		// breakResume makes the next resume crash the actor.
		breakResume func(t *testing.T, h *harness.Harness, pool *harness.WorkerPool, w *harness.Worker, tmpl *ateapi.ActorTemplate)
		wantCalls   []harness.AteletMethod
	}{{
		name: "worker not eligible",
		breakResume: func(t *testing.T, h *harness.Harness, _ *harness.WorkerPool, w *harness.Worker, _ *ateapi.ActorTemplate) {
			makeIneligible(t, h, w)
		},
		wantCalls: []harness.AteletMethod{harness.AteletStopWorkload},
	}, {
		name: "worker draining",
		breakResume: func(_ *testing.T, _ *harness.Harness, _ *harness.WorkerPool, w *harness.Worker, _ *ateapi.ActorTemplate) {
			w.Drain()
		},
		wantCalls: []harness.AteletMethod{harness.AteletStopWorkload},
	}, {
		name: "ordinary actor with a protected replacement template",
		breakResume: func(t *testing.T, h *harness.Harness, pool *harness.WorkerPool, w *harness.Worker, tmpl *ateapi.ActorTemplate) {
			remakeTemplate(t, h, pool, w.Node, tmpl, protectedSupervisor)
			w.Drain()
		},
		wantCalls: []harness.AteletMethod{harness.AteletStopWorkload},
	}, {
		name:      "protected supervisor with a changed template",
		protected: true,
		breakResume: func(t *testing.T, h *harness.Harness, pool *harness.WorkerPool, w *harness.Worker, tmpl *ateapi.ActorTemplate) {
			remakeTemplate(t, h, pool, w.Node, tmpl, protectedSupervisor)
		},
		wantCalls: []harness.AteletMethod{harness.AteletStopWorkload},
	}, {
		name: "Restore returns an atelet error",
		breakResume: func(_ *testing.T, _ *harness.Harness, _ *harness.WorkerPool, w *harness.Worker, _ *ateapi.ActorTemplate) {
			w.Node.Atelet.On(harness.AteletRestore).FailNext(harness.ErrSandboxFailed)
		},
		wantCalls: []harness.AteletMethod{harness.AteletRestore, harness.AteletStopWorkload},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := harness.New(t)
			as := h.CreateAtespace("team-a")
			pool := h.CreateWorkerPool("pool1", nil)
			node := h.Node("a")
			w := h.AddWorker(pool, node, harness.WithActorCapacity(2))
			var opts []harness.TemplateOption
			if tt.protected {
				opts = append(opts, protectedSupervisor)
			}
			tmpl := h.NewTemplate(as, pool, opts...)
			ref := harness.ActorRef(h.AsyncSuspendedActor(as, tmpl))
			h.RunningActor(as, h.NewTemplate(as, pool))
			wantSandboxes := node.Atelet.Sandboxes()
			uid := h.GetActor(ref).GetMetadata().GetUid()
			snapshot := node.Atelet.LocalSnapshot(uid)
			if snapshot == "" {
				t.Fatal("the node holds no local snapshot of the suspended actor")
			}
			loseRestoreReply(t, h, node, ref)
			tt.breakResume(t, h, pool, w, tmpl)
			before := h.GetActor(ref)
			rec := node.Atelet.RecordCalls()

			crashByResume(t, h, ref)

			assertCalls(t, rec, tt.wantCalls...)
			calls := rec.Calls()
			if len(calls) == 0 {
				t.FailNow()
			}
			stop, ok := calls[len(calls)-1].Request.(*ateletpb.StopWorkloadRequest)
			if !ok {
				t.FailNow()
			}
			if got := stop.GetWorkerPodUid(); got != w.Name {
				t.Errorf("StopWorkload names worker %q, want %q", got, w.Name)
			}
			if got := stop.GetSpec().GetSupervisorActivation(); got != nil {
				t.Errorf("StopWorkload has supervisor activation %v, want none", got)
			}
			if diff := cmp.Diff(wantSandboxes, node.Atelet.Sandboxes()); diff != "" {
				t.Errorf("sandboxes on the node (-want +got):\n%s", diff)
			}
			if got := node.Atelet.LocalSnapshot(uid); got != snapshot {
				t.Errorf("local snapshot = %q, want %q", got, snapshot)
			}
			want := mutated(before, func(a *ateapi.Actor) {
				a.Status.State = ateapi.ActorState_ACTOR_STATE_CRASHED
				a.Status.WorkerAssignment = nil
				a.Status.Crash = &ateapi.ActorCrash{WorkerPodUid: w.Name}
			})
			if diff := cmp.Diff(want, h.GetActor(ref), protocmp.Transform(), ignoreVersion, ignoreUpdateTime,
				protocmp.IgnoreFields(&ateapi.ActorCrash{}, "crash_time", "message")); diff != "" {
				t.Errorf("crashed actor (-want +got):\n%s", diff)
			}
		})
	}
}

// The stop at the crash fails: atelet returns INTERNAL or UNAVAILABLE, or it is
// too old to have StopWorkload. The resume fails with ABORTED as before and the
// actor is CRASHED. A later revert or delete sends Terminate to the worker of
// the crash and stops the sandbox.
func TestCrash_StopFailureKeepsCrash(t *testing.T) {
	t.Parallel()
	failures := map[string]*status.Status{
		"Internal":      harness.ErrSandboxFailed,
		"Unavailable":   harness.ErrUnavailable,
		"Unimplemented": status.New(codes.Unimplemented, "unknown method StopWorkload"),
	}
	cleanups := map[string]func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error{
		"revert": func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error {
			_, err := h.Control.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: ref})
			return err
		},
		"delete": func(ctx context.Context, h *harness.Harness, ref *ateapi.ObjectRef) error {
			_, err := h.Control.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref})
			return err
		},
	}
	for failureName, failure := range failures {
		for cleanupName, cleanup := range cleanups {
			t.Run(failureName+" then "+cleanupName, func(t *testing.T) {
				t.Parallel()
				h := harness.New(t)
				as := h.CreateAtespace("team-a")
				pool := h.CreateWorkerPool("pool1", nil)
				node := h.Node("a")
				w := h.AddWorker(pool, node)
				tmpl := h.NewTemplate(as, pool)
				ref := harness.ActorRef(h.NewActor(as, tmpl))
				loseRestoreReply(t, h, node, ref)
				remakeTemplate(t, h, pool, node, tmpl, protectedSupervisor)
				w.Drain()
				wantSandboxes := node.Atelet.Sandboxes()
				before := h.GetActor(ref)
				node.Atelet.On(harness.AteletStopWorkload).FailNext(failure)
				crashCalls := node.Atelet.RecordCalls()

				_, err := h.Control.ResumeActor(t.Context(), &ateapi.ResumeActorRequest{Actor: ref})

				if status.Code(err) != codes.Aborted {
					t.Errorf("ResumeActor = %v, want Aborted", err)
				}
				assertCalls(t, crashCalls, harness.AteletStopWorkload)
				want := mutated(before, func(a *ateapi.Actor) {
					a.Status.State = ateapi.ActorState_ACTOR_STATE_CRASHED
					a.Status.WorkerAssignment = nil
					a.Status.Crash = &ateapi.ActorCrash{WorkerPodUid: w.Name, Message: "resume failed: assigned worker is draining"}
				})
				if diff := cmp.Diff(want, h.GetActor(ref), protocmp.Transform(), ignoreVersion, ignoreUpdateTime,
					protocmp.IgnoreFields(&ateapi.ActorCrash{}, "crash_time")); diff != "" {
					t.Errorf("crashed actor (-want +got):\n%s", diff)
				}
				if diff := cmp.Diff(wantSandboxes, node.Atelet.Sandboxes()); diff != "" {
					t.Errorf("sandboxes after a failed stop (-want +got):\n%s", diff)
				}
				rec := node.Atelet.RecordCalls()

				if err := cleanup(t.Context(), h, ref); err != nil {
					t.Fatal(err)
				}

				if got := onlyCall[*ateletpb.TerminateRequest](t, rec).GetWorkerPodUid(); got != w.Name {
					t.Errorf("Terminate names worker %q, want %q", got, w.Name)
				}
				if got := sandboxUIDs(node); len(got) != 0 {
					t.Errorf("sandboxes on the node = %v, want none", got)
				}
			})
		}
	}
}
