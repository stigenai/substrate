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

package egresspolicy

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
)

func httpRule(patterns ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Http: &ateapi.HttpRule{Hostnames: patterns}}
}

func httpRuleOnPorts(ports *ateapi.Ports, patterns ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Http: &ateapi.HttpRule{Hostnames: patterns, Ports: ports}}
}

func httpsRule(patterns ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: patterns}}
}

func passthroughRule(ports *ateapi.Ports, patterns ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: patterns, Ports: ports}}
}

func ports(numbers ...int32) *ateapi.Ports { return &ateapi.Ports{Numbers: numbers} }

func allPorts() *ateapi.Ports { return &ateapi.Ports{All: &ateapi.AllPorts{}} }

func policy(rules ...*ateapi.EgressRule) *ateapi.EgressPolicy {
	return &ateapi.EgressPolicy{Rules: rules}
}

func mustCompile(t *testing.T, p *ateapi.EgressPolicy) *Policy {
	t.Helper()
	compiled, errs := Compile(p)
	if len(errs) != 0 {
		t.Fatalf("Compile: %v", errs)
	}
	return compiled
}

func host(name string) Destination { return Destination{Hostname: name} }

func addr(ip string) Destination { return Destination{IP: netip.MustParseAddr(ip)} }

func TestParseHostnamePattern(t *testing.T) {
	valid := []string{
		"example.com",
		"api.example.com",
		"*.example.com",
		"*.com",
		"*",
		"a-b.example.com",
		"1.example.com",
		"xn--bcher-kva.example",
	}
	for _, raw := range valid {
		pattern, err := ParseHostnamePattern(raw)
		if err != nil {
			t.Errorf("ParseHostnamePattern(%q) = %v, want ok", raw, err)
			continue
		}
		if pattern.String() != raw {
			t.Errorf("ParseHostnamePattern(%q).String() = %q", raw, pattern.String())
		}
	}

	invalid := []string{
		"",
		"*.",
		"**",
		"API.EXAMPLE.COM",
		"example.com.",
		"192.0.2.1",
		"01.2.3.4",
		"example.123",
		"2001:db8::1",
		"example.com:443",
		"https://example.com",
		"api.*.example.com",
		"**.example.com",
		"*example.com",
		"foo..example.com",
		"-a.example.com",
		"bücher.example",
	}
	for _, raw := range invalid {
		if _, err := ParseHostnamePattern(raw); err == nil {
			t.Errorf("ParseHostnamePattern(%q) = ok, want error", raw)
		}
	}
}

func TestHostnamePatternMatches(t *testing.T) {
	tests := []struct {
		pattern  string
		hostname string
		want     bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "api.example.com", false},
		{"example.com", "example.org", false},
		{"example.com", "notexample.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", "notexample.com", false},
		{"*.example.com", ".example.com", false},
		{"*.com", "example.com", true},
		{"*.com", "com", false},
		{"*", "example.com", true},
		{"*", "a.b.example.com", true},
		{"*", "", false},
	}
	for _, tc := range tests {
		pattern, err := ParseHostnamePattern(tc.pattern)
		if err != nil {
			t.Fatalf("ParseHostnamePattern(%q): %v", tc.pattern, err)
		}
		if got := pattern.Matches(tc.hostname); got != tc.want {
			t.Errorf("%q.Matches(%q) = %v, want %v", tc.pattern, tc.hostname, got, tc.want)
		}
	}
}

func TestNormalizeAuthority(t *testing.T) {
	tests := []struct {
		authority string
		want      Destination
		wantErr   bool
	}{
		{authority: "example.com", want: host("example.com")},
		{authority: "example.com:8443", want: Destination{Hostname: "example.com", Port: 8443}},
		{authority: "API.Example.COM", want: host("api.example.com")},
		{authority: "example.com.", want: host("example.com")},
		{authority: "example.com.:443", want: Destination{Hostname: "example.com", Port: 443}},
		{authority: "192.0.2.1", want: addr("192.0.2.1")},
		{authority: "192.0.2.1:80", want: Destination{IP: netip.MustParseAddr("192.0.2.1"), Port: 80}},
		{authority: "[2001:db8::1]:443", want: Destination{IP: netip.MustParseAddr("2001:db8::1"), Port: 443}},
		{authority: "[2001:db8::1]", want: addr("2001:db8::1")},
		{authority: "2001:db8::1", want: addr("2001:db8::1")},
		{authority: "[::ffff:192.0.2.1]:80", want: Destination{IP: netip.MustParseAddr("192.0.2.1"), Port: 80}},
		{authority: "", wantErr: true},
		{authority: "example.com..", wantErr: true},
		{authority: "example.com:0", wantErr: true},
		{authority: "example.com:99999", wantErr: true},
		{authority: "example.com:https", wantErr: true},
		{authority: "[fe80::1%25eth0]:443", wantErr: true},
		{authority: "bücher.example", wantErr: true},
		{authority: "exa mple.com", wantErr: true},
		{authority: "http://example.com", wantErr: true},
		{authority: "example.com/path", wantErr: true},
		{authority: "_dmarc.example.com", wantErr: true},
	}
	for _, tc := range tests {
		got, err := NormalizeAuthority(tc.authority)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeAuthority(%q) = %+v, want error", tc.authority, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeAuthority(%q): %v", tc.authority, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeAuthority(%q) = %+v, want %+v", tc.authority, got, tc.want)
		}
	}
}

