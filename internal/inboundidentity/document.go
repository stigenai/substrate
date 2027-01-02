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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
)

const SchemaVersion = "substrate.inbound-identity/v1"
const MaxDocumentSize = 64 << 10

type Document struct {
	SchemaVersion  string          `json:"schema_version"`
	Profile        string          `json:"profile"`
	Issuer         string          `json:"issuer"`
	Audience       string          `json:"audience"`
	Atespace       string          `json:"atespace"`
	ActorName      string          `json:"actor_name"`
	ActorUID       string          `json:"actor_uid"`
	ActivationID   string          `json:"activation_id"`
	AllowedCallers []string        `json:"allowed_callers"`
	ValidUntil     int64           `json:"valid_until"`
	JWKS           json.RawMessage `json:"jwks"`
}

var ErrReadDocument = errors.New("cannot read inbound identity document")

func ReadDocument(reader io.Reader) (*Document, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, MaxDocumentSize+1))
	if err != nil {
		return nil, ErrReadDocument
	}
	return ParseDocument(raw)
}

func ParseDocument(raw []byte) (*Document, error) {
	if len(raw) > MaxDocumentSize {
		return nil, errors.New("inbound identity document exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var doc Document
	if decoder.Decode(&doc) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("invalid inbound identity document JSON")
	}
	if doc.SchemaVersion != SchemaVersion || doc.Profile != Profile {
		return nil, errors.New("unsupported inbound identity schema or profile")
	}
	if doc.Issuer == "" || doc.Audience == "" || doc.Atespace == "" || doc.ActorName == "" ||
		doc.ActorUID == "" || doc.ActivationID == "" || len(doc.AllowedCallers) == 0 ||
		slices.Contains(doc.AllowedCallers, "") || doc.ValidUntil <= 0 || !bytes.HasPrefix(doc.JWKS, []byte("{")) {
		return nil, errors.New("missing or invalid inbound identity document field")
	}
	return &doc, nil
}
