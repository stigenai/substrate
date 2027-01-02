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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/apierror"
	"go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/resources"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var inboundRef = resources.ActorRef{Atespace: "team-a", Name: "agent-1"}

// inboundClient answers GetActorInboundIdentity with get, and counts the calls.
type inboundClient struct {
	ateapi.WorkerServiceClient
	calls atomic.Int32
	get   func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error)
}

func (c *inboundClient) GetActorInboundIdentity(_ context.Context, req *ateapi.GetActorInboundIdentityRequest, _ ...grpc.CallOption) (*ateapi.GetActorInboundIdentityResponse, error) {
	c.calls.Add(1)
	document, err := c.get(req)
	if err != nil {
		return nil, err
	}
	return &ateapi.GetActorInboundIdentityResponse{Document: document}, nil
}

func returnDocument(document string) func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
	return func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error) { return []byte(document), nil }
}

func returnError(err error) func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
	return func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error) { return nil, err }
}

func inboundVolume(root, activationID string) *systemInfoVolume {
	return &systemInfoVolume{Name: "inbound", Root: root, Spec: &ateletpb.SystemInfoVolumeSource{
		DataSources: []*ateletpb.SystemInfoDataSource{{InboundIdentity: &ateletpb.InboundIdentityDataSource{
			Profile: inboundidentity.Profile, ActivationId: activationID,
		}}},
	}}
}

// requireInboundFile checks the content of the document in v. An empty want
// means that the file must not exist.
func requireInboundFile(t *testing.T, v *systemInfoVolume, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(v.Root, inboundidentity.FileName))
	if want == "" {
		if !os.IsNotExist(err) {
			t.Fatalf("document = %q, err %v, want no file", got, err)
		}
		return
	}
	if err != nil || string(got) != want {
		t.Fatalf("document = %q, err %v, want %q", got, err, want)
	}
}

func TestInboundIdentityRun(t *testing.T) {
	client := &inboundClient{get: func(req *ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
		return []byte(req.GetActor().GetAtespace() + "/" + req.GetActor().GetName() + "/" + req.GetActorUid() + "/" + req.GetActivationId()), nil
	}}
	r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
	v := inboundVolume(filepath.Join(t.TempDir(), "inbound"), "activation-1")
	if _, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v}); err != nil {
		t.Fatal(err)
	}
	requireInboundFile(t, v, "team-a/agent-1/actor-uid/activation-1")
	// The document is public, and a non-root actor must read it.
	for path, want := range map[string]os.FileMode{v.Root: 0o755, filepath.Join(v.Root, inboundidentity.FileName): 0o644} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("mode of %s = %v, err %v, want %v", path, info.Mode(), err, want)
		}
	}
}

func TestInboundIdentityRunErrors(t *testing.T) {
	for _, tt := range []struct {
		name      string
		get       func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error)
		nilClient bool
		mutate    func(*ateletpb.InboundIdentityDataSource)
		want      codes.Code
		wantCalls int32
	}{
		{name: "unavailable", get: returnError(status.Error(codes.Unavailable, "synthetic")), want: codes.Unavailable, wantCalls: 1},
		{name: "deadline exceeded", get: returnError(status.Error(codes.DeadlineExceeded, "synthetic")), want: codes.Unavailable, wantCalls: 1},
		{name: "canceled", get: returnError(status.Error(codes.Canceled, "synthetic")), want: codes.Unavailable, wantCalls: 1},
		{name: "not found", get: returnError(status.Error(codes.NotFound, "synthetic")), want: codes.FailedPrecondition, wantCalls: 1},
		{name: "failed precondition", get: returnError(status.Error(codes.FailedPrecondition, "synthetic")), want: codes.FailedPrecondition, wantCalls: 1},
		{name: "unimplemented", get: returnError(status.Error(codes.Unimplemented, "synthetic")), want: codes.FailedPrecondition, wantCalls: 1},
		{name: "empty document", get: returnDocument(""), want: codes.FailedPrecondition, wantCalls: 1},
		{name: "unknown profile", get: returnDocument("document"), want: codes.FailedPrecondition,
			mutate: func(s *ateletpb.InboundIdentityDataSource) { s.Profile = "unknown" }},
		{name: "no client", nilClient: true, want: codes.FailedPrecondition},
		{name: "no activation", get: returnDocument("document"), want: codes.OK,
			mutate: func(s *ateletpb.InboundIdentityDataSource) { s.ActivationId = "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &inboundClient{get: tt.get}
			var opts []refresherOption
			if !tt.nilClient {
				opts = append(opts, withWorkerService(client))
			}
			r := newSystemInfoVolumeRefresher(nil, nil, opts...)
			v := inboundVolume(filepath.Join(t.TempDir(), "inbound"), "activation-1")
			if tt.mutate != nil {
				tt.mutate(v.Spec.DataSources[0].InboundIdentity)
			}
			_, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v})
			if got := apierror.Code(err); got != tt.want {
				t.Errorf("Register() = %v, want %v", err, tt.want)
			}
			if got := client.calls.Load(); got != tt.wantCalls {
				t.Errorf("made %d calls, want %d", got, tt.wantCalls)
			}
			requireInboundFile(t, v, "")
		})
	}
}

