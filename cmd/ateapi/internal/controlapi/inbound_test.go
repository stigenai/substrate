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
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/scheduling"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/store/storetest"
	"go.ate.dev/substrate/cmd/ateapi/internal/workercache"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/ateattr"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/principal"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/protoredact"
	"go.ate.dev/substrate/internal/resources"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

const (
	inboundTemplateUID = "11111111-1111-4111-8111-111111111111"
	inboundCaller      = "spiffe://example.test/ns/app/sa/frontend"
)

func TestMintActorInboundJwtRejectsJWTPrincipal(t *testing.T) {
	ctx := principal.InjectContext(context.Background(), principal.PrincipalInfo{
		ID: inboundCaller, Kind: principal.KindJWT,
	})
	s := &RPCService{gates: preview.NewForTest(t)}
	_, err := s.MintActorInboundJwt(ctx, &ateapi.MintActorInboundJwtRequest{
		Actor:    &ateapi.ObjectRef{Atespace: "team-a", Name: "specialist"},
		ActorUid: inboundTemplateUID,
	})
	if apierror.Code(err) != codes.PermissionDenied {
		t.Fatalf("MintActorInboundJwt() = %v, want PermissionDenied", err)
	}
}

func TestMintActorInboundJwtResponseRedacted(t *testing.T) {
	const token = "synthetic.inbound.token"
	response := &ateapi.MintActorInboundJwtResponse{InboundJwt: token}
	redacted, changed := protoredact.Redacted(response)
	if !changed || redacted.(*ateapi.MintActorInboundJwtResponse).GetInboundJwt() != protoredact.Placeholder {
		t.Fatal("inbound token was not redacted")
	}
	if response.GetInboundJwt() != token {
		t.Fatal("redaction changed the original response")
	}
}

func inboundTemplate() *ateapi.ActorTemplate {
	return &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: "team-a", Name: "specialist", Uid: inboundTemplateUID},
		SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES},
		Volumes: []*ateapi.Volume{{Name: "inbound", SystemInfo: &ateapi.SystemInfoVolumeSource{
			DataSources: []*ateapi.SystemInfoDataSource{{InboundIdentity: &ateapi.InboundIdentityDataSource{
				Profile: inboundidentity.Profile, AllowedCallerSpiffeIds: []string{inboundCaller},
			}}},
		}}},
	}
}

// newInboundWorkflow returns a workflow with one active worker, a captured
// atelet, and a suspended actor named name.
func newInboundWorkflow(t *testing.T, name string) (*ActorWorkflow, *capturingAtelet, resources.ActorRef, *ateapi.Actor) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	persistence := newTestPersistence(t)
	workerUID := testWorkerUID("inbound-worker")
	if _, err := persistence.CreateWorker(ctx, &ateapi.Worker{
		Metadata: &ateapi.ResourceMetadata{Name: workerUID}, WorkerNamespace: "worker-ns", WorkerPool: "pool", WorkerPod: "inbound-worker",
		WorkerPodUid: workerUID, NodeName: "node-1",
		// Room for two: the cache still books the first assignment on a second resume.
		Status: &ateapi.WorkerStatus{State: ateapi.WorkerState_WORKER_STATE_ACTIVE, RegisteredEpoch: 1, Capacity: &ateapi.WorkerResources{Actors: 2}, SandboxClasses: workerSandboxClasses(testSandboxRuntime())},
	}); err != nil {
		t.Fatal(err)
	}
	ref := resources.ActorRef{Atespace: "team-a", Name: name}
	actor := storetest.MustCreateActor(t, ctx, persistence, &ateapi.Actor{
		Metadata: &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		Status:   &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
	})
	wc := workercache.New(persistence, time.Minute)
	if err := wc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	w, atelet := newWireCaptureWorkflow(t, persistence)
	w.workerCache, w.scheduler = wc, scheduling.New(wc)
	return w, atelet, ref, actor
}

func TestInboundActivationDurableBeforeWorkloadAndRotates(t *testing.T) {
	ctx := context.Background()
	w, atelet, ref, actor := newInboundWorkflow(t, "specialist")
	template := inboundTemplate()
	assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	activation := assigned.GetStatus().GetInboundActivation()
	if activation.GetActivationId() == "" || activation.GetTemplateUid() != inboundTemplateUID {
		t.Fatalf("activation = %v, want an ID and template UID %s", activation, inboundTemplateUID)
	}
	persisted, err := w.store.GetActor(ctx, ref)
	if err != nil || !proto.Equal(persisted.GetStatus().GetInboundActivation(), activation) {
		t.Fatalf("persisted activation = %v, err %v, want %v", persisted.GetStatus().GetInboundActivation(), err, activation)
	}
	if _, _, _, err := w.ensureAteletRestored(ctx, ref, persisted, template, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, run := atelet.requests()
	projected := run.GetSpec().GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetInboundIdentity()
	if projected.GetProfile() != inboundidentity.Profile || projected.GetActivationId() != activation.GetActivationId() {
		t.Fatalf("projected source = %v, want activation %s", projected, activation.GetActivationId())
	}

	suspended, err := w.store.UpdateActorAndRelease(ctx, ref, store.PreconditionFrom(persisted), func(a *ateapi.Actor) error {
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
	if got := resumed.GetStatus().GetInboundActivation().GetActivationId(); got == "" || got == activation.GetActivationId() {
		t.Fatalf("activation ID after resume = %q, want a new one", got)
	}
}

func TestInboundActivationNotRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		actorName string
		template  *ateapi.ActorTemplate
	}{
		"golden actor":      {inboundTemplateUID, inboundTemplate()},
		"ordinary template": {"ordinary", &ateapi.ActorTemplate{Metadata: &ateapi.ResourceMetadata{Atespace: "team-a", Name: "ordinary", Uid: inboundTemplateUID}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w, atelet, ref, actor := newInboundWorkflow(t, tc.actorName)
			assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, tc.template, store.Precondition{})
			if err != nil {
				t.Fatal(err)
			}
			if got := assigned.GetStatus().GetInboundActivation(); got != nil {
				t.Fatalf("activation = %v, want none", got)
			}
			if _, _, _, err := w.ensureAteletRestored(ctx, ref, assigned, tc.template, nil, nil); err != nil {
				t.Fatal(err)
			}
			_, run := atelet.requests()
			for _, v := range run.GetSpec().GetVolumes() {
				if got := v.GetSystemInfo().GetDataSources()[0].GetInboundIdentity(); got == nil || got.GetActivationId() != "" {
					t.Fatalf("projected source = %v, want an empty activation ID", got)
				}
			}
		})
	}
}

