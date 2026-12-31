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

// Package egresspolicy evaluates an Actor's EgressPolicy against a
// destination. ateapi validates patterns with the same parser the gateway
// matches with, so the two cannot drift.
//
// Requests are decided here; TLS connections are decided by the dataplane
// against SNIRules.
//
// The package is pure: no I/O, no logging.
package egresspolicy

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"k8s.io/apimachinery/pkg/api/validate/content"

	"go.ate.dev/substrate/api/ateapi/v1"
)

// Destination is what a request is going to, as far as the leg evaluating it
// can tell: the Hostname it named, or the IP when it named a literal, and the
// port the actor dialed.
type Destination struct {
	// Hostname is the normalized DNS name: lowercase ASCII, no trailing dot.
	// Empty when the destination was not named by a hostname.
	Hostname string
	// IP is the address named instead of a hostname, when it was. Only the
	// "*" pattern matches it.
	IP netip.Addr
	// Port is the port the actor dialed, when the leg knows it. Zero when it
	// does not, in which case a rule's ports are not enforced. A port in a
	// request's authority is not this.
	Port uint16
	// Path is the request path, with any query, when HasPath. Only https rules
	// with paths or path prefixes look at it.
	Path string
	// HasPath reports that Path is known. It is false for a decision made
	// before any request exists, such as the one on a TLS connection's SNI,
	// where a rule with paths or path prefixes matches whatever they are.
	HasPath bool
}

// Decision is the outcome of evaluating a policy against a Destination.
type Decision struct {
	// Allowed reports whether some rule authorized the destination.
	Allowed bool
	// RuleIndex is the index of the deciding rule in the policy, or -1 when
	// nothing matched.
	RuleIndex int
	// Effects are the effects of the deciding rule, when it declares any.
	// Nil otherwise.
	Effects *ateapi.HttpRuleEffects
	// TLSEffects are the deciding https rule's upstream TLS settings, when it
	// declares any. Nil otherwise.
	TLSEffects *ateapi.HttpsUpstreamTlsEffects
}

// Policy is an EgressPolicy with its patterns and ports parsed once, ready to
// be evaluated many times.
type Policy struct {
	rules []compiledRule
}

type protocol int

const (
	protocolHTTP protocol = iota + 1
	protocolHTTPS
	protocolTLSPassthrough
)

type compiledRule struct {
	protocol protocol
	patterns []HostnamePattern
	// ports the rule names; anyPort when it names all of them.
	ports   []uint16
	anyPort bool
	// pathScoped is set when the rule names paths or path prefixes, even if
	// none survived Compile, so a dropped entry can never widen the rule to
	// all paths.
	pathScoped   bool
	paths        []string
	pathPrefixes []string
	effects      *ateapi.HttpRuleEffects
	tlsEffects   *ateapi.HttpsUpstreamTlsEffects
}

// Ports read for an http or https rule that names none. ateapi fills these
// in before storing a policy; the gateway repeats them so an unset field
// can only ever narrow a rule, never widen it.
const (
	defaultHTTPPort  uint16 = 80
	defaultHTTPSPort uint16 = 443
)

