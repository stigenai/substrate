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

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"go.ate.dev/substrate/api/ateapi/v1"
)

const (
	Profile  = "inbound-identity-v1"
	FileName = "inbound.json"
)

// Describe validates the inbound identity source. A nil source means no opt-in.
func Describe(t *ateapi.ActorTemplate) (*ateapi.InboundIdentityDataSource, error) {
	var selected *ateapi.InboundIdentityDataSource
	for _, volume := range t.GetVolumes() {
		sources := volume.GetSystemInfo().GetDataSources()
		for _, source := range sources {
			inbound := source.GetInboundIdentity()
			if inbound == nil {
				continue
			}
			if selected != nil || len(sources) != 1 {
				return nil, fmt.Errorf("inbound identity requires one dedicated volume")
			}
			selected = inbound
		}
	}
	if selected == nil {
		return nil, nil
	}
	if selected.GetProfile() != Profile {
		return nil, fmt.Errorf("unsupported inbound identity profile")
	}
	callers := selected.GetAllowedCallerSpiffeIds()
	if len(callers) < 1 || len(callers) > 16 {
		return nil, fmt.Errorf("inbound identity requires 1 to 16 caller SPIFFE IDs")
	}
	for _, caller := range callers {
		if _, err := spiffeid.FromString(caller); err != nil {
			return nil, fmt.Errorf("invalid inbound caller SPIFFE ID")
		}
	}
	switch t.GetSnapshotConfig().GetPreferredFidelity() {
	case ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES, ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS:
		return selected, nil
	default:
		return nil, fmt.Errorf("inbound identity requires snapshots without memory")
	}
}

// Audience returns the audience for an actor's inbound token.
func Audience(atespace, name string) string {
	return "urn:ate:actor-inbound:" + atespace + "/" + name
}
