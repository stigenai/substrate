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
	"fmt"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/ateletauth/ateletauthtest"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/store/storetest"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/preview"
)

// smallPageStore returns at most two actors per ListActors call.
type smallPageStore struct {
	store.Interface
	listCalls int
}

func (s *smallPageStore) ListActors(ctx context.Context, atespace string, opts store.ListOptions) (store.ListResponse[*ateapi.Actor], error) {
	s.listCalls++
	opts.PageSize = 2
	return s.Interface.ListActors(ctx, atespace, opts)
}

func TestReadNodeActors(t *testing.T) {
	const nodeA, nodeB = testNode, "node-2"
	assigned := func(state ateapi.ActorState, assignedNode, workerNode string) *ateapi.ActorStatus {
		st := &ateapi.ActorStatus{State: state, AssignedNode: assignedNode}
		if workerNode != "" {
			st.WorkerAssignment = &ateapi.WorkerAssignment{
				Worker:          &ateapi.ObjectRef{Name: testWorkerName},
				WorkerNamespace: "ate-system",
				WorkerPool:      "pool-1",
				WorkerPod:       "worker-pod-1",
				WorkerPodUid:    testWorkerName,
				NodeName:        workerNode,
			}
		}
		return st
	}
	rows := []struct {
		name      string
		atespace  string
		status    *ateapi.ActorStatus
		wantOnNdA bool
	}{
		{"suspended assigned A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeA, ""), true},
		{"crashed assigned A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_CRASHED, nodeA, ""), true},
		{"running worker A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_RUNNING, "", nodeA), true},
		{"resuming worker A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_RESUMING, "", nodeA), true},
		{"suspending worker A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDING, "", nodeA), true},
		{"deleting assigned A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_DELETING, nodeA, ""), true},
		{"reverting assigned A", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_REVERTING, nodeA, ""), true},
		{"assigned in other atespace A", "team-b", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeA, ""), true},
		{"suspended assigned B", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeB, ""), false},
		{"running worker B", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_RUNNING, "", nodeB), false},
		{"unplaced", "team-a", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDED, "", ""), false},
		{"other atespace B", "team-b", assigned(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeB, ""), false},
	}

	ctx := context.Background()
	mem, cleanup := storetest.SetupTestStore(t)
	defer cleanup()
	st := &smallPageStore{Interface: mem}
	var want []string
	for i, r := range rows {
		a := storetest.MustCreateActor(t, ctx, st, &ateapi.Actor{
			Metadata: &ateapi.ResourceMetadata{Atespace: r.atespace, Name: fmt.Sprintf("actor-%d", i)},
			Status:   r.status,
		})
		if r.wantOnNdA {
			want = append(want, a.GetMetadata().GetUid())
		}
	}
	slices.Sort(want)

	s := New(st, &fakeControl{}, testAteletSPIFFEID, nil, "", nil, preview.NewForTest(t))
	resp, err := s.ReadNodeActors(ateletauthtest.ContextWith(ateletauthtest.CertOn(t, nodeA)), &ateapi.ReadNodeActorsRequest{})
	if err != nil {
		t.Fatalf("ReadNodeActors() failed: %v", err)
	}
	got := slices.Sorted(slices.Values(resp.GetActorUids()))
	if !slices.Equal(got, want) {
		t.Errorf("ReadNodeActors() = %v, want %v", got, want)
	}
	if st.listCalls < 2 {
		t.Errorf("ListActors called %d times, want the result to span pages", st.listCalls)
	}
}

// A caller that is not atelet gets nothing and the store is not read.
func TestReadNodeActors_Refused(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		want codes.Code
	}{
		{"unauthenticated", ateletauthtest.ContextWith(nil), codes.Unauthenticated},
		{"not atelet", ateletauthtest.ContextWith(ateletauthtest.CertIn(t, "other-namespace", testNode)), codes.PermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem, cleanup := storetest.SetupTestStore(t)
			defer cleanup()
			st := &smallPageStore{Interface: mem}
			s := New(st, &fakeControl{}, testAteletSPIFFEID, nil, "", nil, preview.NewForTest(t))
			_, err := s.ReadNodeActors(tt.ctx, &ateapi.ReadNodeActorsRequest{})
			if got := apierror.Code(err); got != tt.want {
				t.Fatalf("ReadNodeActors() error = %v, want code %v", err, tt.want)
			}
			if st.listCalls != 0 {
				t.Errorf("store read %d times, want 0", st.listCalls)
			}
		})
	}
}