// Compile parses every pattern and port in policy. ateapi validates the
// same way, so nothing should fail here; an entry that does (an older
// ateapi accepted it) is dropped and reported, which fails closed because it
// only narrows an allow rule. The Policy is always usable.
func Compile(policy *ateapi.EgressPolicy) (*Policy, []error) {
	var errs []error
	compiled := &Policy{}
	for i, rule := range policy.GetRules() {
		var (
			cr          compiledRule
			member      string
			raw         []string
			ports       *ateapi.Ports
			defaultPort uint16
		)
		switch {
		case rule.GetHttp() != nil:
			cr.protocol, cr.effects = protocolHTTP, rule.GetHttp().GetEffects()
			member = "http"
			raw, ports, defaultPort = rule.GetHttp().GetHostnames(), rule.GetHttp().GetPorts(), defaultHTTPPort
		case rule.GetHttps() != nil:
			cr.protocol, cr.effects, cr.tlsEffects = protocolHTTPS, rule.GetHttps().GetEffects(), rule.GetHttps().GetTlsEffects()
			member = "https"
			raw, ports, defaultPort = rule.GetHttps().GetHostnames(), rule.GetHttps().GetPorts(), defaultHTTPSPort
			cr.pathScoped = len(rule.GetHttps().GetPathPrefixes()) > 0 || len(rule.GetHttps().GetPaths()) > 0
			for _, path := range rule.GetHttps().GetPaths() {
				if err := CheckExactPath(path); err != nil {
					errs = append(errs, fmt.Errorf("rules[%d].https.paths: %q %w", i, path, err))
					continue
				}
				cr.paths = append(cr.paths, path)
			}
			for _, prefix := range rule.GetHttps().GetPathPrefixes() {
				if !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") {
					errs = append(errs, fmt.Errorf("rules[%d].https.path_prefixes: %q does not start and end with \"/\"", i, prefix))
					continue
				}
				cr.pathPrefixes = append(cr.pathPrefixes, prefix)
			}
		case rule.GetTlsPassthrough() != nil:
			cr.protocol = protocolTLSPassthrough
			member = "tls_passthrough"
			raw, ports = rule.GetTlsPassthrough().GetHostnames(), rule.GetTlsPassthrough().GetPorts()
		default:
			compiled.rules = append(compiled.rules, cr)
			continue
		}
		for _, entry := range raw {
			pattern, err := ParseHostnamePattern(entry)
			if err != nil {
				errs = append(errs, fmt.Errorf("rules[%d].%s.hostnames: %w", i, member, err))
				continue
			}
			cr.patterns = append(cr.patterns, pattern)
		}
		switch {
		case ports == nil && defaultPort == 0:
			errs = append(errs, fmt.Errorf("rules[%d].%s.ports: required", i, member))
		case ports == nil:
			cr.ports = []uint16{defaultPort}
		case ports.GetAll() != nil:
			cr.anyPort = true
		}
		for _, n := range ports.GetNumbers() {
			if n < 1 || n > 65535 {
				errs = append(errs, fmt.Errorf("rules[%d].%s.ports.numbers: %d is not a port number", i, member, n))
				continue
			}
			cr.ports = append(cr.ports, uint16(n))
		}
		compiled.rules = append(compiled.rules, cr)
	}
	return compiled, errs
}

// RuleCount is the number of rules in the policy, dropped entries included.
// A policy with no rules can authorize nothing.
func (p *Policy) RuleCount() int { return len(p.rules) }

func (r compiledRule) matchesPort(port uint16) bool {
	return r.anyPort || slices.Contains(r.ports, port)
}

// SNIMode is how a TLS connection is handled when an SNIRule matches. Values
// must match cmd/dataplane/envoy/dynamic-modules/egress-policy.
type SNIMode string

const (
	// SNIModeMITM terminates TLS and decides each request inside.
	SNIModeMITM SNIMode = "mitm"
	// SNIModePassthrough forwards TLS without decryption.
	SNIModePassthrough SNIMode = "passthrough"
)

// AllowsExactTLSPassthrough requires a rule naming only the pinned host and
// port. Broad wildcard or multi-destination grants do not enable native TLS.
func (p *Policy) AllowsExactTLSPassthrough(dest Destination) bool {
	if dest.Hostname == "" || dest.Port == 0 || dest.IP.IsValid() {
		return false
	}
	for _, rule := range p.rules {
		if rule.protocol == protocolTLSPassthrough && !rule.anyPort &&
			len(rule.ports) == 1 && rule.ports[0] == dest.Port &&
			len(rule.patterns) == 1 && rule.patterns[0].String() == dest.Hostname {
			return true
		}
	}
	return false
}

// SNIRule is an SNI pattern and the mode applied when it matches first.
type SNIRule struct {
	Pattern string
	Mode    SNIMode
}

