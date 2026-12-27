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
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/resources"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// inboundFetchTimeout bounds one GetActorInboundIdentity call.
const inboundFetchTimeout = 10 * time.Second

var errEmptyInboundDocument = errors.New("ate-api returned an empty inbound identity document")

// fetchInbound gets the current document of an activation. It returns the raw
// RPC error, so a caller can read its code.
func (r *systemInfoVolumeRefresher) fetchInbound(ctx context.Context, ref resources.ActorRef, actorUID, activationID string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, inboundFetchTimeout)
	defer cancel()
	resp, err := r.workerService.GetActorInboundIdentity(ctx, &ateapi.GetActorInboundIdentityRequest{
		Actor:        ref.ToObjectRef(),
		ActorUid:     actorUID,
		ActivationId: activationID,
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetDocument()) == 0 {
		return nil, errEmptyInboundDocument
	}
	return resp.GetDocument(), nil
}

// inboundDocument returns the document to project at Run or Restore. It is nil
// for an actor with no activation, such as a golden actor. ate-api retries
// UNAVAILABLE. FAILED_PRECONDITION crashes the actor.
func (r *systemInfoVolumeRefresher) inboundDocument(ctx context.Context, ref resources.ActorRef, actorUID string, source *ateletpb.InboundIdentityDataSource) ([]byte, error) {
	if source.GetProfile() != inboundidentity.Profile {
		return nil, apierror.FailedPrecondition("unsupported inbound identity profile")
	}
	if source.GetActivationId() == "" {
		return nil, nil
	}
	if r.workerService == nil {
		return nil, apierror.FailedPrecondition("inbound identity issuer unavailable")
	}
	document, err := r.fetchInbound(ctx, ref, actorUID, source.GetActivationId())
	if err == nil {
		return document, nil
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return nil, apierror.Unavailable("while getting the inbound identity document: %w", err)
	default:
		return nil, apierror.FailedPrecondition("while getting the inbound identity document: %v", err)
	}
}

func hasInboundIdentity(spec *ateletpb.WorkloadSpec) bool {
	for _, v := range spec.GetVolumes() {
		for _, ds := range v.GetSystemInfo().GetDataSources() {
			if ds.GetInboundIdentity() != nil {
				return true
			}
		}
	}
	return false
}