func TestInboundTemplateRefusedBeforeClaim(t *testing.T) {
	ctx := context.Background()
	w, _, ref, actor := newInboundWorkflow(t, "specialist")
	template := inboundTemplate()
	template.Volumes[0].SystemInfo.DataSources[0].InboundIdentity.Profile = "unknown"
	if _, _, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{}); apierror.Code(err) != codes.FailedPrecondition {
		t.Fatalf("assignWorkerAttempt() = %v, want FailedPrecondition", err)
	}
	if stored, err := w.store.GetActor(ctx, ref); err != nil || stored.GetStatus().GetWorkerAssignment() != nil {
		t.Fatalf("actor = %v, err %v, want no assignment", stored, err)
	}
}

func TestInboundStaleActivationCrashesResume(t *testing.T) {
	for name, mutate := range map[string]func(*ateapi.Actor, *ateapi.ActorTemplate){
		"no activation": func(a *ateapi.Actor, _ *ateapi.ActorTemplate) { a.Status.InboundActivation = nil },
		"replaced template": func(_ *ateapi.Actor, tmpl *ateapi.ActorTemplate) {
			tmpl.Metadata.Uid = "22222222-2222-4222-8222-222222222222"
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w, atelet, ref, actor := newInboundWorkflow(t, "specialist")
			template := inboundTemplate()
			assigned, worker, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{})
			if err != nil {
				t.Fatal(err)
			}
			mutate(assigned, template)
			if _, _, _, err := w.ensureAteletRestored(ctx, ref, assigned, template, nil, nil); apierror.Code(err) != codes.FailedPrecondition {
				t.Fatalf("ensureAteletRestored() = %v, want FailedPrecondition", err)
			}
			if restore, run := atelet.requests(); restore != nil || run != nil {
				t.Fatalf("atelet requests = (%v, %v), want none", restore, run)
			}
			stored, err := w.store.GetActor(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			if stored.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_CRASHED || stored.GetStatus().GetWorkerAssignment() != nil {
				t.Fatalf("actor status = %v, want CRASHED with no assignment", stored.GetStatus())
			}
			if bound, err := w.store.GetWorkerAssignment(ctx, worker.GetMetadata().GetName(), actor.GetMetadata().GetUid()); err == nil {
				t.Fatalf("worker still holds the actor: %v", bound)
			}
		})
	}
}

func TestInboundWorkloadSpecWithoutActivation(t *testing.T) {
	actor := &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "team-a", Name: "specialist"}}
	spec, err := workloadSpecFromActorTemplate(inboundTemplate(), actor, nil, nil)
	if err != nil {
		t.Fatalf("workloadSpecFromActorTemplate() = %v, want no error: suspend and delete need the spec", err)
	}
	if got := spec.GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetInboundIdentity(); got == nil || got.GetActivationId() != "" {
		t.Fatalf("projected source = %v, want an empty activation ID", got)
	}
}

// An actor that ran before its template got the source has no activation. Its
// suspend and delete must still reach atelet.
func TestInboundReplacedTemplateSuspendAndDelete(t *testing.T) {
	ctx := context.Background()
	w, atelet, ref, actor := newInboundWorkflow(t, "specialist")
	assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, &ateapi.ActorTemplate{Metadata: &ateapi.ResourceMetadata{Atespace: "team-a", Name: "specialist"}}, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.ensureAteletSuspended(ctx, ref, assigned, inboundTemplate(), suspendSync); err != nil {
		t.Fatalf("ensureAteletSuspended() = %v", err)
	}
	if _, err := w.terminateAtelet(ctx, ref, assigned, inboundTemplate(), ateattr.OperationDelete); err != nil {
		t.Fatalf("terminateAtelet() = %v", err)
	}
	for name, spec := range map[string]*ateletpb.WorkloadSpec{
		"suspend": atelet.checkpointRequest().GetSpec(),
		"delete":  atelet.terminate.GetSpec(),
	} {
		got := spec.GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetInboundIdentity()
		if got.GetProfile() != inboundidentity.Profile || got.GetActivationId() != "" {
			t.Errorf("%s source = %v, want the profile and an empty activation ID", name, got)
		}
	}
}