// SNIRules returns the https and tls_passthrough rules for a dialed port,
// sorted according to the API tie-breaking rules
func (p *Policy) SNIRules(port uint16) []SNIRule {
	type ranked struct {
		rule SNIRule
		rank matchRank
	}
	var entries []ranked
	for _, rule := range p.rules {
		if !rule.matchesPort(port) {
			continue
		}
		var mode SNIMode
		switch rule.protocol {
		case protocolHTTPS:
			mode = SNIModeMITM
		case protocolTLSPassthrough:
			mode = SNIModePassthrough
		default:
			continue
		}
		for _, pattern := range rule.patterns {
			entries = append(entries, ranked{
				rule: SNIRule{Pattern: pattern.String(), Mode: mode},
				rank: matchRank{name: pattern.rank(), port: rule.portRank()},
			})
		}
	}
	slices.SortStableFunc(entries, func(a, b ranked) int {
		switch {
		case a.rank.beats(b.rank):
			return -1
		case b.rank.beats(a.rank):
			return 1
		}
		return 0
	})
	rules := make([]SNIRule, len(entries))
	for i, e := range entries {
		rules[i] = e.rule
	}
	return rules
}

// EvaluateRequest decides one request the gateway can read, on the name or
// address in its authority and the port the actor dialed. decrypted selects
// the https rules, for a request the gateway terminated TLS for; otherwise
// the http rules apply. A tls_passthrough rule never decides a request.
//
// When dest.HasPath, an https rule with paths or path prefixes decides only a
// request whose path equals a path or starts with a prefix. An exact path wins
// over any prefix. The longest matching prefix wins over a shorter one and
// over a rule with neither. A path that a server
// could resolve to a different one is denied if any such rule matches the
// name and port; see unsafePath.
func (p *Policy) EvaluateRequest(dest Destination, decrypted bool) Decision {
	want := protocolHTTP
	if decrypted {
		want = protocolHTTPS
	}
	best, bestRank := Decision{RuleIndex: -1}, matchRank{}
	for i, rule := range p.rules {
		if rule.protocol != want || (dest.Port != 0 && !rule.matchesPort(dest.Port)) {
			continue
		}
		name, ok := rule.matchName(dest)
		if !ok {
			continue
		}
		if rule.pathScoped && dest.HasPath && unsafePath(dest.Path) {
			return Decision{RuleIndex: -1}
		}
		pathRank, ok := rule.matchPath(dest)
		if !ok {
			continue
		}
		rank := matchRank{name: name, port: rule.portRank(), path: pathRank}
		if best.RuleIndex == -1 || rank.beats(bestRank) {
			best, bestRank = Decision{Allowed: true, RuleIndex: i, Effects: rule.effects, TLSEffects: rule.tlsEffects}, rank
		}
	}
	return best
}

// matchPath reports whether the rule applies to dest's path, and the path
// rank: math.MinInt for an exact path, 0 for a rule with no paths or prefixes,
// and the negated length of the longest matching prefix otherwise. A longer
// prefix is more specific. It matches the raw path up to "?", with no
// decoding.
func (r compiledRule) matchPath(dest Destination) (int, bool) {
	if !r.pathScoped || !dest.HasPath {
		return 0, true
	}
	path, _, _ := strings.Cut(dest.Path, "?")
	if slices.Contains(r.paths, path) {
		return math.MinInt, true
	}
	best, found := 0, false
	for _, prefix := range r.pathPrefixes {
		if strings.HasPrefix(path, prefix) && len(prefix) > -best {
			best, found = -len(prefix), true
		}
	}
	return best, found
}

