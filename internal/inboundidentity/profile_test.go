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

package inboundidentity

import (
	"fmt"
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
)

func TestDescribe(t *testing.T) {
	const caller = "spiffe://example.test/frontend"
	const volumes = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES
	const rootfs = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	callers := make([]string, 17)
	for i := range callers {
		callers[i] = fmt.Sprintf("%s/%d", caller, i)
	}
	for _, tt := range []struct {
		name      string
		profile   string
		callers   []string
		fidelity  ateapi.SnapshotFidelity
		wantError bool
	}{
		{"volumes", Profile, []string{caller}, volumes, false},
		{"rootfs", Profile, []string{caller}, rootfs, false},
		{"unknown profile", "unknown", []string{caller}, volumes, true},
		{"empty profile", "", []string{caller}, volumes, true},
		{"no callers", Profile, nil, volumes, true},
		{"maximum callers", Profile, callers[:16], volumes, false},
		{"too many callers", Profile, callers, volumes, true},
		{"wildcard caller", Profile, []string{"spiffe://example.test/*"}, volumes, true},
		{"empty caller", Profile, []string{""}, volumes, true},
		{"non-SPIFFE caller", Profile, []string{"https://example.test/frontend"}, volumes, true},
		{"memory", Profile, []string{caller}, ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, true},
		{"unset fidelity", Profile, []string{caller}, 0, true},
		{"mixed volume", Profile, []string{caller}, volumes, true},
		{"two inbound sources", Profile, []string{caller}, volumes, true},
		{"no source", Profile, []string{caller}, volumes, false},
		{"separate volume with other sources", Profile, []string{caller}, volumes, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := &ateapi.InboundIdentityDataSource{Profile: tt.profile, AllowedCallerSpiffeIds: tt.callers}
			volume := &ateapi.Volume{SystemInfo: &ateapi.SystemInfoVolumeSource{
				DataSources: []*ateapi.SystemInfoDataSource{{InboundIdentity: source}},
			}}
			template := &ateapi.ActorTemplate{
				Volumes:        []*ateapi.Volume{volume},
				SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: tt.fidelity},
			}
			switch tt.name {
			case "mixed volume":
				volume.SystemInfo.DataSources = append(volume.SystemInfo.DataSources, &ateapi.SystemInfoDataSource{
					ActorMetadata: &ateapi.ActorMetadataDataSource{},
				})
			case "two inbound sources":
				template.Volumes = append(template.Volumes, volume)
			case "separate volume with other sources":
				template.Volumes = append(template.Volumes, &ateapi.Volume{SystemInfo: &ateapi.SystemInfoVolumeSource{
					DataSources: []*ateapi.SystemInfoDataSource{{ActorMetadata: &ateapi.ActorMetadataDataSource{}}, {TrustBundle: &ateapi.TrustBundleDataSource{}}},
				}})
			case "no source":
				template.Volumes = nil
				source = nil
			}
			got, err := Describe(template)
			if tt.wantError {
				if err == nil || got != nil {
					t.Fatalf("Describe() = (%v, %v), want nil and an error", got, err)
				}
			} else if err != nil || got != source {
				t.Fatalf("Describe() = (%v, %v), want (%v, nil)", got, err, source)
			}
		})
	}
}
