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

package steps

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"go.ate.dev/substrate/cmd/ate-setup/internal/config"
	"go.ate.dev/substrate/cmd/ate-setup/internal/images"
	"go.ate.dev/substrate/cmd/ate-setup/internal/kube"
	"go.ate.dev/substrate/cmd/ate-setup/internal/kustomize"
)

// TestRenderedEgressAvailability requires that every render with the egress
// gateway keeps a gateway pod available during a rollout or a node drain.
func TestRenderedEgressAvailability(t *testing.T) {
	src := images.Source{Repo: "example.com/substrate", Tag: "v1.2.3"}
	render := func(cfg config.Config, system bool) func(*testing.T) []byte {
		return func(t *testing.T) []byte {
			cfg.Root, cfg.Images = repoRoot(t), src
			e := &Env{Cfg: &cfg, resolver: images.NewPrebuilt(src, func(context.Context, string) (string, error) {
				return "sha256:" + strings.Repeat("2", 64), nil
			})}
			var out []byte
			var err error
			if system {
				out, err = e.renderSystemManifests(t.Context())
			} else {
				out, err = e.renderAtenetEgressManifest(t.Context(), nil)
			}
			if err != nil {
				t.Fatalf("render() error = %v", err)
			}
			return out
		}
	}

	type renderCase struct {
		name       string
		render     func(*testing.T) []byte
		wantEgress bool
	}
	var cases []renderCase
	for _, router := range []string{config.RouterEnvoy, config.RouterAgentgateway} {
		for _, cordon := range []bool{false, true} {
			for _, kind := range []bool{false, true} {
				name := router
				if cordon {
					name += " cordon"
				}
				if kind {
					name += " kind"
				}
				cfg := config.Config{Router: router, CordonSystemInfraComponents: cordon, Kind: kind}
				cases = append(cases,
					renderCase{"egress " + name, render(cfg, false), true},
					renderCase{"system " + name, render(cfg, true), false})
				cfg.NoAtenetEgress = true
				cases = append(cases, renderCase{"disabled system " + name, render(cfg, true), false})
				// The deploy does not render the envoy gateway when it is off.
				if router == config.RouterAgentgateway {
					cases = append(cases, renderCase{"disabled egress " + name, render(cfg, false), false})
				}
			}
		}
	}
	for _, dir := range overlayDirs(t) {
		cases = append(cases, renderCase{
			name: "overlay " + filepath.Base(dir),
			render: func(t *testing.T) []byte {
				out, err := kustomize.Build(dir)
				if err != nil {
					t.Fatalf("rendering %s: %v", dir, err)
				}
				return out
			},
			wantEgress: filepath.Base(dir) == "agentgateway-egress",
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireEgressAvailability(t, tc.render(t), tc.wantEgress)
		})
	}
}