// unsafePath reports whether a server might resolve path to a different one
// than the raw text a prefix is matched against. Such a path is denied rather
// than normalized, since the gateway cannot know how the origin decodes it.
// Without this, "/other/../scoped/x" would match a catch-all rule and carry its
// credential to a path that the server reads as scoped. A path is safe only if:
//   - it holds no backslash and no ";" (a path parameter, as in "..;x");
//   - each "%" starts an escape of two hex digits;
//   - no escape stands for an unreserved byte (letter, digit, "-._~"), "%",
//     "/", "\" or ";", so one decode never makes a dot, a slash or a second
//     escape, and "%252e" is denied;
//   - the path decoded once is valid UTF-8 (this denies "%c0%ae");
//   - the path decoded once is NFKC-normal and holds no control, format or
//     default-ignorable character, so "%EF%BC%8E" (fullwidth "."), "%00" and
//     "%E2%80%8B" (zero-width space) fail; and
//   - no segment is "." or "..".
func unsafePath(rawPath string) bool {
	path, _, _ := strings.Cut(rawPath, "?")
	if strings.ContainsAny(path, `\;`) {
		return true
	}
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			continue
		}
		if i+2 >= len(path) {
			return true
		}
		b, err := strconv.ParseUint(path[i+1:i+3], 16, 8)
		if err != nil || isUnreserved(byte(b)) || strings.IndexByte(`%/\;`, byte(b)) >= 0 {
			return true
		}
		i += 2
	}
	if decoded, err := url.PathUnescape(path); err != nil || !utf8.ValidString(decoded) ||
		!norm.NFKC.IsNormalString(decoded) || strings.ContainsFunc(decoded, isInvisible) {
		return true
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

func isUnreserved(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '.' || b == '_' || b == '~'
}

// isInvisible reports whether r is a control or format character, or one that
// Unicode lets a server ignore. The last three tables cover
// Default_Ignorable_Code_Point.
func isInvisible(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// CheckExactPath reports why path cannot be an exact path of a rule: it must
// start with "/", hold no "?" or "#", and not be unsafe (see unsafePath).
func CheckExactPath(path string) error {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") || unsafePath(path) {
		return errors.New(`must start with "/" and contain no "?", "#", ";" or backslash, no "." or ".." segment, no malformed escape, no escape of a letter, digit, "-", ".", "_", "~", "%", "/", "\" or ";", no escape that decodes to invalid UTF-8, and no character that NFKC changes, control character, format character or default-ignorable character`)
	}
	return nil
}

// matchName reports whether any pattern matches dest, and how specific the
// best one is. A destination named by an IP literal is matched by "*" alone.
func (r compiledRule) matchName(dest Destination) (int, bool) {
	best, found := 0, false
	for _, pattern := range r.patterns {
		if !pattern.Matches(dest.Hostname) && !(pattern.any && dest.IP.IsValid()) {
			continue
		}
		if rank := pattern.rank(); !found || rank < best {
			best, found = rank, true
		}
	}
	return best, found
}

// Pattern ranks, most specific first. The API only distinguishes a pattern
// with a wildcard from one without; "*" ranks below a labeled wildcard so the
// two never tie.
const (
	rankExact = iota
	rankWildcard
	rankAny
)

// portRank is 0 for a rule that names its ports and 1 for all of them.
func (r compiledRule) portRank() int {
	if r.anyPort {
		return 1
	}
	return 0
}

// matchRank orders matches as the API describes: the name first, then the
// port, then the path, lower is more specific. Rules that tie keep policy
// order.
type matchRank struct{ name, port, path int }

func (m matchRank) beats(o matchRank) bool {
	if m.name != o.name {
		return m.name < o.name
	}
	if m.port != o.port {
		return m.port < o.port
	}
	return m.path < o.path
}

// HostnamePattern is one parsed host or SNI pattern: an exact name, a
// wildcard standing in for the whole leftmost label, or "*" for every name
// and every address.
type HostnamePattern struct {
	// name is the exact name, or the suffix after "*." for a wildcard.
	name     string
	wildcard bool
	any      bool
	// dotSuffix is "." + name, built once so Matches does not allocate per call.
	dotSuffix string
}

// ParseHostnamePattern parses a host or SNI pattern. A pattern is a lowercase
// DNS-1123 subdomain, optionally prefixed with "*." to match exactly one
// non-empty leftmost label, or "*" alone to match every name. IP literals,
// ports, URLs, trailing dots, and any other placement of "*" are rejected.
func ParseHostnamePattern(raw string) (HostnamePattern, error) {
	if raw == "*" {
		return HostnamePattern{any: true}, nil
	}
	name, wildcard := strings.CutPrefix(raw, "*.")
	if !isHostname(name) {
		return HostnamePattern{}, fmt.Errorf("%q is not a valid hostname pattern", raw)
	}
	pattern := HostnamePattern{name: name, wildcard: wildcard}
	if wildcard {
		pattern.dotSuffix = "." + name
	}
	return pattern, nil
}

// String returns the pattern in the form it was written.
func (p HostnamePattern) String() string {
	switch {
	case p.any:
		return "*"
	case p.wildcard:
		return "*." + p.name
	}
	return p.name
}

// Matches reports whether hostname, already normalized as by
// NormalizeAuthority, matches the pattern. "*.example.com" matches
// "api.example.com" but neither "example.com" nor "a.b.example.com"; "*"
// matches every name.
func (p HostnamePattern) Matches(hostname string) bool {
	switch {
	case hostname == "":
		return false
	case p.any:
		return true
	case !p.wildcard:
		return hostname == p.name
	}
	label, found := strings.CutSuffix(hostname, p.dotSuffix)
	return found && label != "" && !strings.Contains(label, ".")
}

func (p HostnamePattern) rank() int {
	switch {
	case p.any:
		return rankAny
	case p.wildcard:
		return rankWildcard
	}
	return rankExact
}

// NormalizeAuthority turns an :authority or Host value into a Destination:
// port split off, IP literal to IP, DNS name lowercased with one trailing dot
// removed and checked as a DNS-1123 subdomain. Anything else is an error, and
// the caller should deny.
func NormalizeAuthority(authority string) (Destination, error) {
	if authority == "" {
		return Destination{}, errors.New("authority is empty")
	}
	host := authority
	var port uint16
	if h, p, err := net.SplitHostPort(authority); err == nil {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return Destination{}, fmt.Errorf("authority %q has an invalid port", authority)
		}
		host, port = h, uint16(n)
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return Destination{}, fmt.Errorf("authority %q has an IPv6 zone", authority)
		}
		return Destination{IP: addr.Unmap(), Port: port}, nil
	}

	name, ok := NormalizeHostname(host)
	if !ok {
		return Destination{}, fmt.Errorf("authority %q is neither a DNS hostname nor an IP literal", authority)
	}
	return Destination{Hostname: name, Port: port}, nil
}

