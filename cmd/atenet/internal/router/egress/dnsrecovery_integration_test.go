//go:build native_tls_integration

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

package egress

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"sigs.k8s.io/yaml"
)

const (
	dnsAnswer int32 = iota
	dnsServFail
	dnsDrop
	dnsEmpty
)

// TestEgressDNSRecovery runs the manifest's DNS probe cluster in Envoy against
// a UDP DNS server on loopback, and reads the result with DNSHealth. No actor
// traffic drives the probe. SUBSTRATE_EGRESS_MANIFEST names the egress
// manifest.
func TestEgressDNSRecovery(t *testing.T) {
	binary := os.Getenv("SUBSTRATE_NATIVE_TLS_ENVOY")
	manifestPath := os.Getenv("SUBSTRATE_EGRESS_MANIFEST")
	if binary == "" || manifestPath == "" {
		t.Fatal("SUBSTRATE_NATIVE_TLS_ENVOY and SUBSTRATE_EGRESS_MANIFEST must be set")
	}
	dns := startFakeDNS(t)
	upstreamPort := freeNativeTLSPort(t)
	adminPort := freeNativeTLSPort(t)
	gatewayPort := freeNativeTLSPort(t)

	var probe map[string]any
	for _, c := range manifestClusters(t, manifestPath) {
		if cluster := c.(map[string]any); cluster["name"] == "egress_dns_probe" {
			probe = cluster
		}
	}
	if probe == nil {
		t.Fatalf("%s has no egress_dns_probe cluster", manifestPath)
	}
	// The manifest dials port 443 and uses the pod's resolver.
	address := probe["load_assignment"].(map[string]any)["endpoints"].([]any)[0].(map[string]any)["lb_endpoints"].([]any)[0].(map[string]any)["endpoint"].(map[string]any)["address"].(map[string]any)["socket_address"].(map[string]any)
	address["port_value"] = upstreamPort
	probe["typed_dns_resolver_config"] = map[string]any{
		"name": "envoy.network.dns_resolver.cares",
		"typed_config": map[string]any{
			"@type":     "type.googleapis.com/envoy.extensions.network.dns_resolver.cares.v3.CaresDnsResolverConfig",
			"resolvers": []any{map[string]any{"socket_address": map[string]any{"address": "127.0.0.1", "port_value": dns.port}}},
		},
	}
	var config map[string]any
	if err := yaml.Unmarshal([]byte(dnsRecoveryHarness), &config); err != nil {
		t.Fatal(err)
	}
	config["admin"] = map[string]any{"address": loopbackAddress(adminPort)}
	static := config["static_resources"].(map[string]any)
	static["listeners"].([]any)[0].(map[string]any)["address"] = loopbackAddress(gatewayPort)
	static["clusters"] = []any{probe}
	raw, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "envoy.yaml")
	if err := os.WriteFile(configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-c", configPath, "--disable-hot-restart", "--concurrency", "1", "--log-level", "error")
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		<-done
		if t.Failed() {
			t.Log(output.String())
		}
	}()

	admin := net.JoinHostPort("127.0.0.1", strconv.Itoa(adminPort))
	health := NewDNSHealth(admin, http.DefaultTransport, time.Now)
	healthy := func() bool { return health.Check(t.Context()) == nil }
	// until polls as the kubelet does, and fails when Envoy exits or the
	// condition does not hold in time.
	until := func(what string, timeout time.Duration, cond func() bool) {
		t.Helper()
		start := time.Now()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for !cond() {
			select {
			case err := <-done:
				done <- err
				t.Fatalf("Envoy exited while waiting for %s: %v", what, err)
			case <-tick.C:
			}
			if time.Since(start) > timeout {
				t.Fatalf("no %s after %v", what, timeout)
			}
		}
		t.Logf("%s after %v", what, time.Since(start).Round(time.Second))
	}
	// advanced reports that the counter grew since the last sample that
	// health accepted before this call.
	advanced := func(counter *uint64) func() bool {
		from := *counter
		return func() bool {
			if !healthy() {
				t.Fatal("DNSHealth is unhealthy during a short failure")
			}
			return *counter > from
		}
	}

	until("first DNS success", 30*time.Second, func() bool { return healthy() && health.success > 0 })

	dns.mode.Store(dnsServFail)
	until("a brief DNS failure", 30*time.Second, advanced(&health.failure))
	dns.mode.Store(dnsAnswer)
	until("DNS success after the brief failure", 30*time.Second, advanced(&health.success))

	// The test upstream is down. That is not a DNS failure.
	request := func() int {
		res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gatewayPort)) + "/")
		if err != nil {
			return 0
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	if got := request(); got != http.StatusServiceUnavailable {
		t.Errorf("request with the upstream port closed = %d, want 503", got)
	}
	until("DNS success with the upstream port closed", 30*time.Second, advanced(&health.success))

	for _, outage := range []struct {
		name string
		mode int32
	}{
		{"SERVFAIL", dnsServFail},
		{"empty answers", dnsEmpty},
		{"dropped queries", dnsDrop},
	} {
		queries := dns.queries.Load()
		dns.mode.Store(outage.mode)
		until("unhealthy with "+outage.name, 2*time.Minute, func() bool { return !healthy() })
		if dns.queries.Load() == queries {
			t.Errorf("no DNS query during the %s outage", outage.name)
		}
		dns.mode.Store(dnsAnswer)
		until("healthy after "+outage.name, time.Minute, healthy)
	}

	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(upstreamPort)))
	if err != nil {
		t.Fatal(err)
	}
	upstream := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})}
	go func() { _ = upstream.Serve(l) }()
	defer upstream.Close()
	until("a fresh request", 10*time.Second, func() bool { return request() == http.StatusOK })
}

