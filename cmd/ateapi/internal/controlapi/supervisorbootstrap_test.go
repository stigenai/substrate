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

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/scheduling"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/store/storetest"
	"go.ate.dev/substrate/cmd/ateapi/internal/workercache"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/supervisorbootstrap/supervisorbootstraptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func TestSupervisorActivationDurableBeforeWorkloadAndRotates(t *testing.T) {
	ctx := context.Background()
	persistence := newTestPersistence(t)
	template := supervisorbootstraptest.Template()
	name := testWorkerUID("supervisor-worker")
	// Room for two: the worker cache still books the first assignment when the
	// actor resumes again.
	worker := &ateapi.Worker{
		Metadata: &ateapi.ResourceMetadata{Name: name}, WorkerNamespace: "worker-ns", WorkerPool: "pool", WorkerPod: "supervisor-worker",
		WorkerPodUid: name, NodeName: "node-1",
		Status: &ateapi.WorkerStatus{State: ateapi.WorkerState_WORKER_STATE_ACTIVE, RegisteredEpoch: 1, Capacity: &ateapi.WorkerResources{Actors: 2}, SandboxClasses: workerSandboxClasses(testSandboxRuntime())},
	}
	if _, err := persistence.CreateWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	ref := resources.ActorRef{Atespace: "team-a", Name: "supervisor"}
	actor := storetest.MustCreateActor(t, ctx, persistence, &ateapi.Actor{
		Metadata: &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		Status:   &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
	})
	cacheCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wc := workercache.New(persistence, time.Minute)
	if err := wc.Start(cacheCtx); err != nil {
		t.Fatal(err)
	}
	w := &ActorWorkflow{store: persistence, workerCache: wc, scheduler: scheduling.New(wc)}

	assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	activation := assigned.GetStatus().GetSupervisorActivation()
	if activation.GetActivationId() == "" || activation.GetWorkerUid() != worker.WorkerPodUid {
		t.Fatalf("activation not bound to the worker: %v", activation)
	}
	persisted, err := persistence.GetActor(ctx, ref)
	if err != nil || !proto.Equal(persisted.GetStatus().GetSupervisorActivation(), activation) {
		t.Fatal("activation not durable before workload")
	}
	spec, err := workloadSpecFromActorTemplate(template, persisted, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	projected := spec.Volumes[0].GetSystemInfo().DataSources[0].GetSupervisorBootstrap()
	if projected.GetActivationId() != activation.ActivationId || projected.GetWorkerUid() != activation.WorkerUid {
		t.Fatal("wire differs from retained activation")
	}

	// Finish the suspend, which frees the worker, then resume again.
	suspended, err := persistence.UpdateActorAndRelease(ctx, ref, store.PreconditionFrom(persisted), func(a *ateapi.Actor) error {
		a.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		a.Status.WorkerAssignment = nil
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	resumed, _, err := w.assignWorkerAttempt(ctx, ref, suspended, template, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	if resumed.GetStatus().GetSupervisorActivation().GetActivationId() == activation.ActivationId {
		t.Fatal("new activation reused the prior identity")
	}
	if resumed.GetMetadata().GetUid() != actor.GetMetadata().GetUid() {
		t.Fatal("test must keep the actor incarnation")
	}
}

func TestSupervisorGoldenActorGetsNoActivation(t *testing.T) {
	ctx := context.Background()
	persistence := newTestPersistence(t)
	template := supervisorbootstraptest.Template()
	name := testWorkerUID("golden-worker")
	if _, err := persistence.CreateWorker(ctx, &ateapi.Worker{
		Metadata: &ateapi.ResourceMetadata{Name: name}, WorkerNamespace: "worker-ns", WorkerPool: "pool", WorkerPod: "golden-worker",
		WorkerPodUid: name, NodeName: "node-1",
		Status: &ateapi.WorkerStatus{State: ateapi.WorkerState_WORKER_STATE_ACTIVE, RegisteredEpoch: 1, Capacity: &ateapi.WorkerResources{Actors: 1}, SandboxClasses: workerSandboxClasses(testSandboxRuntime())},
	}); err != nil {
		t.Fatal(err)
	}
	// The template reconciler names the golden actor after the template UID.
	ref := resources.ActorRef{Atespace: template.GetMetadata().GetAtespace(), Name: template.GetMetadata().GetUid()}
	actor := storetest.MustCreateActor(t, ctx, persistence, &ateapi.Actor{
		Metadata: &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		Status:   &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
	})
	cacheCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wc := workercache.New(persistence, time.Minute)
	if err := wc.Start(cacheCtx); err != nil {
		t.Fatal(err)
	}
	w := &ActorWorkflow{store: persistence, workerCache: wc, scheduler: scheduling.New(wc)}
	assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	if assigned.GetStatus().GetSupervisorActivation() != nil {
		t.Fatal("golden actor got an activation")
	}
	spec, err := workloadSpecFromActorTemplate(template, assigned, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b := spec.Volumes[0].GetSystemInfo().DataSources[0].GetSupervisorBootstrap(); b.GetActivationId() != "" || b.GetWorkerUid() != "" {
		t.Fatal("golden workload carried an activation")
	}
}

func TestSupervisorResumeNeedsActivation(t *testing.T) {
	template := supervisorbootstraptest.Template()
	activation := &ateapi.SupervisorActivation{ActivationId: "activation-1", WorkerUid: "worker-pod-uid"}
	invalid := supervisorbootstraptest.Template()
	invalid.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	for name, tc := range map[string]struct {
		actorName  string
		activation *ateapi.SupervisorActivation
		tmpl       *ateapi.ActorTemplate
		wantErr    bool
	}{
		"missing":          {actorName: "ordinary", tmpl: template, wantErr: true},
		"present":          {actorName: "ordinary", tmpl: template, activation: activation},
		"golden actor":     {actorName: template.GetMetadata().GetUid(), tmpl: template},
		"invalid template": {actorName: "ordinary", tmpl: invalid, activation: activation, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			w, atelet := newWireCaptureWorkflow(t, nil)
			ref := resources.ActorRef{Atespace: "team-a", Name: tc.actorName}
			actor := &ateapi.Actor{
				Metadata: &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
				Status:   &ateapi.ActorStatus{WorkerAssignment: wireTestAssignment(), SupervisorActivation: tc.activation},
			}
			_, _, _, err := w.ensureAteletRestored(context.Background(), ref, actor, tc.tmpl, nil, nil)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("ensureAteletRestored() = %v, want error %t", err, tc.wantErr)
			}
			restore, run := atelet.requests()
			if restore != nil || (run == nil) != tc.wantErr {
				t.Fatalf("Restore = %v, Run = %v, want Run only without an error", restore, run)
			}
			if tc.wantErr {
				return
			}
			b := run.GetSpec().GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetSupervisorBootstrap()
			if b.GetActivationId() != tc.activation.GetActivationId() || b.GetWorkerUid() != tc.activation.GetWorkerUid() {
				t.Fatalf("Run carried %v, want %v", b, tc.activation)
			}
		})
	}
}

// newRemadeTemplateWorkflow seeds a RUNNING actor from an ordinary template,
// then deletes that template and makes it again as a protected supervisor. It
// returns the new template.
func newRemadeTemplateWorkflow(t *testing.T, persistence store.Interface) (*ActorWorkflow, *capturingAtelet, resources.ActorRef, *ateapi.ActorTemplate) {
	t.Helper()
	ctx := context.Background()
	w := newTestActorWorkflow(t, persistence, "team-a", "tmpl")
	atelet := &capturingAtelet{}
	w.dialer = newNodeAteletDialer(t, atelet)
	ref := resources.ActorRef{Atespace: "team-a", Name: "ordinary"}
	actor := storetest.MustCreateActor(t, ctx, persistence, &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		ActorTemplate: &ateapi.ObjectRef{Atespace: "team-a", Name: "tmpl"},
		Status: &ateapi.ActorStatus{
			State:            ateapi.ActorState_ACTOR_STATE_RUNNING,
			AssignedNode:     wireTestAssignment().GetNodeName(),
			WorkerAssignment: wireTestAssignment(),
		},
	})
	seedWireWorker(t, ctx, persistence, assignmentOf(actor))

	templateRef := resources.ActorTemplateRef{Atespace: "team-a", Name: "tmpl"}
	if _, err := persistence.DeleteActorTemplate(ctx, templateRef, store.Precondition{}); err != nil {
		t.Fatalf("DeleteActorTemplate: %v", err)
	}
	protected := supervisorbootstraptest.Template()
	protected.Metadata = &ateapi.ResourceMetadata{Atespace: templateRef.Atespace, Name: templateRef.Name}
	protected.SnapshotConfig.StorageLocation = "gs://snapshots"
	protected.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	stored, err := persistence.CreateActorTemplate(ctx, protected)
	if err != nil {
		t.Fatalf("CreateActorTemplate: %v", err)
	}
	return w, atelet, ref, stored
}

// The root file system of a workload that did not start under a protected
// template must not come back under an activation of that template.
func TestSupervisorSuspendFidelity(t *testing.T) {
	const (
		volumes = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES
		rootfs  = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	)
	activation := func(templateUID string) *ateapi.SupervisorActivation {
		return &ateapi.SupervisorActivation{ActivationId: "activation-1", WorkerUid: "worker-pod-uid", TemplateUid: templateUID}
	}
	seedRetry := func(t *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate, snapshotTemplateUID string) {
		a.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDING
		a.Status.LastAssignedGeneration = 1
		uri := mustActorSnapshotURI(t, tmpl, a, "snap-1")
		a.Status.Snapshots = []*ateapi.Snapshot{newDurableSnapshot(1, ateapi.SnapshotOwner_SNAPSHOT_OWNER_ACTOR, rootfs, snapshotTemplateUID, uri.Name(), uri.String(), ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING)}
	}
	seedCurrentRetry := func(t *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
		seedRetry(t, a, tmpl, tmpl.GetMetadata().GetUid())
	}
	seedMemoryRetry := func(t *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
		seedRetry(t, a, tmpl, "00000000-0000-4000-8000-000000000000")
		a.Status.Snapshots[0].Fidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	}
	for name, tc := range map[string]struct {
		mode suspendMode
		// seed changes the running actor before the suspend.
		seed        func(*testing.T, *ateapi.Actor, *ateapi.ActorTemplate)
		want        ateapi.SnapshotFidelity
		wantRestore ateapi.SnapshotFidelity
		// failWrite makes each actor update of the suspend fail.
		failWrite bool
		// failEarlyWrite makes each actor update before the Checkpoint fail.
		failEarlyWrite  bool
		invalidTemplate bool
	}{
		"ordinary workload, sync":  {mode: suspendSync, want: volumes},
		"ordinary workload, async": {mode: suspendAsync, want: volumes},
		"workload of an earlier protected template": {mode: suspendSync, want: volumes, seed: func(_ *testing.T, a *ateapi.Actor, _ *ateapi.ActorTemplate) {
			a.Status.SupervisorActivation = activation("00000000-0000-4000-8000-000000000000")
		}},
		"workload of this template": {mode: suspendSync, want: rootfs, seed: func(_ *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
			a.Status.SupervisorActivation = activation(tmpl.GetMetadata().GetUid())
		}},
		"retry after template replacement": {mode: suspendSync, want: rootfs, wantRestore: volumes, seed: func(t *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
			const oldUID = "00000000-0000-4000-8000-000000000000"
			a.Status.SupervisorActivation = activation(oldUID)
			seedRetry(t, a, tmpl, oldUID)
		}},
		"memory retry after template replacement":              {mode: suspendSync, want: volumes, seed: seedMemoryRetry},
		"memory retry after replacement with invalid template": {mode: suspendSync, want: volumes, seed: seedMemoryRetry, invalidTemplate: true},
		// A release without the rule recorded ROOTFS, then refused the Checkpoint.
		"retry of a suspend recorded as rootfs": {mode: suspendSync, want: volumes, seed: seedCurrentRetry},
		"retry whose write fails":               {mode: suspendSync, failWrite: true, seed: seedCurrentRetry},
		"retry of a suspend recorded as volumes": {mode: suspendSync, want: volumes, failEarlyWrite: true, seed: func(t *testing.T, a *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
			seedCurrentRetry(t, a, tmpl)
			a.Status.Snapshots[0].Fidelity = volumes
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			persistence := newTestPersistence(t)
			w, atelet, ref, tmpl := newRemadeTemplateWorkflow(t, persistence)
			if tc.invalidTemplate {
				if _, err := persistence.UpdateActorTemplate(ctx, resources.ActorTemplateRefFromActorTemplate(tmpl), store.PreconditionFrom(tmpl), func(db *ateapi.ActorTemplate) error {
					db.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
					return nil
				}); err != nil {
					t.Fatalf("UpdateActorTemplate: %v", err)
				}
			}
			if tc.seed != nil {
				running := mustReadActor(t, ctx, persistence, ref)
				if _, err := persistence.UpdateActor(ctx, ref, store.PreconditionFrom(running), func(a *ateapi.Actor) error {
					tc.seed(t, a, tmpl)
					return nil
				}); err != nil {
					t.Fatalf("UpdateActor: %v", err)
				}
			}

			if tc.failWrite {
				w.store = conflictingUpdateStore{persistence}
				_, err := w.SuspendActor(ctx, ref, store.Precondition{}, tc.mode)
				if apierror.Code(err) != codes.Aborted || atelet.checkpointRequest() != nil {
					t.Fatalf("SuspendActor = %v, Checkpoint = %v, want Aborted and no Checkpoint", err, atelet.checkpointRequest())
				}
				return
			}

			if tc.failEarlyWrite {
				w.store = earlyWriteConflictStore{Interface: persistence, atelet: atelet}
			}
			if _, err := w.SuspendActor(ctx, ref, store.Precondition{}, tc.mode); err != nil {
				t.Fatalf("SuspendActor: %v", err)
			}

			if got := atelet.checkpointRequest().GetSnapshot().GetFidelity(); got != fidelityToAtelet(tc.want) {
				t.Errorf("Checkpoint fidelity = %v, want %v", got, tc.want)
			}
			stored := mustReadActor(t, ctx, persistence, ref)
			if got := snapshotAtLatestGeneration(stored.GetStatus()).GetFidelity(); got != tc.want {
				t.Errorf("stored fidelity = %v, want %v", got, tc.want)
			}
			if tc.invalidTemplate {
				return
			}

			// Resume as assignWorkerAttempt leaves the actor.
			resuming := proto.CloneOf(stored)
			resuming.Status.WorkerAssignment = wireTestAssignment()
			resuming.Status.SupervisorActivation = activation(tmpl.GetMetadata().GetUid())
			if _, _, _, err := w.ensureAteletRestored(ctx, ref, resuming, tmpl, nil, nil); err != nil {
				t.Fatalf("ensureAteletRestored: %v", err)
			}
			restore, _ := atelet.requests()
			wantRestore := tc.want
			if tc.wantRestore != 0 {
				wantRestore = tc.wantRestore
			}
			if got := restore.GetSnapshot().GetFidelity(); got != fidelityToAtelet(wantRestore) {
				t.Errorf("Restore fidelity = %v, want %v", got, wantRestore)
			}
		})
	}
}

// earlyWriteConflictStore fails each actor update that comes before the
// Checkpoint.
type earlyWriteConflictStore struct {
	store.Interface
	atelet *capturingAtelet
}

func (s earlyWriteConflictStore) UpdateActor(ctx context.Context, ref resources.ActorRef, precondition store.Precondition, mutate func(*ateapi.Actor) error) (*ateapi.Actor, error) {
	if s.atelet.checkpointRequest() == nil {
		return nil, store.ErrVersionConflict
	}
	return s.Interface.UpdateActor(ctx, ref, precondition, mutate)
}

// A person can delete a template and make it again with a supervisor bootstrap
// source while an actor from the ordinary one runs. That actor has no activation
// and must stop all the same.
func TestSupervisorTemplateRemadeUnderOrdinaryActor(t *testing.T) {
	suspend := func(mode suspendMode) func(context.Context, *ActorWorkflow, resources.ActorRef) error {
		return func(ctx context.Context, w *ActorWorkflow, ref resources.ActorRef) error {
			_, err := w.SuspendActor(ctx, ref, store.Precondition{}, mode)
			return err
		}
	}
	for name, tc := range map[string]struct {
		stop func(context.Context, *ActorWorkflow, resources.ActorRef) error
		// UNSPECIFIED means that the store must not keep the actor.
		wantState ateapi.ActorState
	}{
		"suspend sync":  {stop: suspend(suspendSync), wantState: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
		"suspend async": {stop: suspend(suspendAsync), wantState: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
		"delete": {stop: func(ctx context.Context, w *ActorWorkflow, ref resources.ActorRef) error {
			_, err := w.DeleteActor(ctx, ref, store.Precondition{})
			return err
		}},
		"revert": {stop: func(ctx context.Context, w *ActorWorkflow, ref resources.ActorRef) error {
			_, err := w.RevertActor(ctx, ref, store.Precondition{})
			return err
		}, wantState: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			persistence := newTestPersistence(t)
			w, atelet, ref, _ := newRemadeTemplateWorkflow(t, persistence)

			if err := tc.stop(ctx, w, ref); err != nil {
				t.Fatalf("stop: %v", err)
			}

			var spec *ateletpb.WorkloadSpec
			if checkpoint := atelet.checkpointRequest(); checkpoint != nil {
				spec = checkpoint.GetSpec()
			} else {
				spec = atelet.terminate.GetSpec()
			}
			if len(spec.GetVolumes()) != 1 {
				t.Fatalf("spec = %v, want the bootstrap volume", spec)
			}
			b := spec.GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetSupervisorBootstrap()
			if b == nil || b.GetActivationId() != "" || b.GetWorkerUid() != "" || spec.GetSupervisorActivation() != nil {
				t.Fatalf("spec = %v, want a bootstrap source with no identity", spec)
			}
			stored, err := persistence.GetActor(ctx, ref)
			if tc.wantState == ateapi.ActorState_ACTOR_STATE_UNSPECIFIED {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("GetActor = %v, %v, want ErrNotFound", stored.GetStatus(), err)
				}
				return
			}
			if err != nil || stored.GetStatus().GetState() != tc.wantState {
				t.Fatalf("GetActor = %v, %v, want %v", stored.GetStatus(), err, tc.wantState)
			}
		})
	}
}

func TestSuspendFidelityExemptions(t *testing.T) {
	invalid := supervisorbootstraptest.Template()
	invalid.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	golden := supervisorbootstraptest.Template()
	golden.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	for name, tc := range map[string]struct {
		actorName string
		tmpl      *ateapi.ActorTemplate
		want      ateapi.SnapshotFidelity
	}{
		"golden actor":     {actorName: golden.GetMetadata().GetUid(), tmpl: golden, want: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS},
		"invalid template": {actorName: "ordinary", tmpl: invalid, want: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES},
	} {
		t.Run(name, func(t *testing.T) {
			actor := &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: tc.tmpl.GetMetadata().GetAtespace(), Name: tc.actorName}}
			if got := suspendFidelity(tc.tmpl, actor); got != tc.want {
				t.Fatalf("suspendFidelity() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateProtectedRestore(t *testing.T) {
	template := supervisorbootstraptest.Template()
	inbound := &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Uid: template.GetMetadata().GetUid()},
		SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES},
		Volumes: []*ateapi.Volume{{SystemInfo: &ateapi.SystemInfoVolumeSource{
			DataSources: []*ateapi.SystemInfoDataSource{{InboundIdentity: &ateapi.InboundIdentityDataSource{
				Profile: "inbound-identity-v1", AllowedCallerSpiffeIds: []string{"spiffe://example.test/ns/app/sa/frontend"},
			}}},
		}}},
	}
	invalidInbound := proto.Clone(inbound).(*ateapi.ActorTemplate)
	invalidInbound.Volumes[0].SystemInfo.DataSources[0].InboundIdentity.Profile = "unknown"
	snapshot := func(fidelity ateapi.SnapshotFidelity, templateUID string) *ateapi.Snapshot {
		return &ateapi.Snapshot{Uuid: "snap-1", Generation: 1, Owner: ateapi.SnapshotOwner_SNAPSHOT_OWNER_ACTOR, Fidelity: fidelity, ActorTemplateUid: templateUID, Locality: "node-1"}
	}
	for name, tc := range map[string]struct {
		snaps   []*ateapi.Snapshot
		tmpl    *ateapi.ActorTemplate
		wantErr bool
	}{
		"cold boot":                      {tmpl: template},
		"rootfs snapshot":                {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS, template.Metadata.Uid)}, tmpl: template},
		"memory snapshot":                {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, template.Metadata.Uid)}, tmpl: template, wantErr: true},
		"unstamped memory snapshot":      {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, "")}, tmpl: template, wantErr: true},
		"memory under replaced template": {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, "00000000-0000-4000-8000-000000000000")}, tmpl: template},
		"ordinary template":              {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, "")}, tmpl: &ateapi.ActorTemplate{}},
		"inbound memory":                 {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, inbound.Metadata.Uid)}, tmpl: inbound, wantErr: true},
		"invalid inbound template":       {tmpl: invalidInbound, wantErr: true},
		"inbound rootfs":                 {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS, inbound.Metadata.Uid)}, tmpl: inbound},
		"inbound volumes":                {snaps: []*ateapi.Snapshot{snapshot(ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES, inbound.Metadata.Uid)}, tmpl: inbound},
	} {
		t.Run(name, func(t *testing.T) {
			actor := &ateapi.Actor{Status: &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED, Snapshots: tc.snaps}}
			err := validateProtectedRestore(actor, tc.tmpl)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("validateProtectedRestore() = %v, want error %t", err, tc.wantErr)
			}
			if err != nil && apierror.Code(err) != codes.FailedPrecondition {
				t.Fatalf("code = %v, want FailedPrecondition", apierror.Code(err))
			}
		})
	}
}
