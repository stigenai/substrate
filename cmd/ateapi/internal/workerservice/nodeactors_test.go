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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"google.golang.org/grpc/codes"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/ateletauth/ateletauthtest"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/preview"
)

// pagedActors serves its actors two to a page. The page token is the index of
// the next actor.
type pagedActors struct {
	store.Interface
	actors    []*ateapi.Actor
	listCalls int
	// atespaces holds the atespace argument of each call.
	atespaces []string
	// failFrom, if set, makes the call with this number and later ones fail.
	failFrom int
}

func (s *pagedActors) ListActors(_ context.Context, atespace string, opts store.ListOptions) (store.ListResponse[*ateapi.Actor], error) {
	s.listCalls++
	s.atespaces = append(s.atespaces, atespace)
	if s.failFrom > 0 && s.listCalls >= s.failFrom {
		return store.ListResponse[*ateapi.Actor]{}, errors.New("store down")
	}
	const pageSize = 2
	start := 0
	if opts.PageToken != "" {
		start, _ = strconv.Atoi(opts.PageToken)
	}
	end := min(start+pageSize, len(s.actors))
	resp := store.ListResponse[*ateapi.Actor]{Items: s.actors[start:end]}
	if end < len(s.actors) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	return resp, nil
}

func TestReadNodeActors(t *testing.T) {
	const nodeA, nodeB = testNode, "node-2"
	status := func(state ateapi.ActorState, assignedNode, workerNode string) *ateapi.ActorStatus {
		st := &ateapi.ActorStatus{State: state, AssignedNode: assignedNode}
		if workerNode != "" {
			st.WorkerAssignment = &ateapi.WorkerAssignment{NodeName: workerNode}
		}
		return st
	}
	rows := []struct {
		name     string
		atespace string
		status   *ateapi.ActorStatus
		onNodeA  bool
	}{
		{"suspended assigned A", "team-a", status(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeA, ""), true},
		{"crashed assigned A", "team-a", status(ateapi.ActorState_ACTOR_STATE_CRASHED, nodeA, ""), true},
		{"running worker A", "team-a", status(ateapi.ActorState_ACTOR_STATE_RUNNING, "", nodeA), true},
		{"resuming worker A", "team-a", status(ateapi.ActorState_ACTOR_STATE_RESUMING, "", nodeA), true},
		{"suspending worker A", "team-a", status(ateapi.ActorState_ACTOR_STATE_SUSPENDING, "", nodeA), true},
		{"deleting assigned A", "team-a", status(ateapi.ActorState_ACTOR_STATE_DELETING, nodeA, ""), true},
		{"reverting assigned A", "team-a", status(ateapi.ActorState_ACTOR_STATE_REVERTING, nodeA, ""), true},
		{"other atespace assigned A", "team-b", status(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeA, ""), true},
		{"suspended assigned B", "team-a", status(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeB, ""), false},
		{"running worker B", "team-a", status(ateapi.ActorState_ACTOR_STATE_RUNNING, "", nodeB), false},
		{"unplaced", "team-a", status(ateapi.ActorState_ACTOR_STATE_SUSPENDED, "", ""), false},
		{"other atespace assigned B", "team-b", status(ateapi.ActorState_ACTOR_STATE_SUSPENDED, nodeB, ""), false},
	}

	st := &pagedActors{}
	var want []string
	for i, r := range rows {
		uid := fmt.Sprintf("uid-%d", i)
		st.actors = append(st.actors, &ateapi.Actor{
			Metadata: &ateapi.ResourceMetadata{Atespace: r.atespace, Name: fmt.Sprintf("actor-%d", i), Uid: uid},
			Status:   r.status,
		})
		if r.onNodeA {
			want = append(want, uid)
		}
	}

	s := New(st, &fakeControl{}, testAteletSPIFFEID, nil, "", nil, preview.NewForTest(t))
	resp, err := s.ReadNodeActors(ateletauthtest.ContextWith(ateletauthtest.CertOn(t, nodeA)), &ateapi.ReadNodeActorsRequest{})
	if err != nil {
		t.Fatalf("ReadNodeActors() failed: %v", err)
	}
	got := slices.Sorted(slices.Values(resp.GetActorUids()))
	if !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("ReadNodeActors() = %v, want %v", got, want)
	}
	for _, a := range st.atespaces {
		if a != "" {
			t.Errorf("ListActors called with atespace %q, want all atespaces", a)
		}
	}
	if wantCalls := (len(rows) + 1) / 2; st.listCalls != wantCalls {
		t.Errorf("ListActors called %d times, want %d", st.listCalls, wantCalls)
	}
}

// A caller that is not atelet gets nothing, and the store is not read.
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
			st := &pagedActors{}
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

// An error on a later page fails the call: a partial answer would make atelet
// remove the directories of actors on the missing pages.
func TestReadNodeActors_StoreError(t *testing.T) {
	st := &pagedActors{failFrom: 2}
	for i := range 4 {
		st.actors = append(st.actors, &ateapi.Actor{
			Metadata: &ateapi.ResourceMetadata{Name: fmt.Sprint(i), Uid: fmt.Sprint(i)},
			Status:   &ateapi.ActorStatus{AssignedNode: testNode},
		})
	}
	s := New(st, &fakeControl{}, testAteletSPIFFEID, nil, "", nil, preview.NewForTest(t))
	resp, err := s.ReadNodeActors(ateletauthtest.ContextWith(ateletauthtest.CertOn(t, testNode)), &ateapi.ReadNodeActorsRequest{})
	if err == nil {
		t.Fatalf("ReadNodeActors() = %v, want an error", resp)
	}
}
