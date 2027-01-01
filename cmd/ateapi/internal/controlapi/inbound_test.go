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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/scheduling"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/store/storetest"
	"go.ate.dev/substrate/cmd/ateapi/internal/workercache"
	"go.ate.dev/substrate/internal/actoridjwt"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/ateattr"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/localjwtauthority"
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

const (
	inboundActorUID     = "33333333-3333-4333-8333-333333333333"
	inboundActivationID = "44444444-4444-4444-8444-444444444444"
	inboundIssuer       = "https://idp.example.test"
)

type inboundMintStore struct {
	serviceStore
	actor       *ateapi.Actor
	template    *ateapi.ActorTemplate
	actorErr    error
	templateErr error
}

func (s *inboundMintStore) GetActor(context.Context, resources.ActorRef) (*ateapi.Actor, error) {
	return s.actor, s.actorErr
}

func (s *inboundMintStore) GetActorTemplate(context.Context, resources.ActorTemplateRef) (*ateapi.ActorTemplate, error) {
	return s.template, s.templateErr
}

// inboundMintCase holds the inputs of one mint. Each row changes one of them.
type inboundMintCase struct {
	caller *principal.PrincipalInfo
	store  *inboundMintStore
	pool   *localjwtauthority.ConcretePool
	req    *ateapi.MintActorInboundJwtRequest
}

func newInboundMintCase(t *testing.T) *inboundMintCase {
	t.Helper()
	authority, err := localjwtauthority.GenerateAuthority("ES256", "1")
	if err != nil {
		t.Fatal(err)
	}
	return &inboundMintCase{
		caller: &principal.PrincipalInfo{ID: inboundCaller, Kind: principal.KindMTLS},
		store: &inboundMintStore{
			template: inboundTemplate(),
			actor: &ateapi.Actor{
				Metadata:      &ateapi.ResourceMetadata{Atespace: "team-a", Name: "agent-1", Uid: inboundActorUID},
				ActorTemplate: &ateapi.ObjectRef{Atespace: "team-a", Name: "specialist"},
				Status: &ateapi.ActorStatus{
					State:             ateapi.ActorState_ACTOR_STATE_RUNNING,
					InboundActivation: &ateapi.InboundActivation{ActivationId: inboundActivationID, TemplateUid: inboundTemplateUID},
				},
			},
		},
		pool: &localjwtauthority.ConcretePool{Authorities: []*localjwtauthority.Authority{authority}, ActiveForSigning: "1"},
		req:  &ateapi.MintActorInboundJwtRequest{Actor: &ateapi.ObjectRef{Atespace: "team-a", Name: "agent-1"}, ActorUid: inboundActorUID},
	}
}

func (c *inboundMintCase) mint(t *testing.T) (*ateapi.MintActorInboundJwtResponse, error) {
	t.Helper()
	ctx := context.Background()
	if c.caller != nil {
		ctx = principal.InjectContext(ctx, *c.caller)
	}
	s := &RPCService{impl: c.store, gates: preview.NewForTest(t), actorJWTIssuer: inboundIssuer, actorIDJWTPool: c.pool}
	return s.MintActorInboundJwt(ctx, c.req)
}

