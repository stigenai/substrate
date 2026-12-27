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
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"time"

	"go.ate.dev/substrate/internal/actoridjwt"
	document "go.ate.dev/substrate/internal/inboundidentity"
	"go.ate.dev/substrate/internal/oidcjwt"
)

type Caller struct {
	SPIFFEID     string
	ActivationID string
	JTI          string
	Expiration   time.Time
}

type documentKeys []*oidcjwt.KeyAndID

func (keys documentKeys) Keys(context.Context) ([]*oidcjwt.KeyAndID, error) {
	return keys, nil
}

// Verify checks a token against the current inbound identity document.
func Verify(ctx context.Context, documentPath, token string, now time.Time) (*Caller, error) {
	if len(token) > 8<<10 {
		return nil, errors.New("inbound token exceeds size limit")
	}
	file, err := os.Open(documentPath)
	if err != nil {
		return nil, errors.New("cannot open inbound identity document")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, document.MaxDocumentSize+1))
	if err != nil {
		return nil, errors.New("cannot read inbound identity document")
	}
	// ponytail: Parse the document on each request. Cache by file identity if profiles show a cost.
	doc, err := document.ParseDocument(raw)
	if err != nil {
		return nil, err
	}
	if !now.Before(time.Unix(doc.ValidUntil, 0)) {
		return nil, errors.New("inbound identity document expired")
	}
	keys, err := oidcjwt.ParseJWKS(ctx, doc.JWKS)
	if err != nil {
		return nil, errors.New("invalid inbound identity key set")
	}
	verifier := oidcjwt.NewVerifier(doc.Issuer, []string{doc.Audience}, documentKeys(keys), oidcjwt.WithSubstrateClaims())
	claims, err := verifier.Verify(ctx, token, now)
	if err != nil {
		return nil, errors.New("invalid inbound token")
	}
	actor := claims.Substrate
	if claims.Kind != actoridjwt.KindInboundCaller || actor == nil ||
		actor.Atespace != doc.Atespace || actor.ActorName != doc.ActorName ||
		actor.ActorUID != doc.ActorUID || actor.ActivationID != doc.ActivationID {
		return nil, errors.New("inbound token identity mismatch")
	}
	if !slices.Contains(doc.AllowedCallers, actor.Caller) {
		return nil, errors.New("inbound caller is not permitted")
	}
	latest := now.Add(30 * time.Second)
	if !now.Before(claims.Expiration) || claims.IssuedAt.After(latest) ||
		claims.NotBefore.After(latest) || !claims.Expiration.After(claims.IssuedAt) ||
		claims.Expiration.Sub(claims.IssuedAt) > 300*time.Second {
		return nil, errors.New("invalid inbound token time")
	}
	return &Caller{SPIFFEID: actor.Caller, ActivationID: actor.ActivationID, JTI: claims.JTI, Expiration: claims.Expiration}, nil
}