func TestInboundIdentitySnapshotFidelity(t *testing.T) {
	spec := &ateletpb.WorkloadSpec{Volumes: []*ateletpb.Volume{{Name: "inbound", SystemInfo: inboundVolume("", "activation-1").Spec}}}
	for fidelity, want := range map[ateletpb.SnapshotFidelity]codes.Code{
		ateletpb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY:  codes.InvalidArgument,
		ateletpb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS:  codes.OK,
		ateletpb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES: codes.OK,
	} {
		if err := validateProtectedSnapshot(spec, &ateletpb.Snapshot{Fidelity: fidelity}); apierror.Code(err) != want {
			t.Errorf("validateProtectedSnapshot(%v) = %v, want %v", fidelity, err, want)
		}
	}
}

// Checkpoint and Restore must apply the fidelity rule to the request.
func TestInboundIdentityMemorySnapshotRefused(t *testing.T) {
	checkpoint := validCheckpointRequest()
	checkpoint.Spec.Containers[0].Image = "example.com/app@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	checkpoint.Spec.Volumes = []*ateletpb.Volume{{Name: "inbound", SystemInfo: inboundVolume("", "activation-1").Spec}}
	restore := &ateletpb.RestoreRequest{
		Atespace: checkpoint.Atespace, ActorName: checkpoint.ActorName, ActorUid: checkpoint.ActorUid,
		ActorTemplateAtespace: checkpoint.ActorTemplateAtespace, ActorTemplateName: checkpoint.ActorTemplateName,
		WorkerPodUid: checkpoint.WorkerPodUid, Spec: checkpoint.Spec, Snapshot: checkpoint.Snapshot,
		SandboxRuntime: runtimeFor(t, &sandboxAssetsRecord{SandboxClass: "gvisor"}),
	}
	s := &Atelet{}
	_, checkpointErr := s.Checkpoint(t.Context(), checkpoint)
	_, restoreErr := s.Restore(t.Context(), restore)
	for rpc, err := range map[string]error{"Checkpoint": checkpointErr, "Restore": restoreErr} {
		if err == nil || !strings.Contains(err.Error(), "exclude guest memory") {
			t.Errorf("%s() = %v, want the memory snapshot refusal", rpc, err)
		}
	}
}

func TestInboundIdentityRefresh(t *testing.T) {
	for _, tt := range []struct {
		name string
		get  func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error)
		want string
	}{
		{"new document", returnDocument("new"), "new"},
		{"not found", returnError(status.Error(codes.NotFound, "synthetic")), ""},
		{"aborted", returnError(status.Error(codes.Aborted, "synthetic")), ""},
		{"failed precondition", returnError(status.Error(codes.FailedPrecondition, "synthetic")), ""},
		{"unavailable", returnError(status.Error(codes.Unavailable, "synthetic")), "old"},
		{"permission denied", returnError(status.Error(codes.PermissionDenied, "synthetic")), "old"},
		{"empty document", returnDocument(""), "old"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &inboundClient{get: returnDocument("old")}
			r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
			v := inboundVolume(filepath.Join(t.TempDir(), "inbound"), "activation-1")
			if _, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v}); err != nil {
				t.Fatal(err)
			}
			client.get = tt.get
			var logs bytes.Buffer
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			r.refreshInbound(t.Context())
			requireInboundFile(t, v, tt.want)
			if tt.want == "old" && !strings.Contains(logs.String(), "Failed to refresh inbound identity") {
				t.Error("refresh kept the old document with no warning")
			}
			if tt.want == "" {
				if !strings.Contains(logs.String(), "Removed inbound identity") {
					t.Error("refresh did not warn after document removal")
				}
				logs.Reset()
				r.refreshInbound(t.Context())
				if strings.Contains(logs.String(), "Failed to refresh inbound identity") {
					t.Error("refresh warned after the document was already removed")
				}
			}
			// The registration stays, so a later pass can write again.
			client.get = returnDocument("later")
			r.refreshInbound(t.Context())
			requireInboundFile(t, v, "later")
		})
	}
}

