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
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestParseDocument(t *testing.T) {
	const valid = `{"schema_version":"substrate.inbound-identity/v1","profile":"inbound-identity-v1","issuer":"https://example.test","audience":"urn:ate:actor-inbound:a/b","atespace":"a","actor_name":"b","actor_uid":"uid","activation_id":"activation","allowed_callers":["spiffe://example.test/frontend"],"valid_until":1760401800,"jwks":{"keys":[]}}`
	for _, row := range []struct {
		name      string
		raw       string
		wantError bool
	}{
		{"valid", valid, false},
		{"oversize", valid + strings.Repeat(" ", 64<<10), true},
		{"trailing", valid + "{}", true},
		{"unknown field", strings.TrimSuffix(valid, "}") + `,"unknown":true}`, true},
		{"missing field", strings.Replace(valid, `"actor_uid":"uid",`, "", 1), true},
		{"empty issuer", strings.Replace(valid, `"issuer":"https://example.test"`, `"issuer":""`, 1), true},
		{"empty audience", strings.Replace(valid, `"audience":"urn:ate:actor-inbound:a/b"`, `"audience":""`, 1), true},
		{"empty atespace", strings.Replace(valid, `"atespace":"a"`, `"atespace":""`, 1), true},
		{"empty actor name", strings.Replace(valid, `"actor_name":"b"`, `"actor_name":""`, 1), true},
		{"empty activation ID", strings.Replace(valid, `"activation_id":"activation"`, `"activation_id":""`, 1), true},
		{"no allowed callers", strings.Replace(valid, `["spiffe://example.test/frontend"]`, `[]`, 1), true},
		{"empty allowed caller", strings.Replace(valid, `["spiffe://example.test/frontend"]`, `[""]`, 1), true},
		{"zero expiry", strings.Replace(valid, `"valid_until":1760401800`, `"valid_until":0`, 1), true},
		{"unknown version", strings.Replace(valid, "/v1", "/v2", 1), true},
		{"unknown profile", strings.Replace(valid, "identity-v1", "identity-v2", 1), true},
		{"null keys", strings.Replace(valid, `{"keys":[]}`, "null", 1), true},
		{"array key set", strings.Replace(valid, `{"keys":[]}`, "[]", 1), true},
		{"missing key set", strings.Replace(valid, `,"jwks":{"keys":[]}`, "", 1), true},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, err := ParseDocument([]byte(row.raw))
			if (err != nil) != row.wantError {
				t.Fatalf("ParseDocument error = %v, want error %v", err, row.wantError)
			}
		})
	}
}

// A reader can return a whole document and an error. ReadDocument must refuse it.
func TestReadDocumentReadError(t *testing.T) {
	const valid = `{"schema_version":"substrate.inbound-identity/v1","profile":"inbound-identity-v1","issuer":"https://example.test","audience":"urn:ate:actor-inbound:a/b","atespace":"a","actor_name":"b","actor_uid":"uid","activation_id":"activation","allowed_callers":["spiffe://example.test/frontend"],"valid_until":1760401800,"jwks":{"keys":[]}}`
	reader := io.MultiReader(strings.NewReader(valid), iotest.ErrReader(errors.New("synthetic read error")))
	doc, err := ReadDocument(reader)
	if !errors.Is(err, ErrReadDocument) || doc != nil {
		t.Fatalf("ReadDocument() = (%v, %v), want nil and ErrReadDocument", doc, err)
	}
}

func TestReadDocumentLimitsRead(t *testing.T) {
	raw := strings.NewReader(strings.Repeat(" ", 2*MaxDocumentSize))
	if _, err := ReadDocument(raw); err == nil {
		t.Fatal("ReadDocument accepted an oversized input")
	}
	if want := MaxDocumentSize - 1; raw.Len() != want {
		t.Errorf("unread bytes = %d, want %d", raw.Len(), want)
	}
}
