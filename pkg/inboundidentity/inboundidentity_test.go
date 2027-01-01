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
	"crypto"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.ate.dev/substrate/internal/actoridjwt"
	document "go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/localjwtauthority"
)

func TestVerify(t *testing.T) {
	now := time.Unix(1760401800, 0)
	key, err := localjwtauthority.GenerateAuthority("RS256", "test")
	if err != nil {
		t.Fatal(err)
	}
	pool := localjwtauthority.ConcretePool{Authorities: []*localjwtauthority.Authority{key}, ActiveForSigning: key.ID}
	keys, err := pool.VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := localjwtauthority.JWKS(keys)
	if err != nil {
		t.Fatal(err)
	}
	const caller = "spiffe://example.test/frontend"
	for _, row := range []struct {
		name   string
		change func(*document.Document, *actoridjwt.Claims, *time.Time)
	}{
		{"valid", nil},
		{"oversize", func(_ *document.Document, c *actoridjwt.Claims, _ *time.Time) {
			c.JTI = strings.Repeat("x", 8<<10)
		}},
		{"actor name", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.ActorName = "other" }},
		{"atespace", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.Atespace = "other" }},
		{"uid", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.ActorUID = "other" }},
		{"activation", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.ActivationID = "other" }},
		{"caller", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) {
			d.AllowedCallers = []string{"spiffe://example.test/other"}
		}},
		{"issuer", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.Issuer = "https://other.test" }},
		{"audience", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) { d.Audience = "other" }},
		{"removed key", func(d *document.Document, _ *actoridjwt.Claims, _ *time.Time) {
			d.JWKS = json.RawMessage(`{"keys":[]}`)
		}},
		{"expired document", func(d *document.Document, _ *actoridjwt.Claims, n *time.Time) { d.ValidUntil = n.Unix() }},
		{"at expiration", func(_ *document.Document, c *actoridjwt.Claims, n *time.Time) { *n = c.Expiration }},
		{"after expiration", func(_ *document.Document, c *actoridjwt.Claims, n *time.Time) { *n = c.Expiration.Add(time.Second) }},
		{"future issue", func(_ *document.Document, c *actoridjwt.Claims, n *time.Time) {
			c.IssuedAt = n.Add(31 * time.Second)
			c.Expiration = c.IssuedAt.Add(time.Minute)
		}},
		{"future not before", func(_ *document.Document, c *actoridjwt.Claims, n *time.Time) {
			c.IssuedAt = *n
			c.NotBefore = n.Add(31 * time.Second)
			c.Expiration = n.Add(time.Minute)
		}},
		{"expiration before issue", func(_ *document.Document, c *actoridjwt.Claims, n *time.Time) {
			c.IssuedAt = n.Add(20 * time.Second)
			c.Expiration = n.Add(10 * time.Second)
		}},
		{"long lifetime", func(_ *document.Document, c *actoridjwt.Claims, _ *time.Time) {
			c.IssuedAt = c.Expiration.Add(-301 * time.Second)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			doc := document.Document{SchemaVersion: document.SchemaVersion, Profile: document.Profile, Issuer: "https://example.test", Audience: document.Audience("a", "b"), Atespace: "a", ActorName: "b", ActorUID: "uid", ActivationID: "activation", AllowedCallers: []string{caller}, ValidUntil: now.Add(600 * time.Second).Unix(), JWKS: jwks}
			claims := actoridjwt.Claims{Kind: actoridjwt.KindInboundCaller, Issuer: doc.Issuer, Subject: caller, Audiences: []string{doc.Audience}, IssuedAt: now.Add(-299 * time.Second), NotBefore: now.Add(-299 * time.Second), Expiration: now.Add(time.Second), JTI: "test", Substrate: actoridjwt.SubstrateClaims{Atespace: "a", ActorName: "b", ActorUID: "uid", ActivationID: "activation", Caller: caller}}
			verifyTime := now
			if row.change != nil {
				row.change(&doc, &claims, &verifyTime)
			}
			token, err := pool.SignJWT(&claims)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "inbound.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := Verify(t.Context(), path, token, verifyTime)
			if row.change == nil {
				if err != nil || got.SPIFFEID != caller || got.ActivationID != "activation" || got.JTI != "test" || !got.Expiration.Equal(claims.Expiration) {
					t.Fatalf("Verify = %+v, %v", got, err)
				}
			} else if err == nil || got != nil || strings.Contains(err.Error(), token) {
				t.Fatal("expected refusal without token disclosure")
			}
		})
	}
}

