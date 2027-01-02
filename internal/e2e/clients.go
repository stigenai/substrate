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

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/ateclient"
	"go.ate.dev/substrate/internal/portforward"
	"go.ate.dev/substrate/pkg/client/clientset/versioned"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	apiextensionsclientset "k8s.io/apiextensions-api/pkg/client/clientset/clientset"
	"k8s.io/client-go/kubernetes"
)

type Clients struct {
	K8s          *kubernetes.Clientset
	CRD          *apiextensionsclientset.Clientset
	SubstrateK8s *versioned.Clientset
	SubstrateAPI *ateclient.Client
}

var sharedClients *Clients

// GetClients returns the shared E2E clients.
// It panics if the clients have not been initialized.
func GetClients() *Clients {
	if sharedClients == nil {
		panic("sharedClients not initialized. RunTestMain must be used to initialize clients.")
	}
	return sharedClients
}

func NewClients(ctx context.Context) (*Clients, error) {
	// Kube API
	config, err := ateclient.LoadKubeConfig(KubeConfig, KubeContext)
	if err != nil {
		return nil, fmt.Errorf("LoadConfig error %q %s: %w", KubeConfig, KubeContext, err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("NewForConfig: %w", err)
	}

	crdClient, err := apiextensionsclientset.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("apiextensions clientset: %w", err)
	}

	substrateClient, err := versioned.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("substrate clientset: %w", err)
	}

	// Establish port-forward tunnel and connect to ATE API
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	apiClient, err := ateclient.NewClient(connectCtx, KubeConfig, KubeContext, "", "", false, previewDialOptions()...)
	if err != nil {
		return nil, fmt.Errorf("NewClient: %w", err)
	}

	return &Clients{
		K8s:          clientset,
		CRD:          crdClient,
		SubstrateK8s: substrateClient,
		SubstrateAPI: apiClient,
	}, nil
}

func (c *Clients) Close() {
	c.SubstrateAPI.Close()
}

// ControlClientWithCertificate dials ateapi with the client's mTLS certificate.
func ControlClientWithCertificate(t *testing.T, ctx context.Context, clients *Clients, cert tls.Certificate) ateapi.ControlClient {
	t.Helper()
	config, err := ateclient.LoadKubeConfig(KubeConfig, KubeContext)
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	ns, name := SystemNamespace(), ResourceName("api")
	port, stop, err := portforward.ServicePortForward(ctx, config, clients.K8s, ns, name, 443)
	if err != nil {
		t.Fatalf("port-forward ateapi: %v", err)
	}
	t.Cleanup(stop)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ServiceDNSTrustBundle(t, ctx, clients))) {
		t.Fatal("the service DNS trust bundle holds no certificate")
	}
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: name + "." + ns + ".svc",
		Certificates: []tls.Certificate{cert},
	})
	opts := append(previewDialOptions(), grpc.WithTransportCredentials(creds))
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port), opts...)
	if err != nil {
		t.Fatalf("dial ateapi: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return ateapi.NewControlClient(conn)
}