func loopbackAddress(port int) map[string]any {
	return map[string]any{"socket_address": map[string]any{"address": "127.0.0.1", "port_value": port}}
}

// fakeDNS answers every name with 127.0.0.1, or fails as mode says.
type fakeDNS struct {
	port    int
	mode    atomic.Int32
	queries atomic.Int32
}

func startFakeDNS(t *testing.T) *fakeDNS {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	s := &fakeDNS{port: conn.LocalAddr().(*net.UDPAddr).Port}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, peer, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var query dnsmessage.Message
			if query.Unpack(buf[:n]) != nil || len(query.Questions) != 1 {
				continue
			}
			s.queries.Add(1)
			mode := s.mode.Load()
			if mode == dnsDrop {
				continue
			}
			q := query.Questions[0]
			reply := dnsmessage.Message{
				Header:    dnsmessage.Header{ID: query.ID, Response: true, RecursionAvailable: true},
				Questions: query.Questions,
			}
			switch {
			case mode == dnsServFail:
				reply.RCode = dnsmessage.RCodeServerFailure
			case mode == dnsAnswer && q.Type == dnsmessage.TypeA:
				reply.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 1},
					Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
				}}
			}
			out, err := reply.Pack()
			if err != nil {
				return
			}
			_, _ = conn.WriteToUDP(out, peer)
		}
	}()
	return s
}

// The listener routes to the probe cluster, which no gateway listener does, so
// the test can send a request to the address Envoy resolved.
const dnsRecoveryHarness = `static_resources:
  listeners:
  - name: harness
    filter_chains:
    - filters:
      - name: envoy.filters.network.http_connection_manager
        typed_config:
          '@type': type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
          stat_prefix: harness
          route_config:
            virtual_hosts:
            - name: all
              domains: ['*']
              routes:
              - match:
                  prefix: /
                route:
                  cluster: egress_dns_probe
          http_filters:
          - name: envoy.filters.http.router
            typed_config:
              '@type': type.googleapis.com/envoy.extensions.filters.http.router.v3.Router
`