func requireEgressAvailability(t *testing.T, manifest []byte, wantEgress bool) {
	t.Helper()
	objs, err := kube.DecodeManifestBytes(manifest)
	if err != nil {
		t.Fatalf("DecodeManifestBytes() error = %v", err)
	}
	var deployments []appsv1.Deployment
	var budgets []policyv1.PodDisruptionBudget
	var services []corev1.Service
	for _, obj := range objs {
		if !strings.HasPrefix(obj.GetName(), "atenet-egress") {
			continue
		}
		convert := func(into any) {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, into); err != nil {
				t.Fatalf("converting %s/%s: %v", obj.GetKind(), obj.GetName(), err)
			}
		}
		switch obj.GetKind() {
		case "Deployment":
			var d appsv1.Deployment
			convert(&d)
			deployments = append(deployments, d)
		case "PodDisruptionBudget":
			if got := obj.GetAPIVersion(); got != "policy/v1" {
				t.Errorf("budget apiVersion = %s, want policy/v1", got)
			}
			var b policyv1.PodDisruptionBudget
			convert(&b)
			budgets = append(budgets, b)
		case "Service":
			var s corev1.Service
			convert(&s)
			services = append(services, s)
		}
	}
	want := 0
	if wantEgress {
		want = 1
	}
	if len(deployments) != want || len(budgets) != want || len(services) != want {
		t.Fatalf("render holds %d Deployments, %d budgets and %d Services of atenet-egress, want %d of each",
			len(deployments), len(budgets), len(services), want)
	}
	if !wantEgress {
		return
	}
	d, b, s := deployments[0], budgets[0], services[0]

	if b.Namespace != d.Namespace || s.Namespace != d.Namespace {
		t.Errorf("namespaces: Deployment %q, budget %q, Service %q, want one", d.Namespace, b.Namespace, s.Namespace)
	}
	if got := d.Spec.Template.Labels["app"]; got != "atenet-egress" {
		t.Errorf("pod label app = %q, want atenet-egress", got)
	}
	if got := s.Spec.Selector; len(got) != 1 || got["app"] != "atenet-egress" {
		t.Errorf("Service selector = %v, want app=atenet-egress", got)
	}
	if sel := b.Spec.Selector; sel == nil || len(sel.MatchExpressions) != 0 || len(sel.MatchLabels) != 1 || sel.MatchLabels["app"] != "atenet-egress" {
		t.Errorf("budget selector = %v, want app=atenet-egress", sel)
	}
	if got := b.Spec.MinAvailable; got == nil || *got != intstr.FromInt32(1) || b.Spec.MaxUnavailable != nil {
		t.Errorf("budget minAvailable = %v, maxUnavailable = %v, want 1 and unset", got, b.Spec.MaxUnavailable)
	}
	// A gateway that is not ready serves nothing, so a drain can evict it.
	if got := b.Spec.UnhealthyPodEvictionPolicy; got == nil || *got != policyv1.AlwaysAllow {
		t.Errorf("budget unhealthyPodEvictionPolicy = %v, want AlwaysAllow", got)
	}
	if got := d.Spec.Replicas; got == nil || *got != 2 {
		t.Errorf("replicas = %v, want 2", got)
	}
	ru := d.Spec.Strategy.RollingUpdate
	if d.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || ru == nil ||
		ru.MaxUnavailable == nil || *ru.MaxUnavailable != intstr.FromInt32(0) ||
		ru.MaxSurge == nil || *ru.MaxSurge != intstr.FromInt32(1) {
		t.Errorf("strategy = %+v, want RollingUpdate with maxUnavailable 0 and maxSurge 1", d.Spec.Strategy)
	}

	pod := d.Spec.Template
	if a := pod.Spec.Affinity; a != nil && a.PodAntiAffinity != nil && len(a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 {
		t.Error("pod has required anti-affinity, which stops the surge pod on a small pool")
	}
	if got := len(pod.Spec.TopologySpreadConstraints); got != 1 {
		t.Fatalf("pod has %d spread constraints, want 1", got)
	}
	c := pod.Spec.TopologySpreadConstraints[0]
	if c.TopologyKey != corev1.LabelHostname || c.MaxSkew != 1 || c.WhenUnsatisfiable != corev1.ScheduleAnyway {
		t.Errorf("spread constraint = %+v, want maxSkew 1 on %s with ScheduleAnyway", c, corev1.LabelHostname)
	}
	// The cordon component merges its own selector into this constraint.
	// matchLabelKeys narrows it to the gateway pods. The API server refuses a
	// key that is in both.
	if c.LabelSelector == nil || len(c.LabelSelector.MatchExpressions) != 0 || !slices.Equal(c.MatchLabelKeys, []string{"app"}) {
		t.Fatalf("spread constraint selector = %v, matchLabelKeys = %v, want a selector and matchLabelKeys [app]", c.LabelSelector, c.MatchLabelKeys)
	}
	for key, value := range c.LabelSelector.MatchLabels {
		if key == "app" {
			t.Error("spread constraint selects app in both labelSelector and matchLabelKeys")
		}
		if pod.Labels[key] != value {
			t.Errorf("spread constraint selects %s=%s, which the pod does not have", key, value)
		}
	}
}