func TestVerifyBadDocument(t *testing.T) {
	const valid = `{"schema_version":"substrate.inbound-identity/v1","profile":"inbound-identity-v1","issuer":"https://example.test","audience":"urn:ate:actor-inbound:a/b","atespace":"a","actor_name":"b","actor_uid":"uid","activation_id":"activation","allowed_callers":["spiffe://example.test/frontend"],"valid_until":1760401800,"jwks":{"keys":1}}`
	for _, row := range []struct {
		name, raw, want string
	}{
		{"absent", "", "cannot open inbound identity document"},
		{"not a document", "{}", "unsupported inbound identity schema or profile"},
		{"bad key set", valid, "invalid inbound identity key set"},
	} {
		t.Run(row.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "inbound.json")
			if row.raw != "" {
				if err := os.WriteFile(path, []byte(row.raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Verify(t.Context(), path, "token", time.Unix(1760401000, 0))
			if got != nil || err == nil || err.Error() != row.want {
				t.Fatalf("Verify = %+v, %v, want error %q", got, err, row.want)
			}
		})
	}
}

func TestVerifyTokenKind(t *testing.T) {
	now := time.Unix(1760401800, 0)
	key, err := localjwtauthority.GenerateAuthority("RS256", "test")
	if err != nil {
		t.Fatal(err)
	}
	pool := localjwtauthority.ConcretePool{Authorities: []*localjwtauthority.Authority{key}, ActiveForSigning: key.ID}
	keys, err := pool.VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := localjwtauthority.JWKS(keys)
	if err != nil {
		t.Fatal(err)
	}
	const caller = "spiffe://example.test/frontend"
	doc := document.Document{SchemaVersion: document.SchemaVersion, Profile: document.Profile, Issuer: "https://example.test", Audience: document.Audience("a", "b"), Atespace: "a", ActorName: "b", ActorUID: "uid", ActivationID: "activation", AllowedCallers: []string{caller}, ValidUntil: now.Add(time.Minute).Unix(), JWKS: jwks}
	claims := actoridjwt.Claims{Kind: actoridjwt.KindInboundCaller, Issuer: doc.Issuer, Subject: caller, Audiences: []string{doc.Audience}, IssuedAt: now, NotBefore: now, Expiration: now.Add(time.Minute), JTI: "test", Substrate: actoridjwt.SubstrateClaims{Atespace: "a", ActorName: "b", ActorUID: "uid", ActivationID: "activation", Caller: caller}}
	wire, err := actoridjwt.ClaimsToWire(&claims)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "inbound.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name                                                  string
		actor, worker, inbound, badSignature, missingDocument bool
	}{
		{name: "valid", inbound: true},
		{name: "actor", actor: true},
		{name: "worker", worker: true},
		{name: "no Substrate claim"},
		{name: "mixed", actor: true, inbound: true},
		{name: "bad signature", inbound: true, badSignature: true},
		{name: "missing document", inbound: true, missingDocument: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			payload := *wire
			if row.actor {
				payload.Actor = wire.InboundCaller
			}
			if row.worker {
				payload.WorkerForActor = wire.InboundCaller
			}
			if !row.inbound {
				payload.InboundCaller = nil
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			encode := base64.RawURLEncoding.EncodeToString
			input := encode([]byte(`{"typ":"JWT","alg":"RS256","kid":"test"}`)) + "." + encode(raw)
			digest := sha256.Sum256([]byte(input))
			signature, err := key.SigningKey.Sign(nil, digest[:], crypto.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			if row.badSignature {
				signature[0] ^= 1
			}
			token := input + "." + encode(signature)
			documentPath := path
			if row.missingDocument {
				documentPath += ".absent"
			}
			got, err := Verify(t.Context(), documentPath, token, now)
			if row.name == "valid" {
				if err != nil || got.SPIFFEID != caller {
					t.Fatalf("Verify = %+v, %v", got, err)
				}
			} else if err == nil || got != nil || strings.Contains(err.Error(), token) {
				t.Fatal("expected refusal without token disclosure")
			}
		})
	}
}
