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
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type dnsSample struct {
	at               time.Duration
	success, failure uint64
	unhealthy        bool
}

func TestEgressDNSHealth(t *testing.T) {
	s := time.Second
	down := []dnsSample{{0, 1, 0, false}, {1 * s, 1, 1, false}, {6 * s, 1, 2, false}, {11 * s, 1, 3, true}}
	after := func(more ...dnsSample) []dnsSample { return append(down[:len(down):len(down)], more...) }
	for _, tc := range []struct {
		name    string
		samples []dnsSample
	}{
		{"three advances over 10s", down},
		{"two advances", []dnsSample{{0, 1, 0, false}, {1 * s, 1, 1, false}, {60 * s, 1, 2, false}}},
		{"just below 10s", []dnsSample{{0, 1, 0, false}, {1 * s, 1, 1, false}, {6 * s, 1, 2, false}, {11*s - time.Nanosecond, 1, 3, false}, {11 * s, 1, 4, true}}},
		{"old failures at the baseline", []dnsSample{{0, 0, 50, false}, {30 * s, 0, 50, false}, {60 * s, 0, 50, false}}},
		{"first sample is only the baseline", []dnsSample{{0, 0, 5, false}, {1 * s, 0, 6, false}, {12 * s, 0, 7, false}}},
		{"one burst then idle reads", []dnsSample{{0, 1, 0, false}, {1 * s, 1, 100, false}, {30 * s, 1, 100, false}, {60 * s, 1, 100, false}}},
		{"idle time alone", []dnsSample{{0, 0, 0, false}, {time.Hour, 0, 0, false}}},
		{"success clears the streak", []dnsSample{{0, 1, 0, false}, {1 * s, 1, 1, false}, {6 * s, 1, 2, false}, {8 * s, 2, 2, false}, {11 * s, 2, 3, false}, {30 * s, 2, 4, false}, {31 * s, 2, 5, true}}},
		{"fresh success restores", after(dnsSample{12 * s, 2, 3, false})},
		{"success with a failure restores", after(dnsSample{12 * s, 2, 4, false}, dnsSample{13 * s, 2, 5, false})},
		{"idle reads keep the verdict", after(dnsSample{60 * s, 1, 3, true})},
		{"failure reset keeps the verdict until success", after(dnsSample{12 * s, 1, 0, true}, dnsSample{13 * s, 1, 0, true}, dnsSample{14 * s, 2, 0, false})},
		{"success reset keeps the verdict", after(dnsSample{12 * s, 0, 3, true}, dnsSample{13 * s, 1, 3, false})},
		{"success reset discards the streak", []dnsSample{{0, 5, 0, false}, {1 * s, 5, 1, false}, {6 * s, 5, 2, false}, {11 * s, 0, 3, false}, {12 * s, 0, 4, false}, {30 * s, 0, 5, false}}},
		{"failure reset discards the streak", []dnsSample{{0, 1, 5, false}, {1 * s, 1, 6, false}, {6 * s, 1, 7, false}, {11 * s, 1, 0, false}, {12 * s, 1, 1, false}, {30 * s, 1, 2, false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewDNSHealth("", nil, time.Now)
			start := time.Unix(1000, 0)
			for i, sample := range tc.samples {
				h.observe(sample.success, sample.failure, start.Add(sample.at))
				if h.unhealthy != sample.unhealthy {
					t.Fatalf("sample %d: unhealthy = %v, want %v", i, h.unhealthy, sample.unhealthy)
				}
			}
		})
	}
}

const (
	dnsSuccessStat = "cluster.egress_dns_probe.update_success"
	dnsFailureStat = "cluster.egress_dns_probe.update_failure"
)

func TestEgressDNSStats(t *testing.T) {
	pair := dnsSuccessStat + ": 1\n" + dnsFailureStat + ": 2\n"
	one := func(success string) string { return dnsSuccessStat + ": " + success + "\n" + dnsFailureStat + ": 2\n" }
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer target.Close()

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		ok      bool
	}{
		{"pair", reply(200, pair), true},
		{"other order, no final newline", reply(200, dnsFailureStat+": 2\n"+dnsSuccessStat+": 1"), true},
		{"largest value", reply(200, one("18446744073709551615")), true},
		{"empty, as with no probe cluster", reply(200, ""), false},
		{"one line", reply(200, dnsSuccessStat+": 1\n"), false},
		{"duplicate", reply(200, dnsSuccessStat+": 1\n"+dnsSuccessStat+": 1\n"), false},
		{"third line", reply(200, pair+dnsFailureStat+": 2\n"), false},
		{"other name", reply(200, dnsSuccessStat+": 1\ncluster.other.update_failure: 2\n"), false},
		{"blank line", reply(200, pair+"\n"), false},
		{"no space", reply(200, strings.ReplaceAll(pair, ": ", ":")), false},
		{"plus sign", reply(200, one("+1")), false},
		{"minus sign", reply(200, one("-1")), false},
		{"fraction", reply(200, one("1.5")), false},
		{"overflow", reply(200, one("18446744073709551616")), false},
		{"trailing data", reply(200, one("1 x")), false},
		// The cut body would parse, so only the size check refuses it.
		{"oversized", reply(200, dnsSuccessStat+": 1\n"+dnsFailureStat+": "+strings.Repeat("0", 2000)+"1\n"), false},
		{"not found", reply(404, pair), false},
		{"redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }, false},
		{"timeout", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, false},
		{"connection closed", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/stats" ||
					r.URL.Query().Get("filter") != `^cluster\.egress_dns_probe\.update_(success|failure)$` {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				tc.handler(w, r)
			}))
			defer admin.Close()
			h := NewDNSHealth(admin.Listener.Addr().String(), http.DefaultTransport, time.Now)
			// /readyz gives its checks 500ms.
			if got := h.client.Timeout; got <= 0 || got >= 500*time.Millisecond {
				t.Fatalf("read timeout = %v, want below 500ms", got)
			}
			if err := h.Check(t.Context()); err != nil {
				t.Errorf("Check() = %v, want nil: a read proves no DNS failure", err)
			}
			if h.seen != tc.ok {
				t.Errorf("sample accepted = %v, want %v", h.seen, tc.ok)
			}
			if (h.readErr == nil) != tc.ok {
				t.Errorf("read error = %v, want accepted = %v", h.readErr, tc.ok)
			}
			if h.readErr != nil && strings.Contains(h.readErr.Error(), "egress_dns_probe.update_success:") {
				t.Errorf("read error holds response data: %v", h.readErr)
			}
		})
	}
	if n := redirected.Load(); n != 0 {
		t.Errorf("redirect target got %d requests, want 0", n)
	}
}

// Readiness probes can overlap. A read error must keep the last verdict.
func TestEgressDNSHealthConcurrentAndReadError(t *testing.T) {
	var failures atomic.Uint64
	var broken atomic.Bool
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, dnsSuccessStat+": 0\n"+dnsFailureStat+": "+strconv.FormatUint(failures.Add(1), 10)+"\n")
	}))
	defer admin.Close()
	var clock atomic.Int64
	h := NewDNSHealth(admin.Listener.Addr().String(), http.DefaultTransport, func() time.Time {
		return time.Unix(clock.Add(int64(6)), 0)
	})

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.Check(context.Background())
		}()
	}
	wg.Wait()
	if err := h.Check(t.Context()); err == nil {
		t.Fatal("Check() = nil after failures only, want an error")
	}
	broken.Store(true)
	if err := h.Check(t.Context()); err == nil {
		t.Fatal("Check() = nil after a read error, want the last verdict")
	}
}