func TestNormalizeHostname(t *testing.T) {
	tests := []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{raw: "example.com", want: "example.com", wantOK: true},
		{raw: "example.com.", want: "example.com", wantOK: true},
		{raw: "API.Example.COM.", want: "api.example.com", wantOK: true},
		{raw: "xn--bcher-kva.example.", want: "xn--bcher-kva.example", wantOK: true},
		{raw: "", wantOK: false},
		{raw: ".", wantOK: false},
		{raw: "example.com..", wantOK: false},
		{raw: "192.0.2.1", wantOK: false},
		{raw: "192.0.2.1.", wantOK: false},
		{raw: "01.2.3.4.", wantOK: false},
		{raw: "_dmarc.example.com.", wantOK: false},
		{raw: "bücher.example.", wantOK: false},
		{raw: "*.example.com", wantOK: false},
	}
	for _, tc := range tests {
		got, ok := NormalizeHostname(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("NormalizeHostname(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestTokenURLDestination(t *testing.T) {
	tests := []struct {
		raw    string
		want   Destination
		wantOK bool
	}{
		{raw: "https://sts.googleapis.com/v1/token", want: Destination{Hostname: "sts.googleapis.com", Port: 443}, wantOK: true},
		{raw: "https://STS.Example.com./token", want: Destination{Hostname: "sts.example.com", Port: 443}, wantOK: true},
		{raw: "https://sts.example.com:8443/token", want: Destination{Hostname: "sts.example.com", Port: 8443}, wantOK: true},
		{raw: "https://sts.example.com", want: Destination{Hostname: "sts.example.com", Port: 443}, wantOK: true},
		{raw: "http://sts.example.com/token"},
		{raw: "https://user:pass@sts.example.com/token"},
		{raw: "https://sts.example.com/token?audience=x"},
		{raw: "https://sts.example.com/token#frag"},
		{raw: "https://sts.example.com?"},
		{raw: "https://sts.example.com#"},
		{raw: "https://sts.example.com/token?#"},
		{raw: "https://192.0.2.1/token"},
		{raw: "https://[2001:db8::1]/token"},
		{raw: "https://sts.example.com:0/token"},
		{raw: "https://sts.example.com:99999/token"},
		{raw: "https:///token"},
		{raw: "sts.example.com/token"},
		{raw: ""},
	}
	for _, tc := range tests {
		got, ok := TokenURLDestination(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("TokenURLDestination(%q) = (%+v, %v), want (%+v, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCompileReportsAndDropsInvalidEntries(t *testing.T) {
	compiled, errs := Compile(policy(
		httpRule("good.example.com", "BAD.example.com"),
		passthroughRule(ports(443, 0), "*"),
		passthroughRule(nil, "*"),
	))
	if len(errs) != 3 {
		t.Fatalf("Compile errors = %v, want 3", errs)
	}
	if compiled.RuleCount() != 3 {
		t.Errorf("RuleCount = %d, want 3", compiled.RuleCount())
	}
	if d := compiled.EvaluateRequest(host("good.example.com"), false); !d.Allowed || d.RuleIndex != 0 {
		t.Errorf("valid pattern of a partly invalid rule should still match, got %+v", d)
	}
	if d := compiled.EvaluateRequest(host("bad.example.com"), false); d.Allowed {
		t.Errorf("dropped pattern must not match, got %+v", d)
	}
}

func TestEvaluateRequest(t *testing.T) {
	effects := &ateapi.HttpRuleEffects{
		ReplaceHeaders: []*ateapi.CredentialHeader{{
			Header:        "authorization",
			Prefix:        "Bearer ",
			CredentialUri: "ate-secret://k8s/default/token",
		}},
	}
	tlsEffects := &ateapi.HttpsUpstreamTlsEffects{
		ClientCertificate: &ateapi.ClientCertificateSource{ActorCertificate: &ateapi.ActorClientCertificateSource{KeyType: ateapi.ActorCertificateKeyType_ACTOR_CERTIFICATE_KEY_TYPE_ECDSA_P384}},
	}
	withEffects := &ateapi.EgressRule{Https: &ateapi.HttpsRule{
		Hostnames:  []string{"api.example.com"},
		Effects:    effects,
		TlsEffects: tlsEffects,
	}}

	tests := []struct {
		name      string
		policy    *ateapi.EgressPolicy
		dest      Destination
		decrypted bool
		want      Decision
	}{
		{
			name:   "no rules denies",
			policy: policy(),
			dest:   host("example.com"),
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "exact hostname",
			policy: policy(httpRule("example.com")),
			dest:   host("example.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "http rule does not match another name",
			policy: policy(httpRule("example.com")),
			dest:   host("example.org"),
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "wildcard hostname",
			policy: policy(httpRule("*.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "star matches every name",
			policy: policy(httpRule("*")),
			dest:   host("anything.example"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "any pattern in the rule matches",
			policy: policy(httpRule("other.example", "example.com")),
			dest:   host("example.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "star matches an ip literal",
			policy: policy(httpRule("*")),
			dest:   Destination{IP: netip.MustParseAddr("192.0.2.1"), Port: 80},
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "a name does not match an ip literal",
			policy: policy(httpRule("example.com", "*.example.com")),
			dest:   Destination{IP: netip.MustParseAddr("192.0.2.1"), Port: 80},
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "an empty destination matches nothing",
			policy: policy(httpRule("*")),
			dest:   Destination{Port: 80},
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "http rule does not decide a decrypted request",
			policy: policy(httpRule("api.example.com")),
			dest:   host("api.example.com"), decrypted: true,
			want: Decision{RuleIndex: -1},
		},
		{
			name:   "https rule does not decide a cleartext request",
			policy: policy(httpsRule("api.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "https rule decides a decrypted request and carries its effects",
			policy: policy(httpRule("api.example.com"), withEffects),
			dest:   host("api.example.com"), decrypted: true,
			want: Decision{Allowed: true, RuleIndex: 1, Effects: effects, TLSEffects: tlsEffects},
		},
		{
			name:   "passthrough rule never decides a request",
			policy: policy(passthroughRule(allPorts(), "*")),
			dest:   host("api.example.com"), decrypted: true,
			want: Decision{RuleIndex: -1},
		},
		{
			name:   "dialed port outside the rule",
			policy: policy(httpRuleOnPorts(ports(8080), "api.example.com")),
			dest:   Destination{Hostname: "api.example.com", Port: 80},
			want:   Decision{RuleIndex: -1},
		},
		{
			name:   "dialed port in the rule",
			policy: policy(httpRuleOnPorts(ports(8080), "api.example.com")),
			dest:   Destination{Hostname: "api.example.com", Port: 8080},
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "default http port",
			policy: policy(httpRule("api.example.com")),
			dest:   Destination{Hostname: "api.example.com", Port: 80},
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "default https port",
			policy: policy(httpsRule("api.example.com")),
			dest:   Destination{Hostname: "api.example.com", Port: 443}, decrypted: true,
			want: Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "any port",
			policy: policy(httpRuleOnPorts(allPorts(), "api.example.com")),
			dest:   Destination{Hostname: "api.example.com", Port: 8080},
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "unknown dialed port is not enforced",
			policy: policy(httpRuleOnPorts(ports(8080), "api.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "exact pattern beats an earlier wildcard",
			policy: policy(httpRule("*.example.com"), httpRule("api.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
		{
			name:   "labeled wildcard beats an earlier star",
			policy: policy(httpRule("*"), httpRule("*.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
		{
			name:   "named port beats an earlier any port on the same pattern",
			policy: policy(httpRuleOnPorts(allPorts(), "api.example.com"), httpRuleOnPorts(ports(80), "api.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
		{
			name:   "name specificity outranks port specificity",
			policy: policy(httpRuleOnPorts(ports(80), "*.example.com"), httpRuleOnPorts(allPorts(), "api.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
		{
			name:   "a full tie keeps policy order",
			policy: policy(httpRule("*.example.com"), httpRule("*.example.com")),
			dest:   host("api.example.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			// A rule ranks by its best matching pattern.
			name:   "a rule holding star and an exact name wins the exact name",
			policy: policy(httpRule("*", "api.google.com"), httpRule("*.google.com")),
			dest:   host("api.google.com"),
			want:   Decision{Allowed: true, RuleIndex: 0},
		},
		{
			name:   "a rule holding star and an exact name loses other names to a labeled wildcard",
			policy: policy(httpRule("*", "api.google.com"), httpRule("*.google.com")),
			dest:   host("admin.google.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
		{
			name:   "empty rule matches nothing",
			policy: policy(&ateapi.EgressRule{}, httpRule("example.com")),
			dest:   host("example.com"),
			want:   Decision{Allowed: true, RuleIndex: 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mustCompile(t, tc.policy).EvaluateRequest(tc.dest, tc.decrypted); got != tc.want {
				t.Errorf("EvaluateRequest(%+v, %v) = %+v, want %+v", tc.dest, tc.decrypted, got, tc.want)
			}
		})
	}
}

func httpsRuleOnPorts(ports *ateapi.Ports, patterns ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: patterns, Ports: ports}}
}

func TestSNIRules(t *testing.T) {
	mitm := func(patterns ...string) []SNIRule {
		rules := make([]SNIRule, len(patterns))
		for i, p := range patterns {
			rules[i] = SNIRule{Pattern: p, Mode: SNIModeMITM}
		}
		return rules
	}
	passthrough := func(patterns ...string) []SNIRule {
		rules := make([]SNIRule, len(patterns))
		for i, p := range patterns {
			rules[i] = SNIRule{Pattern: p, Mode: SNIModePassthrough}
		}
		return rules
	}
	tests := []struct {
		name   string
		policy *ateapi.EgressPolicy
		port   uint16
		want   []SNIRule
	}{
		{name: "no rules", policy: &ateapi.EgressPolicy{}, port: 443},
		{name: "http rules decide requests, not connections", policy: policy(httpRule("api.example.com")), port: 80},
		{name: "tls_passthrough on a named port", policy: policy(passthroughRule(ports(443), "tls.example.com", "*")), port: 443, want: passthrough("tls.example.com", "*")},
		{name: "tls_passthrough on all ports", policy: policy(passthroughRule(allPorts(), "tls.example.com")), port: 8443, want: passthrough("tls.example.com")},
		{name: "https on its default port", policy: policy(httpsRule("api.example.com", "*.example.org")), port: 443, want: mitm("api.example.com", "*.example.org")},
		{name: "https default port covers no other", policy: policy(httpsRule("api.example.com")), port: 8443},
		{name: "https on a named port", policy: policy(httpsRuleOnPorts(ports(8443, 9443), "api.example.com")), port: 9443, want: mitm("api.example.com")},
		{name: "https on all ports", policy: policy(httpsRuleOnPorts(allPorts(), "api.example.com")), port: 12345, want: mitm("api.example.com")},
		{
			name: "https and tls_passthrough rules for the dialed port",
			policy: policy(
				httpsRule("api.example.com"),
				httpsRuleOnPorts(ports(8443), "alt.example.com"),
				httpRule("plain.example.com"),
				passthroughRule(ports(443), "pinned.example.com"),
				passthroughRule(ports(8443), "other-pinned.example.com"),
			),
			port: 443,
			want: []SNIRule{
				{Pattern: "api.example.com", Mode: SNIModeMITM},
				{Pattern: "pinned.example.com", Mode: SNIModePassthrough},
			},
		},
		{
			// Name specificity outranks port specificity across https and tls_passthrough.
			name: "most specific first across https and tls_passthrough",
			policy: policy(
				httpsRule("*"),
				passthroughRule(allPorts(), "a.example.com"),
				httpsRule("*.example.com"),
				httpsRule("b.example.com"),
				passthroughRule(ports(443), "*.example.org"),
				httpsRuleOnPorts(allPorts(), "*.example.net"),
			),
			port: 443,
			want: []SNIRule{
				{Pattern: "b.example.com", Mode: SNIModeMITM},
				{Pattern: "a.example.com", Mode: SNIModePassthrough},
				{Pattern: "*.example.com", Mode: SNIModeMITM},
				{Pattern: "*.example.org", Mode: SNIModePassthrough},
				{Pattern: "*.example.net", Mode: SNIModeMITM},
				{Pattern: "*", Mode: SNIModeMITM},
			},
		},
		{
			// Patterns rank individually, not per rule, matching
			// EvaluateRequest.
			name:   "patterns of one rule are split by rank",
			policy: policy(httpsRule("*", "api.google.com"), httpsRule("*.google.com")),
			port:   443,
			want:   mitm("api.google.com", "*.google.com", "*"),
		},
		{
			name:   "ties keep policy order",
			policy: policy(httpsRule("b.example.com", "a.example.com"), passthroughRule(ports(443), "c.example.com")),
			port:   443,
			want: []SNIRule{
				{Pattern: "b.example.com", Mode: SNIModeMITM},
				{Pattern: "a.example.com", Mode: SNIModeMITM},
				{Pattern: "c.example.com", Mode: SNIModePassthrough},
			},
		},
		{name: "invalid patterns dropped", policy: policy(httpsRule("good.example.com", "not a hostname")), port: 443, want: mitm("good.example.com")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			compiled, _ := Compile(tc.policy)
			if got := compiled.SNIRules(tc.port); !slices.Equal(got, tc.want) {
				t.Errorf("SNIRules(%d) = %v, want %v", tc.port, got, tc.want)
			}
		})
	}
}

func TestValidateDNSEgressPolicy(t *testing.T) {
	tests := []struct {
		mode    string
		wantErr bool
	}{
		{mode: DNSEgressPolicyEnforceInAtunnel, wantErr: false},
		{mode: "", wantErr: true},
		{mode: "unknown", wantErr: true},
	}
	for _, tc := range tests {
		err := ValidateDNSEgressPolicy(tc.mode)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateDNSEgressPolicy(%q) error = %v, wantErr = %v", tc.mode, err, tc.wantErr)
		}
	}
}

func scopedHttpsRule(host string, prefixes ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{host}, PathPrefixes: prefixes}}
}

func atPath(host, path string) Destination {
	return Destination{Hostname: host, Path: path, HasPath: true}
}

func TestEvaluateRequestPathPrefixes(t *testing.T) {
	// A scoped rule, a catch-all, and a longer prefix, in that policy order.
	zs := scopedHttpsRule("github.com", "/zach-source/")
	all := httpsRule("github.com")
	nested := scopedHttpsRule("github.com", "/zach-source/private/", "/other/")
	tests := []struct {
		name   string
		policy *ateapi.EgressPolicy
		dest   Destination
		want   int // deciding rule index, -1 for a deny
	}{
		{"prefix beats catch-all", policy(all, zs), atPath("github.com", "/zach-source/claude-factory.git/info/refs?service=git-receive-pack"), 1},
		{"catch-all serves other paths", policy(all, zs), atPath("github.com", "/stigenai/substrate.git/info/refs"), 0},
		{"policy order does not matter", policy(zs, all), atPath("github.com", "/stigenai/x"), 1},
		{"longest prefix wins", policy(zs, nested, all), atPath("github.com", "/zach-source/private/repo.git"), 1},
		{"shorter prefix when the longer does not match", policy(nested, zs, all), atPath("github.com", "/zach-source/public.git"), 1},
		{"second prefix of a rule", policy(zs, nested), atPath("github.com", "/other/x"), 1},
		{"no match among scoped rules denies", policy(zs, nested), atPath("github.com", "/stigenai/x"), -1},
		{"query is not part of the path", policy(all, zs), atPath("github.com", "/stigenai/x?next=/zach-source/"), 0},
		{"prefix is matched as a prefix, not a segment", policy(all, zs), atPath("github.com", "/zach-source-evil/x"), 0},
		{"prefix is not an owner name prefix", policy(all, zs), atPath("github.com", "/zach-sourcery/x"), 0},
		{"a semicolon after dot-dot is denied", policy(all, zs), atPath("github.com", "/zach-source/..;/x"), -1},
		{"an escaped space stays in the scoped rule", policy(all, zs), atPath("github.com", "/zach-source/a%20b"), 1},
		{"a doubled leading slash is another path", policy(all, zs), atPath("github.com", "//zach-source/x"), 0},
		{"git smart HTTP POST takes the scoped rule", policy(all, scopedHttpsRule("github.com", "/o/")), atPath("github.com", "/o/r.git/git-upload-pack"), 1},
		{"empty path matches no prefix", policy(all, zs), atPath("github.com", ""), 0},
		{"empty path under only scoped rules denies", policy(zs), atPath("github.com", ""), -1},
		{"prefixes are case sensitive", policy(all, zs), atPath("github.com", "/Zach-Source/x"), 0},
		{"unknown path ignores prefixes", policy(zs), host("github.com"), 0},
		{"unknown path takes the first of equal ranks", policy(all, zs), host("github.com"), 0},
		{"exact host still beats wildcard with a longer prefix", policy(scopedHttpsRule("*.com", "/zach-source/"), all), atPath("github.com", "/zach-source/x"), 1},
		{"named port beats a longer prefix on all ports", policy(&ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{"github.com"}, Ports: allPorts(), PathPrefixes: []string{"/zach-source/"}}}, httpsRuleOnPorts(ports(443), "github.com")), atPath("github.com", "/zach-source/x"), 1},
		{"wrong port does not match", policy(zs), Destination{Hostname: "github.com", Port: 8443, Path: "/zach-source/x", HasPath: true}, -1},
		{"other host is untouched", policy(zs, all), atPath("example.com", "/zach-source/x"), -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mustCompile(t, tc.policy).EvaluateRequest(tc.dest, true)
			if got.RuleIndex != tc.want || got.Allowed != (tc.want >= 0) {
				t.Errorf("EvaluateRequest(%+v) = %+v, want rule %d", tc.dest, got, tc.want)
			}
		})
	}
}

// A path a server could read differently is denied when a prefixed rule could
// decide it, so that "/stigenai/../zach-source/" cannot take the catch-all's
// credential.
func TestEvaluateRequestUnsafePaths(t *testing.T) {
	zs := scopedHttpsRule("github.com", "/zach-source/")
	all := httpsRule("github.com")
	paths := []string{
		"/stigenai/../zach-source/x",
		"/zach-source/../stigenai/x",
		"/stigenai/..",
		"/stigenai/./x",
		"/stigenai/%2e%2e/zach-source/x",
		"/stigenai/%2E./zach-source/x",
		"/stigenai/.%2e/zach-source/x",
		"/stigenai%2f..%2fzach-source/x",
		"/stigenai%2Fx",
		"/stigenai%5cx",
		`/stigenai\..\zach-source/x`,
		"/zach-source/..;/stigenai/x", "/stigenai/..;/zach-source/x", "/stigenai/..;x/y", "/zach-source;x/y", "/stigenai/x;jsessionid=1",
		"/zach-source/%252e%252e/stigenai/x", "/stigenai/%252E%252E/zach-source/x", "/stigenai/%25/x", "/stigenai/%2525/x",
		"/%7Ach-source/x", "/zach-%73ource/x", "/stigenai/a%2eb", "/stigenai/%7e", "/stigenai/%3b/x",
		"/stigenai/%", "/stigenai/%4", "/stigenai/%zz/x", "/stigenai/%c0%ae%c0%ae/zach-source/x",
		"/zach-source/%EF%BC%8E%EF%BC%8E/x", "/stigenai/%EF%BC%8E%EF%BC%8E/zach-source/x", "/stigenai/%EF%BC%8F/x",
		"/%EF%BD%9Aach-source/x", "/stigenai/%E2%80%A5/x", "/stigenai/e%CC%81",
		"/a%00b", "/stigenai/%00/x", "/stigenai/%0a/x", "/stigenai/%0D%0A", "/stigenai/%1f", "/stigenai/%7f", "/stigenai/%C2%85",
		"/stigenai/．．/x", "/stigenai/a\x00b",
		"/zach-source/.%E2%80%8B./x", "/zach-source/.%C2%AD./x", "/zach-source/.%EF%BB%BF./x", "/zach-source/.%E2%80%AE./x",
		"/zach-source/%E2%80%8B../x", "/stigenai/.%E2%80%8B./zach-source/x", "/stigenai/a%E2%80%8Bb", "/zach-source/.\u200b./x",
		"/zach-source/.%CD%8F./x", "/zach-source/.%EF%B8%8F./x",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			if got := mustCompile(t, policy(all, zs)).EvaluateRequest(atPath("github.com", path), true); got.Allowed {
				t.Errorf("EvaluateRequest(%q) = %+v, want a deny", path, got)
			}
		})
	}
	safe := []string{"/stigenai/x..y", "/stigenai/..x/y", "/stigenai/a.b/c", "/stigenai/x?p=../..", "/stigenai/x?p=%2f",
		"/stigenai/a%20b", "/stigenai/user%40example.com", "/stigenai/a%2Cb", "/stigenai/x%3Fy", "/stigenai/%E2%82%AC", "/stigenai/x?p=%252e%252e;..",
		"/stigenai/caf%C3%A9", "/stigenai/%E6%97%A5%E6%9C%AC", "/stigenai/x?p=%00%EF%BC%8E",
		"/stigenai/%F0%9F%9A%80", "/stigenai/x?p=.%E2%80%8B."}
	for _, path := range safe {
		t.Run("safe "+path, func(t *testing.T) {
			if got := mustCompile(t, policy(all, zs)).EvaluateRequest(atPath("github.com", path), true); !got.Allowed || got.RuleIndex != 0 {
				t.Errorf("EvaluateRequest(%q) = %+v, want the catch-all", path, got)
			}
		})
	}
	t.Run("without a prefixed rule the path is not inspected", func(t *testing.T) {
		if got := mustCompile(t, policy(all)).EvaluateRequest(atPath("github.com", "/a/../b"), true); !got.Allowed {
			t.Errorf("EvaluateRequest = %+v, want an allow", got)
		}
	})
	t.Run("a prefixed rule for another host does not inspect the path", func(t *testing.T) {
		p := policy(all, scopedHttpsRule("example.com", "/x/"))
		if got := mustCompile(t, p).EvaluateRequest(atPath("github.com", "/a/../b"), true); !got.Allowed {
			t.Errorf("EvaluateRequest = %+v, want an allow", got)
		}
	})
	t.Run("the connection decision does not look at paths", func(t *testing.T) {
		if got := mustCompile(t, policy(zs)).EvaluateRequest(host("github.com"), true); !got.Allowed {
			t.Errorf("EvaluateRequest = %+v, want an allow", got)
		}
	})
}

func TestCompileDropsBadPathPrefixWithoutWidening(t *testing.T) {
	for _, prefix := range []string{"no-slash", "/zach", "/zach-source", ""} {
		t.Run(prefix, func(t *testing.T) {
			compiled, errs := Compile(policy(scopedHttpsRule("github.com", prefix)))
			if len(errs) != 1 {
				t.Fatalf("Compile errors = %v, want 1", errs)
			}
			for _, path := range []string{"/anything", "/zach/x", "/zachary/x", "/zach-source/x"} {
				if got := compiled.EvaluateRequest(atPath("github.com", path), true); got.Allowed {
					t.Errorf("EvaluateRequest(%q) = %+v, want a deny: the rule must not widen to all paths", path, got)
				}
			}
		})
	}
}

func exactHttpsRule(host string, paths ...string) *ateapi.EgressRule {
	return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{host}, Paths: paths}}
}

func TestCheckExactPath(t *testing.T) {
	for _, path := range []string{
		"", "a", "backend-api/x", "/a?x=1", "/a#x", "/a/../b", "/a/./b", "/a/..",
		"/a/%2e%2e/b", "/a/%2E./b", "/a%2fb", "/a%2Fb", "/a%5cb", `/a\b`,
		"/a;b", "/a/..;/b", "/a/%252e%252e/b", "/a%25b", "/a%41", "/a/%", "/a/%zz", "/a/%c0%ae",
		"/a/%EF%BC%8E%EF%BC%8E/b", "/a%00b", "/a%0a", "/a%7f", "/a/%C2%85", "/a/．",
		"/a/.%E2%80%8B./b", "/a/.%C2%AD./b", "/a/.%EF%BB%BF./b", "/a/.%E2%80%AE./b", "/a/.%CD%8F./b", "/a/.%EF%B8%8F./b",
	} {
		t.Run("reject "+path, func(t *testing.T) {
			err := CheckExactPath(path)
			if err == nil || !strings.Contains(err.Error(), "format character or default-ignorable character") {
				t.Errorf("CheckExactPath(%q) = %v, want an error that names the denied characters", path, err)
			}
		})
	}
	for _, path := range []string{
		"/", "/backend-api/wham/accounts/check", "/backend-api/codex/responses",
		"/backend-api/codex/models", "/a/", "/a..b", "//a", "/a%20b", "/a%40b", "/caf%C3%A9",
	} {
		t.Run("accept "+path, func(t *testing.T) {
			if err := CheckExactPath(path); err != nil {
				t.Errorf("CheckExactPath(%q) = %v, want nil", path, err)
			}
		})
	}
}

func TestEvaluateRequestExactPaths(t *testing.T) {
	const check = "/backend-api/wham/accounts/check"
	e := exactHttpsRule("chatgpt.com", check)
	all := httpsRule("chatgpt.com")
	codex := exactHttpsRule("chatgpt.com", check, "/backend-api/codex/responses", "/backend-api/codex/models")
	mixed := &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{"chatgpt.com"}, Paths: []string{"/x"}, PathPrefixes: []string{"/y/"}}}
	prefixAndExact := policy(scopedHttpsRule("chatgpt.com", "/backend-api/"), exactHttpsRule("chatgpt.com", "/backend-api/codex/models"))
	equal := policy(scopedHttpsRule("chatgpt.com", "/a/"), exactHttpsRule("chatgpt.com", "/a/"))
	tests := []struct {
		name   string
		policy *ateapi.EgressPolicy
		dest   Destination
		want   int // deciding rule index, -1 for a deny
	}{
		{"exact path", policy(e), atPath("chatgpt.com", check), 0},
		{"query is not part of the path", policy(e), atPath("chatgpt.com", check+"?x=1"), 0},
		{"trailing slash", policy(e), atPath("chatgpt.com", check+"/"), -1},
		{"longer name", policy(e), atPath("chatgpt.com", check+"x"), -1},
		{"shorter path", policy(e), atPath("chatgpt.com", "/backend-api/wham/accounts"), -1},
		{"case sensitive", policy(e), atPath("chatgpt.com", "/Backend-api/wham/accounts/check"), -1},
		{"doubled leading slash", policy(e), atPath("chatgpt.com", "/"+check), -1},
		{"empty path", policy(e), atPath("chatgpt.com", ""), -1},
		{"catch-all first", policy(all, e), atPath("chatgpt.com", check), 1},
		{"catch-all first serves others", policy(all, e), atPath("chatgpt.com", "/other"), 0},
		{"exact first", policy(e, all), atPath("chatgpt.com", check), 0},
		{"exact first, catch-all serves others", policy(e, all), atPath("chatgpt.com", "/other"), 1},
		{"exact beats longest prefix", prefixAndExact, atPath("chatgpt.com", "/backend-api/codex/models"), 1},
		{"prefix serves other paths", prefixAndExact, atPath("chatgpt.com", "/backend-api/codex/other"), 0},
		{"exact beats equal prefix", equal, atPath("chatgpt.com", "/a/"), 1},
		{"equal prefix serves below", equal, atPath("chatgpt.com", "/a/b"), 0},
		{"mixed rule exact", policy(mixed), atPath("chatgpt.com", "/x"), 0},
		{"mixed rule prefix", policy(mixed), atPath("chatgpt.com", "/y/z"), 0},
		{"mixed rule below exact", policy(mixed), atPath("chatgpt.com", "/x/z"), -1},
		{"mixed rule other", policy(mixed), atPath("chatgpt.com", "/z"), -1},
		{"name ranks before path", policy(exactHttpsRule("*.com", check), all), atPath("chatgpt.com", check), 1},
		{"dot-dot with catch-all", policy(all, e), atPath("chatgpt.com", "/backend-api/wham/accounts/../check"), -1},
		{"dot with catch-all", policy(all, e), atPath("chatgpt.com", "/backend-api/wham/accounts/./check"), -1},
		{"encoded slash with catch-all", policy(all, e), atPath("chatgpt.com", "/backend-api%2fwham/accounts/check"), -1},
		{"connection decision", policy(e), host("chatgpt.com"), 0},
		{"codex models with query", policy(codex), atPath("chatgpt.com", "/backend-api/codex/models?client_version=1"), 0},
		{"codex responses subpath", policy(codex), atPath("chatgpt.com", "/backend-api/codex/responses/compact"), -1},
		{"codex other path", policy(codex), atPath("chatgpt.com", "/backend-api/other"), -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mustCompile(t, tc.policy).EvaluateRequest(tc.dest, true)
			if got.RuleIndex != tc.want || got.Allowed != (tc.want >= 0) {
				t.Errorf("EvaluateRequest(%+v) = %+v, want rule %d", tc.dest, got, tc.want)
			}
		})
	}
}

func TestCompileDropsBadPathWithoutWidening(t *testing.T) {
	for _, path := range []string{"", "no-slash", "/a?x", "/a#x", "/a/../b", "/a%2fb"} {
		t.Run(path, func(t *testing.T) {
			compiled, errs := Compile(policy(exactHttpsRule("github.com", path)))
			if len(errs) != 1 {
				t.Fatalf("Compile errors = %v, want 1", errs)
			}
			for _, p := range []string{"/anything", "/a", "/", "/a/../b"} {
				if got := compiled.EvaluateRequest(atPath("github.com", p), true); got.Allowed {
					t.Errorf("EvaluateRequest(%q) = %+v, want a deny: the rule must not widen to all paths", p, got)
				}
			}
		})
	}
}

func TestSNIRulesIncludeExactPathRules(t *testing.T) {
	compiled := mustCompile(t, policy(exactHttpsRule("chatgpt.com", "/a")))
	want := []SNIRule{{Pattern: "chatgpt.com", Mode: SNIModeMITM}}
	if got := compiled.SNIRules(443); !slices.Equal(got, want) {
		t.Errorf("SNIRules(443) = %v, want %v", got, want)
	}
}

func TestSNIRulesIncludePathScopedRules(t *testing.T) {
	compiled := mustCompile(t, policy(scopedHttpsRule("github.com", "/zach-source/")))
	want := []SNIRule{{Pattern: "github.com", Mode: SNIModeMITM}}
	if got := compiled.SNIRules(443); !slices.Equal(got, want) {
		t.Errorf("SNIRules(443) = %v, want %v", got, want)
	}
}
