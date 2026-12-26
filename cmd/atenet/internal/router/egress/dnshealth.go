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
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Envoy stats of the egress_dns_probe cluster in atenet-egress.yaml.
const (
	dnsProbeSuccess = "cluster.egress_dns_probe.update_success"
	dnsProbeFailure = "cluster.egress_dns_probe.update_failure"
)

const (
	// DNS is down after this many reads in a row found new failures and no
	// new success, over at least this long.
	dnsDownAdvances = 3
	dnsDownAfter    = 10 * time.Second
	// Below the 500ms that /readyz gives its checks.
	dnsStatsTimeout = 400 * time.Millisecond
	// The two stats lines are well below this.
	dnsStatsMaxBytes = 512
)

// DNSHealth is a readiness check that fails while Envoy cannot resolve the
// name of its DNS probe cluster. It reads the counters of that cluster from
// the Envoy admin interface, so actor traffic does not change the result.
type DNSHealth struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu               sync.Mutex
	seen, unhealthy  bool
	success, failure uint64
	advances         int
	since            time.Time
	readErr          error
}

// NewDNSHealth reads the Envoy admin interface at adminAddr.
func NewDNSHealth(adminAddr string, transport http.RoundTripper, now func() time.Time) *DNSHealth {
	const filter = `^cluster\.egress_dns_probe\.update_(success|failure)$`
	return &DNSHealth{
		url: "http://" + adminAddr + "/stats?filter=" + url.QueryEscape(filter),
		client: &http.Client{
			Transport: transport,
			Timeout:   dnsStatsTimeout,
			// A redirect is not an answer, and could point anywhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: now,
	}
}

// Check returns an error while DNS is down. A failed read proves nothing about
// DNS, so it keeps the last verdict. That also keeps an Envoy config without
// the probe cluster Ready.
func (h *DNSHealth) Check(ctx context.Context) error {
	// Held across the read, so that an older sample cannot follow a newer one
	// and look like a counter reset.
	h.mu.Lock()
	defer h.mu.Unlock()

	success, failure, err := h.read(ctx)
	switch {
	case err != nil && h.readErr == nil:
		slog.WarnContext(ctx, "Reading the Envoy DNS probe stats failed; keeping the last verdict", slog.Any("err", err))
	case err == nil && h.readErr != nil:
		slog.InfoContext(ctx, "Reading the Envoy DNS probe stats recovered")
	}
	h.readErr = err
	if err == nil {
		h.observe(success, failure, h.now())
	}
	if h.unhealthy {
		return errors.New("DNS resolution in Envoy is failing")
	}
	return nil
}

// observe applies one sample of the two counters.
func (h *DNSHealth) observe(success, failure uint64, now time.Time) {
	switch {
	case !h.seen:
	case success < h.success || failure < h.failure:
		// Envoy restarted. Only a new success clears an unhealthy verdict.
		h.advances = 0
	case success > h.success:
		h.advances = 0
		h.unhealthy = false
	case failure > h.failure:
		if h.advances == 0 {
			h.since = now
		}
		h.advances++
		if h.advances >= dnsDownAdvances && now.Sub(h.since) >= dnsDownAfter {
			h.unhealthy = true
		}
	}
	h.seen, h.success, h.failure = true, success, failure
}

// read returns the two counters. Its errors hold no response data.
func (h *DNSHealth) read(ctx context.Context) (success, failure uint64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
	if err != nil {
		return 0, 0, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, dnsStatsMaxBytes+1))
	if err != nil {
		return 0, 0, err
	}
	if len(body) > dnsStatsMaxBytes {
		return 0, 0, fmt.Errorf("body over %d bytes", dnsStatsMaxBytes)
	}
	return parseDNSStats(string(body))
}

// parseDNSStats accepts exactly one "name: value" line for each counter.
func parseDNSStats(body string) (success, failure uint64, err error) {
	invalid := errors.New("body is not the two DNS probe counters")
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) != 2 {
		return 0, 0, invalid
	}
	values := map[string]uint64{}
	for _, line := range lines {
		name, raw, _ := strings.Cut(line, ": ")
		value, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || name != dnsProbeSuccess && name != dnsProbeFailure {
			return 0, 0, invalid
		}
		values[name] = value
	}
	if len(values) != 2 {
		return 0, 0, invalid
	}
	return values[dnsProbeSuccess], values[dnsProbeFailure], nil
}
