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

package actoridjwt

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Kind identifies who a token speaks for.
type Kind int

const (
	// KindUnspecified is the zero value. ClaimsToWire rejects it, so a Claims
	// that omits Kind cannot mint a token.
	KindUnspecified Kind = iota
	// KindActor is the actor itself. Subject "actor/<atespace>/<name>",
	// claims under "actor.ate.dev".
	KindActor
	// KindWorkerForActor is a worker, or another Substrate component, acting
	// on behalf of the actor. Subject "worker-for-actor/<atespace>/<name>",
	// claims under "worker-for-actor.ate.dev".
	KindWorkerForActor
	// KindInboundCaller identifies a caller of an actor's inbound API.
	KindInboundCaller
)

// SubjectPrefix is the first segment of the sub claim for this kind.
func (k Kind) SubjectPrefix() string {
	switch k {
	case KindActor:
		return "actor"
	case KindWorkerForActor:
		return "worker-for-actor"
	case KindInboundCaller:
		return "inbound-caller"
	}
	return ""
}

// ClaimName is the JWT claim the Substrate fields are stored under for this
// kind.
func (k Kind) ClaimName() string {
	switch k {
	case KindActor:
		return "actor.ate.dev"
	case KindWorkerForActor:
		return "worker-for-actor.ate.dev"
	case KindInboundCaller:
		return "inbound-caller.ate.dev"
	}
	return ""
}

type Claims struct {
	// Kind selects the subject prefix and the claim name the Substrate
	// fields are stored under.
	Kind Kind

	// Claims from RFC7519
	Issuer     string
	Subject    string
	Audiences  []string
	Expiration time.Time
	NotBefore  time.Time
	IssuedAt   time.Time
	JTI        string

	ClientCertificateSHA256 []byte

	// Claims from ADK's session model
	Substrate SubstrateClaims
}

type SubstrateClaims struct {
	Atespace     string
	ActorName    string
	ActorUID     string
	ActivationID string
	Caller       string
	// Node is the node ate-api-server minted a worker-for-actor token for,
	// the one holding the actor at that moment. A relying party compares it
	// with where the actor is when the token is used. Empty on an actor's
	// own token, which is not tied to a node.
	Node string
	// Supervisor is set only by the protected supervisor bootstrap RPC. The
	// generic actor and worker-for-actor mint paths never set it.
	Supervisor *SupervisorClaims
}

type WireClaims struct {
	// Claims from RFC7519
	Issuer     string          `json:"iss,omitempty"`
	Subject    string          `json:"sub,omitempty"`
	Audiences  json.RawMessage `json:"aud,omitempty"`
	Expiration float64         `json:"exp,omitempty"`
	NotBefore  float64         `json:"nbf,omitempty"`
	IssuedAt   float64         `json:"iat,omitempty"`
	JTI        string          `json:"jti,omitempty"`

	Confirmation *WireConfirmation `json:"cnf,omitempty"`

	// Substrate claims, under the claim name for the token's kind. Exactly
	// one is set.
	Actor          *WireSubstrateClaims `json:"actor.ate.dev,omitempty"`
	WorkerForActor *WireSubstrateClaims `json:"worker-for-actor.ate.dev,omitempty"`
	InboundCaller  *WireSubstrateClaims `json:"inbound-caller.ate.dev,omitempty"`
}

type WireConfirmation struct {
	CertificateThumbprint string `json:"x5t#S256"`
}

// Substrate returns the token's kind and its Substrate claims, or ok false if
// the token does not carry exactly one claim.
func (w *WireClaims) Substrate() (kind Kind, claims *WireSubstrateClaims, ok bool) {
	switch {
	case w.Actor != nil && w.WorkerForActor == nil && w.InboundCaller == nil:
		return KindActor, w.Actor, true
	case w.WorkerForActor != nil && w.Actor == nil && w.InboundCaller == nil:
		return KindWorkerForActor, w.WorkerForActor, true
	case w.InboundCaller != nil && w.Actor == nil && w.WorkerForActor == nil:
		return KindInboundCaller, w.InboundCaller, true
	}
	return 0, nil, false
}

type WireSubstrateClaims struct {
	Atespace     string `json:"atespace,omitempty"`
	ActorName    string `json:"actorName,omitempty"`
	ActorUID     string `json:"actorUID,omitempty"`
	Node         string `json:"node,omitempty"`
	ActivationID string `json:"activationID,omitempty"`
	Caller       string `json:"caller,omitempty"`

	Supervisor *SupervisorClaims `json:"supervisor,omitempty"`
}

// SupervisorClaims binds a bootstrap token to one activation of a protected
// supervisor.
type SupervisorClaims struct {
	SchemaVersion  string `json:"schema_version"`
	Purpose        string `json:"purpose"`
	Profile        string `json:"profile"`
	ActivationID   string `json:"activation_id"`
	WorkerUID      string `json:"worker_uid"`
	NodeName       string `json:"node_name"`
	NodeUID        string `json:"node_uid"`
	TemplateUID    string `json:"template_uid"`
	TemplateDigest string `json:"template_digest"`
	ImageDigest    string `json:"image_digest"`
	LaunchDigest   string `json:"launch_digest"`
}

func ClaimsToWire(claims *Claims) (*WireClaims, error) {
	if claims.Kind != KindInboundCaller && (claims.Substrate.ActivationID != "" || claims.Substrate.Caller != "") {
		return nil, errors.New("activation ID and caller require an inbound caller token")
	}
	rawAudiences, err := json.Marshal(claims.Audiences)
	if err != nil {
		return nil, fmt.Errorf("while marshaling audience: %w", err)
	}

	wire := &WireClaims{
		Issuer:     claims.Issuer,
		Subject:    claims.Subject,
		Audiences:  rawAudiences,
		Expiration: float64(claims.Expiration.Unix()),
		NotBefore:  float64(claims.NotBefore.Unix()),
		IssuedAt:   float64(claims.IssuedAt.Unix()),
		JTI:        claims.JTI,
	}
	if len(claims.ClientCertificateSHA256) != 0 {
		wire.Confirmation = &WireConfirmation{
			CertificateThumbprint: base64.RawURLEncoding.EncodeToString(claims.ClientCertificateSHA256),
		}
	}
	substrate := &WireSubstrateClaims{
		Atespace:  claims.Substrate.Atespace,
		ActorName: claims.Substrate.ActorName,
		ActorUID:  claims.Substrate.ActorUID,
		Node:      claims.Substrate.Node,

		Supervisor: claims.Substrate.Supervisor,
	}
	switch claims.Kind {
	case KindActor:
		if substrate.Node != "" {
			return nil, errors.New("an actor's own token carries no node")
		}
		wire.Actor = substrate
	case KindWorkerForActor:
		wire.WorkerForActor = substrate
	case KindInboundCaller:
		if claims.Substrate.ActivationID == "" || claims.Substrate.Caller == "" {
			return nil, errors.New("inbound caller token requires an activation ID and caller")
		}
		if substrate.Node != "" || substrate.Supervisor != nil || wire.Confirmation != nil {
			return nil, errors.New("inbound caller token cannot carry node, supervisor, or certificate claims")
		}
		substrate.ActivationID = claims.Substrate.ActivationID
		substrate.Caller = claims.Substrate.Caller
		wire.InboundCaller = substrate
	default:
		return nil, fmt.Errorf("unknown token kind %d", claims.Kind)
	}

	return wire, nil
}