// The RPC of a refresh runs without the actor's lock. The registration can
// thus change before the answer arrives.
func TestInboundIdentityRefreshOfStaleRegistration(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *systemInfoVolumeRefresher, *systemInfoVolume)
		answer func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error)
		want   string
	}{
		{"deregistered", func(t *testing.T, r *systemInfoVolumeRefresher, v *systemInfoVolume) {
			r.Deregister("actor-uid")
			if err := os.RemoveAll(v.Root); err != nil {
				t.Fatal(err)
			}
		}, returnDocument("late"), ""},
		{"registered again", func(t *testing.T, r *systemInfoVolumeRefresher, v *systemInfoVolume) {
			if _, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{inboundVolume(v.Root, "activation-2")}); err != nil {
				t.Fatal(err)
			}
		}, returnError(status.Error(codes.FailedPrecondition, "synthetic")), "activation-2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var r *systemInfoVolumeRefresher
			v := inboundVolume(filepath.Join(t.TempDir(), "inbound"), "activation-1")
			refreshing := false
			client := &inboundClient{get: func(req *ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
				if refreshing && req.GetActivationId() == "activation-1" {
					tt.change(t, r, v)
					return tt.answer(req)
				}
				return []byte(req.GetActivationId()), nil
			}}
			r = newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
			if _, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v}); err != nil {
				t.Fatal(err)
			}
			refreshing = true
			r.refreshInbound(t.Context())
			requireInboundFile(t, v, tt.want)
		})
	}
}

func TestInboundIdentityRefreshSkips(t *testing.T) {
	client := &inboundClient{get: returnDocument("document")}
	r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
	v := inboundVolume(filepath.Join(t.TempDir(), "golden"), "")
	if _, err := r.Register(t.Context(), "golden-uid", inboundRef, []*systemInfoVolume{v}); err != nil {
		t.Fatal(err)
	}
	r.refreshInbound(t.Context())
	if got := client.calls.Load(); got != 0 {
		t.Errorf("made %d calls, want none for an empty activation or a nil client", got)
	}
	requireInboundFile(t, v, "")

	actorsDir := t.TempDir()
	v = inboundVolume(filepath.Join(actorsDir, "actor-uid", "system-info", "inbound"), "activation-1")
	document := inboundDocumentJSON("actor-uid", 1<<40)
	if _, err := v.apply(map[string][]byte{inboundidentity.FileName: []byte(document)}); err != nil {
		t.Fatal(err)
	}
	withoutClient := newSystemInfoVolumeRefresher(nil, nil)
	if err := withoutClient.loadInbound(t.Context(), actorsDir); err != nil {
		t.Fatal(err)
	}
	if withoutClient.actors["actor-uid"] == nil {
		t.Fatal("loadInbound did not register the actor")
	}
	withoutClient.refreshInbound(t.Context())
	requireInboundFile(t, v, document)
}

func TestInboundIdentityRefreshBeforeBundleSync(t *testing.T) {
	refreshed := make(chan struct{}, 1)
	client := &inboundClient{get: returnDocument("document")}
	r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
	r.hasSynced = func() bool { return false }
	v := inboundVolume(filepath.Join(t.TempDir(), "inbound"), "activation-1")
	if _, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v}); err != nil {
		t.Fatal(err)
	}
	client.get = func(*ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
		select {
		case refreshed <- struct{}{}:
		default:
		}
		return nil, status.Error(codes.Unavailable, "synthetic") // No write races the cleanup of the directory.
	}
	go r.run(t.Context())
	<-refreshed
}

func inboundDocumentJSON(actorUID string, validUntil int64) string {
	return fmt.Sprintf(`{"schema_version":"substrate.inbound-identity/v1","profile":"inbound-identity-v1","issuer":"https://example.test","audience":"urn:ate:actor-inbound:team-a/agent-1","atespace":"team-a","actor_name":"agent-1","actor_uid":%q,"activation_id":"activation-1","allowed_callers":["spiffe://example.test/frontend"],"valid_until":%d,"jwks":{"keys":[]}}`, actorUID, validUntil)
}

