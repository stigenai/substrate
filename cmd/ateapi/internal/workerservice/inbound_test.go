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

package workerservice

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/ateletauth/ateletauthtest"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/localjwtauthority"
	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/resources"
	"google.golang.org/grpc/codes"
)

const (
	inboundActorUID    = "3b9f1e77-2c4d-4a80-91be-6d5c8f0a7e21"
	inboundTemplateUID = "11111111-1111-4111-8111-111111111111"
	inboundCaller      = "spiffe://example.test/ns/app/sa/frontend"
)

func TestGetActorInboundIdentityRequiresAtelet(t *testing.T) {
	s := &Server{}
	if _, err := s.GetActorInboundIdentity(context.Background(), nil); apierror.Code(err) != codes.Unauthenticated {
		t.Fatalf("GetActorInboundIdentity() = %v, want Unauthenticated", err)
	}
}

type inboundStore struct {
	store.Interface
	actor       *ateapi.Actor
	template    *ateapi.ActorTemplate
	actorErr    error
	templateErr error
}

func (s *inboundStore) GetActor(context.Context, resources.ActorRef) (*ateapi.Actor, error) {
	return s.actor, s.actorErr
}

func (s *inboundStore) GetActorTemplate(context.Context, resources.ActorTemplateRef) (*ateapi.ActorTemplate, error) {
	return s.template, s.templateErr
}

// inboundDocumentCase holds the inputs of one document read. Each row changes
// one of them.
type inboundDocumentCase struct {
	ctx   context.Context
	store *inboundStore
	pool  localjwtauthority.Pool
	req   *ateapi.GetActorInboundIdentityRequest
}

func newInboundDocumentCase(t *testing.T) *inboundDocumentCase {
	t.Helper()
	_, actor := newFakeStoreWithActor("team-a", "agent-1", inboundActorUID)
	actor.Status.InboundActivation = &ateapi.InboundActivation{ActivationId: activationID, TemplateUid: inboundTemplateUID}
	return &inboundDocumentCase{
		ctx: ateletauthtest.ContextWith(ateletauthtest.CertOn(t, "node-1")),
		store: &inboundStore{actor: actor, template: &ateapi.ActorTemplate{
			Metadata:       &ateapi.ResourceMetadata{Atespace: "team-a", Name: "template-1", Uid: inboundTemplateUID},
			SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES},
			Volumes: []*ateapi.Volume{{Name: "inbound", SystemInfo: &ateapi.SystemInfoVolumeSource{
				DataSources: []*ateapi.SystemInfoDataSource{{InboundIdentity: &ateapi.InboundIdentityDataSource{
					Profile: inboundidentity.Profile, AllowedCallerSpiffeIds: []string{inboundCaller},
				}}},
			}}},
		}},
		pool: newTestJWTPool(t),
		req: &ateapi.GetActorInboundIdentityRequest{
			Actor: &ateapi.ObjectRef{Atespace: "team-a", Name: "agent-1"}, ActorUid: inboundActorUID, ActivationId: activationID,
		},
	}
}

func (c *inboundDocumentCase) get(t *testing.T) (*ateapi.GetActorInboundIdentityResponse, error) {
	t.Helper()
	s := New(c.store, &fakeControl{}, testAteletSPIFFEID, nil, testActorJWTIssuer, c.pool, preview.NewForTest(t))
	return s.GetActorInboundIdentity(c.ctx, c.req)
}

func TestGetActorInboundIdentity(t *testing.T) {
	for _, state := range []ateapi.ActorState{ateapi.ActorState_ACTOR_STATE_RESUMING, ateapi.ActorState_ACTOR_STATE_RUNNING} {
		t.Run(state.String(), func(t *testing.T) {
			c := newInboundDocumentCase(t)
			c.store.actor.Status.State = state
			before := time.Now().Unix()
			resp, err := c.get(t)
			if err != nil {
				t.Fatal(err)
			}
			after := time.Now().Unix()
			doc, err := inboundidentity.ParseDocument(resp.GetDocument())
			if err != nil {
				t.Fatal(err)
			}
			if doc.Issuer != testActorJWTIssuer || doc.Audience != "urn:ate:actor-inbound:team-a/agent-1" ||
				doc.Atespace != "team-a" || doc.ActorName != "agent-1" || doc.ActorUID != inboundActorUID ||
				doc.ActivationID != activationID || !slices.Equal(doc.AllowedCallers, []string{inboundCaller}) {
				t.Errorf("document = %+v, want the identity of the activation", doc)
			}
			if doc.ValidUntil < before+600 || doc.ValidUntil > after+600 {
				t.Errorf("valid_until = %d, want now + 600 s", doc.ValidUntil)
			}
			var jwks struct {
				Keys []map[string]any `json:"keys"`
			}
			if err := json.Unmarshal(doc.JWKS, &jwks); err != nil || len(jwks.Keys) != 1 || jwks.Keys[0]["kid"] != "1" {
				t.Fatalf("jwks = %s, err %v, want the key of the pool", doc.JWKS, err)
			}
			for member := range jwks.Keys[0] {
				if !slices.Contains([]string{"kty", "kid", "use", "alg", "crv", "x", "y", "n", "e"}, member) {
					t.Errorf("key has member %q, want only public members", member)
				}
			}
		})
	}
}

