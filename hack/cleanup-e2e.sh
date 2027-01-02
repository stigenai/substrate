#!/usr/bin/env bash

# Copyright 2026 The Agent Substrate Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit -o nounset -o pipefail

# Deletes the namespaces and SandboxConfigs that e2e runs left behind.
#
# A failed test keeps its namespace and WorkerPool. The worker pods and their
# logs then stay for you to read (see CreateNamespace and
# DeploySubstrateFixture in internal/e2e). The pods continue to run, so run
# this script after you read the logs.
#
# This script deletes EVERY e2e namespace and SandboxConfig in the cluster. Do
# not run it while a suite runs.
#
# Env: KUBECTL_CONTEXT (optional) kube context to target; KIND_CLUSTER_NAME
# (optional) shorthand for the matching kind context.

if [[ -z "${KUBECTL_CONTEXT:-}" && -n "${KIND_CLUSTER_NAME:-}" ]]; then
  KUBECTL_CONTEXT="kind-${KIND_CLUSTER_NAME}"
fi
kubectl_args=()
if [[ -n "${KUBECTL_CONTEXT:-}" ]]; then
  kubectl_args+=("--context=${KUBECTL_CONTEXT}")
fi

# The label on every namespace and SandboxConfig the suites leave behind.
selector="ate.dev/e2e"

# A WorkerPool holds the protection finalizer of its SandboxConfig, so the
# namespaces go first. SandboxConfigs are cluster-scoped.
kubectl "${kubectl_args[@]}" delete namespaces -l "${selector}" --ignore-not-found
kubectl "${kubectl_args[@]}" delete sandboxconfigs -l "${selector}" --ignore-not-found
