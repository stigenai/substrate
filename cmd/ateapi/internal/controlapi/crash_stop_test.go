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

package controlapi

import (
	"context"
	"errors"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/store/storetest"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/ateattr"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/supervisortermination/supervisorterminationtest"
)

// seedActorOnNode seeds a RUNNING actor with a supervisor activation on
// node-1, assigned to the worker "uid".
func seedActorOnNode(t *testing.T, ctx context.Context, st store.Interface, actorRef resources.ActorRef) *ateapi.Actor {
	t.Helper()
	seedActor(t, ctx, st, actorRef)
	seedWorker(t, ctx, st, actorRef)
	return updateSeededActor(t, ctx, st, actorRef, func(a *ateapi.Actor) {
		a.ActorTemplate = &ateapi.ObjectRef{Atespace: "team-a", Name: "tmpl-1"}
		a.Status.AssignedNode = "node-1"
		a.Status.SupervisorActivation = supervisorterminationtest.Receipt().Activation
	})
}

func updateSeededActor(t *testing.T, ctx context.Context, st store.Interface, actorRef resources.ActorRef, mutate func(*ateapi.Actor)) *ateapi.Actor {
	t.Helper()
	actor, err := st.GetActor(ctx, actorRef)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	updated, err := st.UpdateActor(ctx, actorRef, store.PreconditionFrom(actor), func(a *ateapi.Actor) error {
		mutate(a)
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateActor: %v", err)
	}
	return updated
}

// A crash that commits sends one StopWorkload for the worker of the crash, with
// no supervisor activation. No other crash path sends one.
func TestCrashActorAndStop(t *testing.T) {
	actorRef := resources.ActorRef{Atespace: "team-a", Name: "actor-1"}
	crash := func(ctx context.Context, w *ActorWorkflow) error {
		return w.crashActorAndStop(ctx, actorRef, ateattr.OperationResume, "test crash")
	}
	storeErr := errors.New("state store unavailable")

	t.Run("stops the sandbox of the crash", func(t *testing.T) {
		ctx := t.Context()
		st, cleanup := storetest.SetupTestStore(t)
		defer cleanup()
		actor := seedActorOnNode(t, ctx, st, actorRef)
		w, atelet := newWireCaptureWorkflow(t, st)
		w.crashStopTimeout = time.Minute

		if err := crash(ctx, w); err != nil {
			t.Fatalf("crashActorAndStop: %v", err)
		}

		stops := atelet.stopRequests()
		if len(stops) != 1 {
			t.Fatalf("atelet received %d StopWorkload calls, want 1", len(stops))
		}
		got := stops[0]
		if got.GetWorkerPodUid() != "uid" || got.GetActorUid() != actor.GetMetadata().GetUid() ||
			got.GetAtespace() != actorRef.Atespace || got.GetActorName() != actorRef.Name ||
			got.GetActorTemplateAtespace() != "team-a" || got.GetActorTemplateName() != "tmpl-1" {
			t.Errorf("StopWorkload = %v, want the worker, actor and template of the crash", got)
		}
		if got.GetSpec().GetSupervisorActivation() != nil {
			t.Errorf("StopWorkload has supervisor activation %v, want none", got.GetSpec().GetSupervisorActivation())
		}
	})

	t.Run("crash write fails", func(t *testing.T) {
		ctx := t.Context()
		st, cleanup := storetest.SetupTestStore(t)
		defer cleanup()
		seedActorOnNode(t, ctx, st, actorRef)
		w, atelet := newWireCaptureWorkflow(t, failingCrashStore{Interface: st, err: storeErr})
		w.crashStopTimeout = time.Minute

		if err := crash(ctx, w); !errors.Is(err, storeErr) {
			t.Fatalf("crashActorAndStop = %v, want %v", err, storeErr)
		}
		// An atelet error must not report a crash that did not commit.
		err := w.handleAteletError(ctx, actorRef, ateattr.OperationResume, "Restore", false, errors.New("restore failed"))
		if !errors.Is(err, storeErr) {
			t.Errorf("handleAteletError = %v, want %v", err, storeErr)
		}
		if got := len(atelet.stopRequests()); got != 0 {
			t.Errorf("atelet received %d StopWorkload calls, want 0", got)
		}
	})

	t.Run("actor with no worker assignment", func(t *testing.T) {
		ctx := t.Context()
		st, cleanup := storetest.SetupTestStore(t)
		defer cleanup()
		seedActor(t, ctx, st, actorRef)
		updateSeededActor(t, ctx, st, actorRef, func(a *ateapi.Actor) {
			a.Status.AssignedNode = "node-1"
			a.Status.WorkerAssignment = nil
		})
		w, atelet := newWireCaptureWorkflow(t, st)
		w.crashStopTimeout = time.Minute

		if err := crash(ctx, w); err != nil {
			t.Fatalf("crashActorAndStop: %v", err)
		}
		if got := len(atelet.stopRequests()); got != 0 {
			t.Errorf("atelet received %d StopWorkload calls, want 0", got)
		}
	})

	t.Run("actor already crashed", func(t *testing.T) {
		ctx := t.Context()
		st, cleanup := storetest.SetupTestStore(t)
		defer cleanup()
		seedActorOnNode(t, ctx, st, actorRef)
		if err := crashActor(ctx, st, actorRef, ateattr.OperationResume, "first crash"); err != nil {
			t.Fatalf("crashActor: %v", err)
		}
		w, atelet := newWireCaptureWorkflow(t, st)
		w.crashStopTimeout = time.Minute

		if err := crash(ctx, w); err != nil {
			t.Fatalf("crashActorAndStop: %v", err)
		}
		if got := len(atelet.stopRequests()); got != 0 {
			t.Errorf("atelet received %d StopWorkload calls, want 0", got)
		}
	})
}

// failingVolumeReadStore fails each read of an ExternalVolume.
type failingVolumeReadStore struct{ store.Interface }

func (failingVolumeReadStore) GetExternalVolume(context.Context, resources.ExternalVolumeRef) (*ateapi.ExternalVolume, error) {
	return nil, errors.New("state store unavailable")
}

// A stop that fails or is canceled leaves the result of the crash as
// it is: the same error, one counted crash, and a CRASHED actor.
func TestCrashStopFailure(t *testing.T) {
	actorRef := resources.ActorRef{Atespace: "team-a", Name: "actor-1"}
	tests := []struct {
		name            string
		err             error
		cancelStop      bool
		noAtelet        bool
		volumeReadFails bool
		wantStops       int
	}{
		{name: "atelet fails", err: status.Error(codes.Internal, "teardown failed"), wantStops: 1},
		{name: "caller cancels during stop", cancelStop: true, wantStops: 1},
		{name: "no atelet on the node", noAtelet: true},
		{name: "external volume read fails", volumeReadFails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			st, cleanup := storetest.SetupTestStore(t)
			defer cleanup()
			seedActorOnNode(t, ctx, st, actorRef)
			reader := sdkmetric.NewManualReader()
			if err := RegisterActorCrashes(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")); err != nil {
				t.Fatalf("RegisterActorCrashes: %v", err)
			}
			if tt.noAtelet {
				updateSeededActor(t, ctx, st, actorRef, func(a *ateapi.Actor) { a.Status.AssignedNode = "node-2" })
			}
			workflowStore := st
			if tt.volumeReadFails {
				updateSeededActor(t, ctx, st, actorRef, func(a *ateapi.Actor) {
					a.Status.ExternalVolumes = []*ateapi.ActorExternalVolume{{
						Name:           "data",
						ExternalVolume: &ateapi.ObjectRef{Atespace: "team-a", Name: "vol-1"},
					}}
				})
				workflowStore = failingVolumeReadStore{st}
			}
			w, atelet := newWireCaptureWorkflow(t, workflowStore)
			w.crashStopTimeout = time.Minute
			atelet.stopErr = tt.err
			crashCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tt.cancelStop {
				atelet.onStop = func(ctx context.Context) {
					if _, ok := ctx.Deadline(); !ok {
						t.Error("StopWorkload must have a deadline")
					}
					cancel()
				}
			}

			err := w.crashActorAndFail(crashCtx, actorRef, ateattr.OperationSuspend, crashMessageSnapshotStateConflict)

			if got := apierror.Code(err); got != codes.FailedPrecondition {
				t.Errorf("crashActorAndFail = %v (code %v), want FailedPrecondition", err, got)
			}
			assertCrashed(t, ctx, st, actorRef)
			if got := len(atelet.stopRequests()); got != tt.wantStops {
				t.Errorf("atelet received %d StopWorkload calls, want %d", got, tt.wantStops)
			}
			crashes, ok := collectMetric(t, reader, "ate.actor.crashes")
			if !ok {
				t.Fatal("no ate.actor.crashes metric")
			}
			var got int64
			for _, dp := range crashes.Data.(metricdata.Sum[int64]).DataPoints {
				got += dp.Value
			}
			if got != 1 {
				t.Errorf("ate.actor.crashes = %d, want 1", got)
			}
		})
	}
}
