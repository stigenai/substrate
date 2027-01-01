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

out="${ARTIFACTS:?}/pod-logs"
mkdir -p "${out}"

# Read the kubelet log directories because kubectl logs omits rotated files.
format='{range .items[*]}{.metadata.namespace}_{.metadata.name}_{.metadata.uid}{"\n"}{end}'
system="$(kubectl --context kind-kind get pods -n ate-system -o jsonpath="${format}")"
workers="$(kubectl --context kind-kind get pods -A -l ate.dev/worker-pool -o jsonpath="${format}")"

while IFS= read -r pod; do
  [[ -n "${pod}" ]] || continue
  # A log can grow before tar finishes. Keep the files that tar copied.
  docker exec kind-control-plane tar -C /var/log/pods -cf - "${pod}" \
    | tar -xf - -C "${out}" || printf 'logs of %s can be incomplete\n' "${pod}" >&2
done <<< "${system}"$'\n'"${workers}"

if [[ -z "$(find "${out}" -type f -print -quit)" ]]; then
  printf 'error: no pod logs collected\n' >&2
  exit 1
fi