// NormalizeHostname turns raw into the canonical form HostnamePattern.Matches
// expects: ASCII lowercased, one trailing dot removed, and checked as a
// DNS-1123 subdomain whose last label is not all digits.
func NormalizeHostname(raw string) (string, bool) {
	name := lowerASCII(strings.TrimSuffix(raw, "."))
	if !isHostname(name) {
		return "", false
	}
	return name, true
}

// TokenURLDestination is the hostname and port a token exchange's token_url
// names, the port defaulting to 443. The URL must be https with a DNS
// hostname and no userinfo, query, or fragment.
func TokenURLDestination(raw string) (Destination, bool) {
	u, err := url.Parse(raw)
	// ForceQuery and the '#' check catch an empty query or fragment, which
	// url.Parse otherwise drops.
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.ContainsRune(raw, '#') {
		return Destination{}, false
	}
	name, ok := NormalizeHostname(u.Hostname())
	if !ok {
		return Destination{}, false
	}
	port := defaultHTTPSPort
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return Destination{}, false
		}
		port = uint16(n)
	}
	return Destination{Hostname: name, Port: port}, true
}

// isHostname reports whether name is a lowercase DNS-1123 subdomain whose last
// label is not all digits. RFC 1123 section 2.1 requires that, and it is what
// keeps a dotted-decimal address from passing as a name, including spellings
// like "01.2.3.4" that netip rejects but resolvers accept. IPv6 literals fail
// the subdomain check on their own.
func isHostname(name string) bool {
	if len(content.IsDNS1123Subdomain(name)) != 0 {
		return false
	}
	return !allDigits(name[strings.LastIndexByte(name, '.')+1:])
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// lowerASCII folds A-Z only. strings.ToLower would also fold non-ASCII onto
// ASCII letters (U+212A KELVIN SIGN onto "k") and let a non-ASCII spelling
// match a pattern for a different name.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// DNSEgressPolicyEnforceInAtunnel is the --dns-egress-policy mode that
// enforces an Actor's EgressPolicy on DNS queries in the worker DNS relay.
const DNSEgressPolicyEnforceInAtunnel = "enforce-in-atunnel"

// ValidateDNSEgressPolicy checks the --dns-egress-policy flag value.
func ValidateDNSEgressPolicy(mode string) error {
	switch mode {
	case "":
		return errors.New("--dns-egress-policy is required")
	case DNSEgressPolicyEnforceInAtunnel:
		return nil
	default:
		return fmt.Errorf("unsupported --dns-egress-policy %q (must be %q)", mode, DNSEgressPolicyEnforceInAtunnel)
	}
}
