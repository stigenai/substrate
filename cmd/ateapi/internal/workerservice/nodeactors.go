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

package workerservice

import (
	"context"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/ateletauth"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
)

// ReadNodeActors returns the UIDs of the Actors, in any state, that the
// control plane places on the node of the calling atelet.
//
// ponytail: this scans every Actor on each call. The upgrade path is a store
// column and index on the node of the Actor.
func (s *Server) ReadNodeActors(ctx context.Context, _ *ateapi.ReadNodeActorsRequest) (*ateapi.ReadNodeActorsResponse, error) {
	caller, err := ateletauth.Authenticate(ctx, s.ateletSPIFFEID)
	if err != nil {
		return nil, err
	}
	resp := &ateapi.ReadNodeActorsResponse{}
	var token string
	for {
		page, err := s.store.ListActors(ctx, "", store.ListOptions{PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, actor := range page.Items {
			status := actor.GetStatus()
			if status.GetAssignedNode() == caller.NodeName || status.GetWorkerAssignment().GetNodeName() == caller.NodeName {
				resp.ActorUids = append(resp.ActorUids, actor.GetMetadata().GetUid())
			}
		}
		if !page.HasNextPage() {
			return resp, nil
		}
		token = page.NextPageToken
	}
}