func TestMintActorInboundJwt(t *testing.T) {
	c := newInboundMintCase(t)
	var logs bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	before := time.Now().Truncate(time.Second)
	resp, err := c.mint(t)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()

	parts := strings.Split(resp.GetInboundJwt(), ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}
	// The mint is logged for audit, and the log must not hold the token.
	if !strings.Contains(logs.String(), "Minted an inbound actor token") || strings.Contains(logs.String(), parts[2]) {
		t.Errorf("logs = %s, want the audit line and no token", &logs)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("signature has %d bytes, err %v, want 64", len(sig), err)
	}
	keys, err := c.pool.VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(keys[0].PublicKey.(*ecdsa.PublicKey), hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("signature does not verify")
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var got actoridjwt.WireClaims
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	issued := time.Unix(int64(got.IssuedAt), 0)
	if issued.Before(before) || issued.After(after) {
		t.Errorf("iat = %v, want between %v and %v", issued, before, after)
	}
	if got.JTI == "" {
		t.Error("jti is empty")
	}
	var audiences []string
	if err := json.Unmarshal(got.Audiences, &audiences); err != nil || !slices.Equal(audiences, []string{"urn:ate:actor-inbound:team-a/agent-1"}) {
		t.Errorf("aud = %s, err %v, want only the audience of the actor", got.Audiences, err)
	}
	want := actoridjwt.WireClaims{
		Issuer: inboundIssuer, Subject: "inbound-caller/team-a/agent-1", Audiences: got.Audiences, JTI: got.JTI,
		IssuedAt: got.IssuedAt, NotBefore: got.IssuedAt, Expiration: got.IssuedAt + 300,
		InboundCaller: &actoridjwt.WireSubstrateClaims{
			Atespace: "team-a", ActorName: "agent-1", ActorUID: inboundActorUID,
			ActivationID: inboundActivationID, Caller: inboundCaller,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("claims = %+v, want %+v", got, want)
	}
	if expire := resp.GetExpireTime().AsTime(); !expire.Equal(issued.Add(300 * time.Second)) {
		t.Errorf("expire_time = %v, want iat + 300 s", expire)
	}
}

func TestMintActorInboundJwtRefused(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mutate  func(*inboundMintCase)
		want    codes.Code
		message string
	}{
		{name: "invalid request", want: codes.InvalidArgument, mutate: func(c *inboundMintCase) { c.req.ActorUid = "" }},
		{name: "no principal", want: codes.PermissionDenied, mutate: func(c *inboundMintCase) { c.caller = nil }},
		{name: "JWT principal with a listed ID", want: codes.PermissionDenied, mutate: func(c *inboundMintCase) { c.caller.Kind = principal.KindJWT }},
		{name: "actor not found", want: codes.NotFound, mutate: func(c *inboundMintCase) { c.store.actor, c.store.actorErr = nil, store.ErrNotFound }},
		{name: "actor read fault", want: codes.Unavailable, mutate: func(c *inboundMintCase) { c.store.actor, c.store.actorErr = nil, errors.New("synthetic") }},
		{name: "template not found", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) { c.store.template, c.store.templateErr = nil, store.ErrNotFound }},
		{name: "template read fault", want: codes.Unavailable, mutate: func(c *inboundMintCase) { c.store.template, c.store.templateErr = nil, errors.New("synthetic") }},
		{name: "template without source", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) { c.store.template.Volumes = nil }},
		{name: "template with invalid source", want: codes.FailedPrecondition, message: "ActorTemplate has invalid inbound identity", mutate: func(c *inboundMintCase) {
			c.store.template.Volumes[0].SystemInfo.DataSources[0].InboundIdentity.Profile = "unknown"
		}},
		{name: "caller not in list", want: codes.PermissionDenied, mutate: func(c *inboundMintCase) { c.caller.ID = inboundCaller + "-2" }},
		{name: "actor recreated", want: codes.Aborted, mutate: func(c *inboundMintCase) { c.req.ActorUid = inboundTemplateUID }},
		{name: "golden actor", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) {
			// The template reconciler names the golden actor after the template UID.
			c.store.actor.Metadata.Name, c.req.Actor.Name = inboundTemplateUID, inboundTemplateUID
		}},
		{name: "resuming actor", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) {
			c.store.actor.Status.State = ateapi.ActorState_ACTOR_STATE_RESUMING
		}},
		{name: "suspended actor", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) {
			c.store.actor.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		}},
		{name: "no activation", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) { c.store.actor.Status.InboundActivation = nil }},
		{name: "empty activation ID", want: codes.FailedPrecondition, mutate: func(c *inboundMintCase) {
			c.store.actor.Status.InboundActivation.ActivationId = ""
		}},
		{name: "template recreated", want: codes.FailedPrecondition, message: "actor activation predates its template; suspend and resume the actor",
			mutate: func(c *inboundMintCase) { c.store.template.Metadata.Uid = inboundActorUID }},
		{name: "signing fault", want: codes.Unavailable, mutate: func(c *inboundMintCase) { c.pool = &localjwtauthority.ConcretePool{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newInboundMintCase(t)
			tt.mutate(c)
			resp, err := c.mint(t)
			if resp != nil || apierror.Code(err) != tt.want {
				t.Fatalf("MintActorInboundJwt() returned a response %t, err %v, want only %v", resp != nil, err, tt.want)
			}
			if !strings.Contains(err.Error(), tt.message) {
				t.Errorf("err = %v, want message %q", err, tt.message)
			}
		})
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
			actor, err := w.store.UpdateActor(ctx, ref, store.PreconditionFrom(actor), func(a *ateapi.Actor) error {
				a.Status.InboundActivation = &ateapi.InboundActivation{ActivationId: inboundActivationID, TemplateUid: inboundTemplateUID}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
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

type inboundResumeStore struct {
	store.Interface
	actor    *ateapi.Actor
	template *ateapi.ActorTemplate
}

func (s *inboundResumeStore) GetActor(context.Context, resources.ActorRef) (*ateapi.Actor, error) {
	return s.actor, nil
}

func (s *inboundResumeStore) GetActorTemplate(context.Context, resources.ActorTemplateRef) (*ateapi.ActorTemplate, error) {
	return s.template, nil
}

func TestInboundMemorySnapshotRefusedAtResume(t *testing.T) {
	template := inboundTemplate()
	w := &ActorWorkflow{store: &inboundResumeStore{template: template, actor: &ateapi.Actor{Status: &ateapi.ActorStatus{
		State:     ateapi.ActorState_ACTOR_STATE_SUSPENDED,
		Snapshots: []*ateapi.Snapshot{{Fidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, ActorTemplateUid: inboundTemplateUID, Locality: "node-1"}},
	}}}}
	ref := resources.ActorRef{Atespace: "team-a", Name: "specialist"}
	if _, _, err := w.loadActorForResume(context.Background(), ref, store.Precondition{}); apierror.Code(err) != codes.FailedPrecondition {
		t.Fatalf("loadActorForResume() = %v, want FailedPrecondition", err)
	}
}

// A template with an invalid source must stop a resume that already holds a
// worker, before atelet gets a request.
func TestInboundInvalidTemplateStopsRestore(t *testing.T) {
	ctx := context.Background()
	w, atelet, ref, actor := newInboundWorkflow(t, "specialist")
	template := inboundTemplate()
	assigned, _, err := w.assignWorkerAttempt(ctx, ref, actor, template, store.Precondition{})
	if err != nil {
		t.Fatal(err)
	}
	template.Volumes[0].SystemInfo.DataSources[0].InboundIdentity.Profile = "unknown"
	if _, _, _, err := w.ensureAteletRestored(ctx, ref, assigned, template, nil, nil); apierror.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ensureAteletRestored() = %v, want FailedPrecondition", err)
	}
	if restore, run := atelet.requests(); restore != nil || run != nil {
		t.Fatalf("atelet requests = (%v, %v), want none", restore, run)
	}
}

func TestInboundStaleActivationCrashesResume(t *testing.T) {
	for name, mutate := range map[string]func(*ateapi.Actor, *ateapi.ActorTemplate){
		"no activation": func(a *ateapi.Actor, _ *ateapi.ActorTemplate) { a.Status.InboundActivation = nil },
		"empty activation ID": func(a *ateapi.Actor, _ *ateapi.ActorTemplate) {
			a.Status.InboundActivation.ActivationId = ""
		},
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
	actor.Metadata.Name = inboundTemplateUID
	actor.Status = &ateapi.ActorStatus{
		InboundActivation: &ateapi.InboundActivation{ActivationId: inboundActivationID, TemplateUid: inboundTemplateUID},
	}
	spec, err = workloadSpecFromActorTemplate(inboundTemplate(), actor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.GetVolumes()[0].GetSystemInfo().GetDataSources()[0].GetInboundIdentity(); got == nil || got.GetActivationId() != "" {
		t.Fatalf("golden actor projected source = %v, want an empty activation ID", got)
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