func TestInboundIdentityReload(t *testing.T) {
	const expired = 1
	for _, tt := range []struct {
		name  string
		file  string
		adopt bool
	}{
		{"current document", inboundDocumentJSON("actor-uid", 1<<40), true},
		{"expired document", inboundDocumentJSON("actor-uid", expired), true},
		{"document of a different actor", inboundDocumentJSON("other-uid", 1<<40), false},
		{"trust bundle at the same path", "-----BEGIN CERTIFICATE-----\n", false},
		{"unknown schema", strings.Replace(inboundDocumentJSON("actor-uid", 1<<40), "identity/v1", "identity/v2", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actorsDir := t.TempDir()
			for _, dir := range []string{"no-system-info", "no-document/system-info/trust"} {
				if err := os.MkdirAll(filepath.Join(actorsDir, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"actor-root-file", "no-document/system-info/volume-root-file"} {
				if err := os.WriteFile(filepath.Join(actorsDir, path), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			v := inboundVolume(filepath.Join(actorsDir, "actor-uid", "system-info", "inbound"), "activation-1")
			if _, err := v.apply(map[string][]byte{inboundidentity.FileName: []byte(tt.file)}); err != nil {
				t.Fatal(err)
			}
			client := &inboundClient{get: func(req *ateapi.GetActorInboundIdentityRequest) ([]byte, error) {
				return []byte(req.GetActor().GetAtespace() + "/" + req.GetActor().GetName() + "/" + req.GetActorUid() + "/" + req.GetActivationId()), nil
			}}
			r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
			var logs bytes.Buffer
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			if err := r.loadInbound(t.Context(), actorsDir); err != nil {
				t.Fatal(err)
			}
			if logs.Len() != 0 {
				t.Errorf("unexpected reload logs: %s", &logs)
			}
			if got := r.actors["actor-uid"] != nil; got != tt.adopt {
				t.Errorf("actor registered = %v, want %v", got, tt.adopt)
			}
			requireInboundFile(t, v, tt.file)
			r.refreshInbound(t.Context())
			want, wantCalls := tt.file, int32(0)
			if tt.adopt {
				want, wantCalls = "team-a/agent-1/actor-uid/activation-1", 1
			}
			requireInboundFile(t, v, want)
			if got := client.calls.Load(); got != wantCalls {
				t.Errorf("made %d calls, want %d", got, wantCalls)
			}
		})
	}
}

func TestInboundIdentityReloadIOErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		path    string
		mode    os.FileMode
		message string
	}{
		{"list", "system-info", 0, "Failed to list inbound identity volumes"},
		{"read", filepath.Join("system-info", "inbound", inboundidentity.FileName), os.ModeDir, "Failed to read inbound identity"},
		{"open", filepath.Join("system-info", "inbound", inboundidentity.FileName), os.ModeSymlink, "Failed to read inbound identity"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actorsDir := t.TempDir()
			path := filepath.Join(actorsDir, "00-broken", tt.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			switch tt.mode {
			case os.ModeDir:
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case os.ModeSymlink:
				if err := os.Symlink(filepath.Base(path), path); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			v := inboundVolume(filepath.Join(actorsDir, "actor-uid", "system-info", "inbound"), "activation-1")
			if _, err := v.apply(map[string][]byte{inboundidentity.FileName: []byte(inboundDocumentJSON("actor-uid", 1<<40))}); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			client := &inboundClient{get: returnDocument("renewed")}
			r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(client))
			if err := r.loadInbound(t.Context(), actorsDir); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), tt.message) || !strings.Contains(logs.String(), path) {
				t.Errorf("missing %q for %s in logs: %s", tt.message, path, &logs)
			}
			r.refreshInbound(t.Context())
			requireInboundFile(t, v, "renewed")
		})
	}
}

func TestInboundIdentityReloadKeepsRegistration(t *testing.T) {
	actorsDir := t.TempDir()
	r := newSystemInfoVolumeRefresher(nil, nil, withWorkerService(&inboundClient{get: returnDocument(inboundDocumentJSON("actor-uid", 1<<40))}))
	v := inboundVolume(filepath.Join(actorsDir, "actor-uid", "system-info", "inbound"), "activation-2")
	registered, err := r.Register(t.Context(), "actor-uid", inboundRef, []*systemInfoVolume{v})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.loadInbound(t.Context(), actorsDir); err != nil {
		t.Fatal(err)
	}
	if r.actors["actor-uid"] != registered {
		t.Error("the reload replaced a live registration")
	}
}

func TestInboundIdentityReloadActorsDir(t *testing.T) {
	r := newSystemInfoVolumeRefresher(nil, nil)
	if err := r.loadInbound(t.Context(), filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Errorf("loadInbound of an absent directory = %v, want no error", err)
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.loadInbound(t.Context(), notDir); err == nil {
		t.Error("loadInbound of an unreadable directory succeeded")
	}
}

// serverboot.Fatal exits the process, so the test runs itself as a child.
func TestMustLoadInboundStopsAtelet(t *testing.T) {
	const env = "ATELET_TEST_ACTORS_DIR"
	if dir := os.Getenv(env); dir != "" {
		newSystemInfoVolumeRefresher(nil, nil).mustLoadInbound(t.Context(), dir)
		return
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMustLoadInboundStopsAtelet$")
	cmd.Env = append(os.Environ(), env+"="+notDir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "Failed to load inbound identity documents") {
		t.Errorf("child = %v, want exit status 1 and the load failure in the log:\n%s", err, out)
	}
}
