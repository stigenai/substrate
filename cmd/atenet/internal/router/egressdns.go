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

package router

import (
	"time"

	"go.ate.dev/substrate/cmd/atenet/internal/router/egress"
	"go.ate.dev/substrate/internal/serverboot"
)

// addEgressDNSCheck makes the Envoy egress gateway report not ready while
// Envoy cannot resolve names. Only that gateway has the DNS probe cluster.
func addEgressDNSCheck(cfg routerConfig, readiness *serverboot.Readiness, now func() time.Time) {
	if cfg.Mode != ModeEgress || cfg.atenetRouter() != atenetRouterEnvoy {
		return
	}
	transport := newLoopbackTransport()
	// The admin interface is in this pod.
	transport.Proxy = nil
	readiness.AddCheck("egress-dns", egress.NewDNSHealth(cfg.EnvoyAdminAddr, transport, now).Check)
}
