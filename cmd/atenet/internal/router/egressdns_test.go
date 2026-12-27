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
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/serverboot"
)

func TestEgressDNSReadiness(t *testing.T) {
	var reads atomic.Int32
	var success, failure, clock atomic.Int64
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = io.WriteString(w, "cluster.egress_dns_probe.update_failure: "+strconv.FormatInt(failure.Load(), 10)+
			"\ncluster.egress_dns_probe.update_success: "+strconv.FormatInt(success.Load(), 10)+"\n")
	}))
	defer admin.Close()
	now := func() time.Time { return time.Unix(clock.Load(), 0) }

	for _, tc := range []struct {
		name string
		mode Mode
		// dataplane is --atenet-dataplane.
		dataplane string
		checked   bool
	}{
		{"envoy egress", ModeEgress, "envoy", true},
		{"agentgateway egress", ModeEgress, "agentgateway", false},
		{"envoy ingress", ModeIngress, "envoy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads.Store(0)
			readiness := &serverboot.Readiness{}
			addEgressDNSCheck(routerConfig{Mode: tc.mode, AtenetRouter: tc.dataplane, EnvoyAdminAddr: admin.Listener.Addr().String()}, readiness, now)

			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := l.Addr().String()
			_ = l.Close()
			go serverboot.StartHealthServer(t.Context(), addr, readiness)
			get := func(path string) int {
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					res, err := http.Get("http://" + addr + path)
					if err == nil {
						_ = res.Body.Close()
						return res.StatusCode
					}
					if time.Now().After(deadline) {
						t.Fatalf("GET %s: %v", path, err)
					}
				}
			}
			want := func(path string, status int) {
				t.Helper()
				if got := get(path); got != status {
					t.Errorf("GET %s = %d, want %d", path, got, status)
				}
			}

			want("/readyz", 200)
			for range 3 {
				failure.Add(1)
				clock.Add(6)
				get("/readyz")
			}
			if tc.checked {
				want("/readyz", 503)
			} else {
				want("/readyz", 200)
			}
			want("/healthz", 200)
			success.Add(1)
			want("/readyz", 200)
			readiness.MarkNotReady()
			want("/readyz", 503)
			if got := reads.Load() > 0; got != tc.checked {
				t.Errorf("read the Envoy stats = %v, want %v", got, tc.checked)
			}
		})
	}
}

// Run must register the check: a /readyz request then reads the Envoy stats.
func TestEgressDNSCheckRegisteredByRun(t *testing.T) {
	var reads atomic.Int32
	admin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("filter") && strings.Contains(r.URL.RawQuery, "egress_dns_probe") {
			reads.Add(1)
		}
	}))
	defer admin.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	health := l.Addr().String()
	_ = l.Close()
	caPath, clientCertPath := writeTestTLSMaterial(t)

	srv, err := NewRouterServer(routerConfig{
		Gates:          preview.NewForTest(t),
		Mode:           ModeEgress,
		EnvoyAdminAddr: admin.Listener.Addr().String(),
		HealthAddr:     health,
		MetricsAddr:    "127.0.0.1:0",
		ExtprocAddr:    "127.0.0.1",
		Auth:           authConfig{AteapiCAFile: caPath, AteapiClientCertPath: clientCertPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	for deadline := time.Now().Add(10 * time.Second); reads.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if res, err := http.Get("http://" + health + "/readyz"); err == nil {
			_ = res.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatal("/readyz does not read the Envoy DNS probe stats")
		}
	}
}

func probePath(p *corev1.Probe) string {
	if p == nil || p.HTTPGet == nil {
		return ""
	}
	return p.HTTPGet.Path
}

// The DNS probe cluster serves no traffic, and nothing restarts a pod for it.
func TestEgressManifestDNSProbe(t *testing.T) {
	raw := envoyConfig(t)
	var bootstrap struct {
		StaticResources struct {
			Clusters []map[string]any `json:"clusters"`
		} `json:"static_resources"`
	}
	if err := yaml.Unmarshal([]byte(raw), &bootstrap); err != nil {
		t.Fatalf("parsing envoy.yaml: %v", err)
	}
	var probe map[string]any
	for _, c := range bootstrap.StaticResources.Clusters {
		if c["name"] == "egress_dns_probe" {
			probe = c
		}
	}
	if probe == nil {
		t.Fatal("no egress_dns_probe cluster")
	}
	got, err := yaml.Marshal(probe)
	if err != nil {
		t.Fatal(err)
	}
	const want = `connect_timeout: 1s
dns_failure_refresh_rate:
  base_interval: 5s
  max_interval: 5s
dns_lookup_family: AUTO
dns_refresh_rate: 5s
load_assignment:
  cluster_name: egress_dns_probe
  endpoints:
  - lb_endpoints:
    - endpoint:
        address:
          socket_address:
            address: kubernetes.default.svc
            port_value: 443
name: egress_dns_probe
respect_dns_ttl: false
type: LOGICAL_DNS
`
	if string(got) != want {
		t.Errorf("egress_dns_probe cluster =\n%s\nwant\n%s", got, want)
	}
	// Its name and its load assignment. A third use would be a route to it.
	if n := strings.Count(raw, "egress_dns_probe\n"); n != 2 {
		t.Errorf("envoy.yaml names egress_dns_probe %d times, want 2", n)
	}

	d := findDeployment(t, egressManifest, "atenet-egress")
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == "ext-proc" && probePath(c.ReadinessProbe) != "/readyz" {
			t.Errorf("ext-proc readiness probe = %q, want /readyz, which runs the DNS check", probePath(c.ReadinessProbe))
		}
		for _, p := range []struct{ kind, path string }{
			{"liveness", probePath(c.LivenessProbe)},
			{"startup", probePath(c.StartupProbe)},
		} {
			if p.path == "/readyz" {
				t.Errorf("container %s has a %s probe on /readyz, which fails while DNS is down", c.Name, p.kind)
			}
		}
	}
}
