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

package supervisorbootstrap_test

import (
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/supervisorbootstrap"
	"go.ate.dev/substrate/internal/supervisorbootstrap/supervisorbootstraptest"
)

func TestDescribe(t *testing.T) {
	template := supervisorbootstraptest.Template()
	got, err := supervisorbootstrap.Describe(template)
	if err != nil || got == nil {
		t.Fatalf("Describe: %v", err)
	}
	template.Metadata.Version = 42
	again, err := supervisorbootstrap.Describe(template)
	if err != nil || again.TemplateDigest != got.TemplateDigest {
		t.Fatal("metadata changed template digest")
	}
	template.Containers[0].Env[0].Value = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	changed, err := supervisorbootstrap.Describe(template)
	if err != nil || changed.TemplateDigest == got.TemplateDigest {
		t.Fatal("launch binding not hashed")
	}
	if ordinary, err := supervisorbootstrap.Describe(&ateapi.ActorTemplate{}); ordinary != nil || err != nil {
		t.Fatal("ordinary template affected")
	}
}

func TestMatches(t *testing.T) {
	for name, tc := range map[string]struct {
		template   func(*ateapi.ActorTemplate)
		activation func(*ateapi.SupervisorActivation) *ateapi.SupervisorActivation
		want       bool
		wantErr    bool
	}{
		"equal": {want: true},
		"other activation and worker": {want: true, activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.ActivationId, a.WorkerUid = "other", "other"
			return a
		}},
		"template UID": {activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.TemplateUid = "other"
			return a
		}},
		"template digest": {activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.TemplateDigest = "other"
			return a
		}},
		"image digest": {activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.ImageDigest = "other"
			return a
		}},
		"launch digest": {activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.LaunchDigest = "other"
			return a
		}},
		"profile": {activation: func(a *ateapi.SupervisorActivation) *ateapi.SupervisorActivation {
			a.Profile = "other"
			return a
		}},
		"no activation":     {activation: func(*ateapi.SupervisorActivation) *ateapi.SupervisorActivation { return nil }},
		"ordinary template": {template: func(v *ateapi.ActorTemplate) { v.Volumes = nil }},
		"refused template":  {wantErr: true, template: func(v *ateapi.ActorTemplate) { v.SnapshotConfig = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			template := supervisorbootstraptest.Template()
			activation, err := supervisorbootstrap.Describe(template)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			activation.ActivationId, activation.WorkerUid = "activation-1", "worker-1"
			if tc.activation != nil {
				activation = tc.activation(activation)
			}
			if tc.template != nil {
				tc.template(template)
			}
			got, err := supervisorbootstrap.Matches(template, activation)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("Matches = %v, %v, want %v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestDescribeDenials(t *testing.T) {
	for name, mutate := range map[string]func(*ateapi.ActorTemplate){
		"profile": func(v *ateapi.ActorTemplate) {
			v.Volumes[0].GetSystemInfo().DataSources[0].GetSupervisorBootstrap().Profile = "other"
		},
		"memory": func(v *ateapi.ActorTemplate) {
			v.SnapshotConfig.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
		},
		"unset fidelity": func(v *ateapi.ActorTemplate) { v.SnapshotConfig = nil },
		"image":          func(v *ateapi.ActorTemplate) { v.Containers[0].Image = "worker:latest" },
		"command":        func(v *ateapi.ActorTemplate) { v.Containers[0].Command = []string{"sh"} },
		"mount":          func(v *ateapi.ActorTemplate) { v.Containers[0].VolumeMounts[0].MountPath = "/tmp" },
		"launch":         func(v *ateapi.ActorTemplate) { v.Containers[0].Env = nil },
		"sidecar":        func(v *ateapi.ActorTemplate) { v.Containers = append(v.Containers, v.Containers[0]) },
		"mixed": func(v *ateapi.ActorTemplate) {
			v.Volumes[0].GetSystemInfo().DataSources = append(v.Volumes[0].GetSystemInfo().DataSources, &ateapi.SystemInfoDataSource{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := supervisorbootstraptest.Template()
			mutate(v)
			if _, err := supervisorbootstrap.Describe(v); err == nil {
				t.Fatal("accepted unsafe template")
			}
		})
	}
}
