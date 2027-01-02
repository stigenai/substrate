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
	"log/slog"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/apivalidation"
	"go.ate.dev/substrate/cmd/ateapi/internal/ateletauth"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/localjwtauthority"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/supervisorbootstrap"
)

// inboundDocumentLifetime limits how long an actor accepts callers when atelet
// cannot refresh its document.
const inboundDocumentLifetime = 600 * time.Second

// GetActorInboundIdentity returns the public document that an actor uses to
// verify its inbound callers. It serves only the atelet that hosts the
// requested activation.
func (s *Server) GetActorInboundIdentity(ctx context.Context, req *ateapi.GetActorInboundIdentityRequest) (*ateapi.GetActorInboundIdentityResponse, error) {
	caller, err := ateletauth.Authenticate(ctx, s.ateletSPIFFEID)
	if err != nil {
		return nil, err
	}
	if errs := apivalidation.ValidateGetActorInboundIdentityRequest(ctx, s.gates, req); len(errs) > 0 {
		return nil, resources.ToAPIError(errs)
	}
	actorRef := resources.ActorRefFromObjectRef(req.GetActor())
	refuse := func(err error) (*ateapi.GetActorInboundIdentityResponse, error) {
		slog.WarnContext(ctx, "Refused an inbound identity document", slog.String("actor", actorRef.String()), slog.String("caller_node", caller.NodeName), slog.Any("reason", err))
		return nil, err
	}
	actor, err := s.store.GetActor(ctx, actorRef)
	if errors.Is(err, store.ErrNotFound) {
		return refuse(apierror.NotFound("actor not found").WithCause(err))
	} else if err != nil {
		return refuse(apierror.Unavailable("while retrieving actor: %w", err))
	}
	if err := s.checkActorOnNode(ctx, actor, caller.NodeName, "GetActorInboundIdentity call"); err != nil {
		return nil, err
	}
	meta := actor.GetMetadata()
	if meta.GetUid() != req.GetActorUid() {
		return refuse(apierror.Aborted("conflict; actor has been deleted and recreated"))
	}
	if state := actor.GetStatus().GetState(); state != ateapi.ActorState_ACTOR_STATE_RESUMING && state != ateapi.ActorState_ACTOR_STATE_RUNNING {
		return refuse(apierror.FailedPrecondition("actor is not starting or running"))
	}
	activation := actor.GetStatus().GetInboundActivation()
	if activation.GetActivationId() != req.GetActivationId() {
		return refuse(apierror.FailedPrecondition("activation differs"))
	}
	template, err := s.store.GetActorTemplate(ctx, resources.ActorTemplateRefFromObjectRef(actor.GetActorTemplate()))
	if errors.Is(err, store.ErrNotFound) {
		return refuse(apierror.FailedPrecondition("actor template not found").WithCause(err))
	} else if err != nil {
		return refuse(apierror.Unavailable("while retrieving actor template: %w", err))
	}
	if supervisorbootstrap.IsGoldenActor(template, actor) {
		return refuse(apierror.FailedPrecondition("golden actors have no inbound identity"))
	}
	if activation.GetTemplateUid() != template.GetMetadata().GetUid() {
		return refuse(apierror.FailedPrecondition("actor activation predates its template"))
	}
	source, err := inboundidentity.Describe(template)
	if err != nil {
		return refuse(apierror.FailedPrecondition("ActorTemplate has invalid inbound identity: %v", err))
	}
	if source == nil {
		return refuse(apierror.FailedPrecondition("actor template has no inbound identity source"))
	}
	keys, err := s.actorIDJWTPool.VerificationKeys()
	if err != nil {
		return refuse(apierror.Unavailable("while reading verification keys: %w", err))
	}
	jwks, err := localjwtauthority.JWKS(keys)
	if err != nil {
		return refuse(apierror.Unavailable("while encoding verification keys: %w", err))
	}
	document, err := json.Marshal(&inboundidentity.Document{
		SchemaVersion:  inboundidentity.SchemaVersion,
		Profile:        source.GetProfile(),
		Issuer:         s.actorJWTIssuer,
		Audience:       inboundidentity.Audience(meta.GetAtespace(), meta.GetName()),
		Atespace:       meta.GetAtespace(),
		ActorName:      meta.GetName(),
		ActorUID:       meta.GetUid(),
		ActivationID:   activation.GetActivationId(),
		AllowedCallers: source.GetAllowedCallerSpiffeIds(),
		ValidUntil:     time.Now().Add(inboundDocumentLifetime).Unix(),
		JWKS:           jwks,
	})
	if err != nil {
		return refuse(apierror.Internal("while encoding inbound identity document: %w", err))
	}
	if len(document) > inboundidentity.MaxDocumentSize {
		return refuse(apierror.Unavailable("inbound identity document exceeds size limit"))
	}
	return &ateapi.GetActorInboundIdentityResponse{Document: document}, nil
}
