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
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/serverboot"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// inboundFetchTimeout bounds one GetActorInboundIdentity call.
	inboundFetchTimeout = 10 * time.Second

	inboundRefreshInterval    = time.Minute
	inboundRefreshParallelism = 16
)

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

// inboundTarget is one inbound identity volume of a registered actor.
type inboundTarget struct {
	actor        *registeredActor
	volume       *systemInfoVolume
	activationID string
}

// refreshInbound renews the document of each registered activation once.
func (r *systemInfoVolumeRefresher) refreshInbound(ctx context.Context) {
	if r.workerService == nil {
		return
	}
	var targets []inboundTarget
	r.mu.Lock()
	for _, actor := range r.actors {
		for _, v := range actor.volumes {
			for _, ds := range v.Spec.GetDataSources() {
				if id := ds.GetInboundIdentity().GetActivationId(); id != "" {
					targets = append(targets, inboundTarget{actor, v, id})
				}
			}
		}
	}
	r.mu.Unlock()

	var g errgroup.Group
	g.SetLimit(inboundRefreshParallelism)
	for _, target := range targets {
		g.Go(func() error {
			r.refreshInboundTarget(ctx, target)
			return nil
		})
	}
	_ = g.Wait()
}

func (r *systemInfoVolumeRefresher) refreshInboundTarget(ctx context.Context, target inboundTarget) {
	actor, v := target.actor, target.volume
	// Fetch without actor.mu, so Terminate does not wait for the RPC.
	document, err := r.fetchInbound(ctx, actor.ref, actor.uid, target.activationID)

	actor.mu.Lock()
	defer actor.mu.Unlock()
	// A newer registration of the actor uses the same path.
	if actor.stale {
		return
	}
	attrs := []any{slog.String("actor_uid", actor.uid), slog.String("activation_id", target.activationID)}
	if err == nil {
		_, err = v.apply(map[string][]byte{inboundidentity.FileName: document})
	} else if code := status.Code(err); code == codes.NotFound || code == codes.Aborted || code == codes.FailedPrecondition {
		// The activation ended. Stop its callers now, not at valid_until.
		removeErr := os.Remove(filepath.Join(v.Root, inboundidentity.FileName))
		if removeErr == nil {
			slog.WarnContext(ctx, "Removed inbound identity", append(attrs, slog.Any("reason", err))...)
		}
		if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			return
		}
		err = removeErr
	}
	if err != nil {
		slog.WarnContext(ctx, "Failed to refresh inbound identity", append(attrs, slog.Any("err", err))...)
	}
}

// mustLoadInbound runs loadInbound at startup and stops atelet if it fails.
func (r *systemInfoVolumeRefresher) mustLoadInbound(ctx context.Context, actorsDir string) {
	if err := r.loadInbound(ctx, actorsDir); err != nil {
		serverboot.Fatal(ctx, "Failed to load inbound identity documents", err)
	}
}

// loadInbound registers the inbound identity volumes that a previous atelet
// process wrote under actorsDir, so the next refreshInbound renews them. It
// ignores each file that is not the document of the actor in its path.
func (r *systemInfoVolumeRefresher) loadInbound(ctx context.Context, actorsDir string) error {
	entries, err := os.ReadDir(actorsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("while listing actors: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		actor := &registeredActor{uid: entry.Name()}
		volumeDir := filepath.Join(actorsDir, entry.Name(), "system-info")
		volumes, err := os.ReadDir(volumeDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.WarnContext(ctx, "Failed to list inbound identity volumes", slog.String("path", volumeDir), slog.Any("err", err))
		}
		for _, volume := range volumes {
			if !volume.IsDir() {
				continue
			}
			root := filepath.Join(volumeDir, volume.Name())
			path := filepath.Join(root, inboundidentity.FileName)
			file, err := os.Open(path)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					slog.WarnContext(ctx, "Failed to read inbound identity", slog.String("path", path), slog.Any("err", err))
				}
				continue
			}
			doc, err := inboundidentity.ReadDocument(file)
			file.Close()
			if err == inboundidentity.ErrReadDocument {
				slog.WarnContext(ctx, "Failed to read inbound identity", slog.String("path", path), slog.Any("err", err))
			}
			// A trust bundle or actor metadata projection can use this path too.
			if err != nil || doc.ActorUID != actor.uid {
				continue
			}
			actor.ref = resources.ActorRef{Atespace: doc.Atespace, Name: doc.ActorName}
			actor.volumes = append(actor.volumes, &systemInfoVolume{
				Name: volume.Name(),
				Root: root,
				Spec: &ateletpb.SystemInfoVolumeSource{DataSources: []*ateletpb.SystemInfoDataSource{{
					InboundIdentity: &ateletpb.InboundIdentityDataSource{Profile: doc.Profile, ActivationId: doc.ActivationID},
				}}},
			})
		}
		if len(actor.volumes) == 0 {
			continue
		}
		r.mu.Lock()
		if r.actors[actor.uid] == nil {
			r.actors[actor.uid] = actor
		}
		r.mu.Unlock()
	}
	return nil
}