// unreadablePool cannot list its verification keys.
type unreadablePool struct{ localjwtauthority.Pool }

func (unreadablePool) VerificationKeys() ([]*localjwtauthority.VerificationKey, error) {
	return nil, errors.New("synthetic")
}

func TestGetActorInboundIdentityRefused(t *testing.T) {
	const otherID = "44444444-4444-4444-8444-444444444444"
	for _, tt := range []struct {
		name   string
		mutate func(*testing.T, *inboundDocumentCase)
		want   codes.Code
		// message tells apart two refusals with the same code.
		message string
	}{
		{"not atelet", func(t *testing.T, c *inboundDocumentCase) {
			c.ctx = ateletauthtest.ContextWith(ateletauthtest.CertIn(t, "other-namespace", "node-1"))
		}, codes.PermissionDenied, ""},
		{"no activation ID in request", func(_ *testing.T, c *inboundDocumentCase) { c.req.ActivationId = "" }, codes.InvalidArgument, ""},
		{"actor not found", func(_ *testing.T, c *inboundDocumentCase) { c.store.actor, c.store.actorErr = nil, store.ErrNotFound }, codes.NotFound, ""},
		{"actor read fault", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.actor, c.store.actorErr = nil, errors.New("synthetic")
		}, codes.Unavailable, ""},
		{"other node", func(t *testing.T, c *inboundDocumentCase) {
			c.ctx = ateletauthtest.ContextWith(ateletauthtest.CertOn(t, "node-2"))
		}, codes.NotFound, ""},
		{"actor recreated", func(_ *testing.T, c *inboundDocumentCase) { c.req.ActorUid = otherID }, codes.Aborted, ""},
		{"suspended on this node", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.actor.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
			c.store.actor.Status.AssignedNode = "node-1"
		}, codes.FailedPrecondition, ""},
		{"suspended with no node", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.actor.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		}, codes.NotFound, ""},
		{"other activation", func(_ *testing.T, c *inboundDocumentCase) { c.req.ActivationId = otherID }, codes.FailedPrecondition, ""},
		{"template not found", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.template, c.store.templateErr = nil, store.ErrNotFound
		}, codes.FailedPrecondition, ""},
		{"template read fault", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.template, c.store.templateErr = nil, errors.New("synthetic")
		}, codes.Unavailable, ""},
		{"golden actor", func(_ *testing.T, c *inboundDocumentCase) {
			// The template reconciler names the golden actor after the template UID.
			c.store.actor.Metadata.Name, c.req.Actor.Name = inboundTemplateUID, inboundTemplateUID
		}, codes.FailedPrecondition, ""},
		{"template recreated", func(_ *testing.T, c *inboundDocumentCase) { c.store.template.Metadata.Uid = otherID }, codes.FailedPrecondition, ""},
		{"template without source", func(_ *testing.T, c *inboundDocumentCase) { c.store.template.Volumes = nil }, codes.FailedPrecondition, ""},
		{"template with invalid source", func(_ *testing.T, c *inboundDocumentCase) {
			c.store.template.Volumes[0].SystemInfo.DataSources[0].InboundIdentity.Profile = "unknown"
		}, codes.FailedPrecondition, "ActorTemplate has invalid inbound identity"},
		{"key pool fault", func(_ *testing.T, c *inboundDocumentCase) { c.pool = &localjwtauthority.ConcretePool{} }, codes.Unavailable, ""},
		{"key list fault", func(_ *testing.T, c *inboundDocumentCase) {
			c.pool = unreadablePool{c.pool}
		}, codes.Unavailable, "while reading verification keys"},
		{"document exceeds limit", func(_ *testing.T, c *inboundDocumentCase) {
			c.pool.(*localjwtauthority.ConcretePool).Authorities[0].ID = strings.Repeat("k", inboundidentity.MaxDocumentSize)
		}, codes.Unavailable, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newInboundDocumentCase(t)
			tt.mutate(t, c)
			resp, err := c.get(t)
			if resp != nil || apierror.Code(err) != tt.want {
				t.Fatalf("GetActorInboundIdentity() returned a response %t, err %v, want only %v", resp != nil, err, tt.want)
			}
			if !strings.Contains(err.Error(), tt.message) {
				t.Errorf("err = %v, want message %q", err, tt.message)
			}
		})
	}
}
