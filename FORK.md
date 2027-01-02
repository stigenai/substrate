# The stigenai fork

This repository is a fork of
[agent-substrate/substrate](https://github.com/agent-substrate/substrate).
We keep our changes as a **patch stack**. A patch stack is an upstream
release tag, with a linear series of our commits on top of it.

| Item | Value |
|---|---|
| Fork branch | `stigenai/main` |
| Base | An upstream release tag. `hack/fork/fork.sh base` prints it. |
| Upstream remote | `upstream` = `ssh://git@github.com/agent-substrate/substrate` |
| Fork release tags | `<base>-stigenai.<n>`, for example `v1.0.1-stigenai.1` |
| Tools | `hack/fork/fork.sh` |

## Rules for fork commits

1. Each commit is one change with its tests. Put a Go test in the package
   that it tests, in the same commit as the change.
2. Each commit has two trailers. `hack/fork/fork.sh check` fails without them.

   ```text
   Fork-Topic: egress-paths
   Fork-Upstream: candidate
   ```

   | `Fork-Upstream` | Meaning |
   |---|---|
   | `candidate` | General fix or feature. Send it upstream as a PR, then drop it here. |
   | `fork-only` | stigenai-specific: our fleet, our deploy, our product. |
   | `test-only` | A test that guards upstream behavior we depend on. |

3. Keep the commits of one topic together in the stack.
4. Add new files when you can. Change an upstream file only when you must.
   A new file cannot cause a conflict on a rebase.
5. Do not merge upstream into `stigenai/main`. Rebase the stack onto a new tag.

To add the trailers to a commit:

```bash
git commit --amend --no-edit --trailer 'Fork-Topic: k0s' --trailer 'Fork-Upstream: fork-only'
```

## Show the stack

```bash
hack/fork/fork.sh base     # for example v1.0.1
hack/fork/fork.sh series   # hash, topic, upstream status, subject
hack/fork/fork.sh check
```

## Move to a new upstream release

1. Get the new tags:

   ```bash
   git fetch upstream --tags
   ```

2. Make a branch for the rebase. Then run the command below to replay the
   stack. The script turns on `rerere`. Git then records each conflict
   resolution and uses it again.

   ```bash
   git switch -c stigenai/rebase-v1.0.2 stigenai/main
   hack/fork/fork.sh rebase v1.0.2
   ```

3. If a commit conflicts, do these actions:
   - Resolve the conflict.
   - Run `git add`.
   - Run `git rebase --continue`.

   If upstream already has the change, run `git rebase --skip`.
   If its tests pass on the upstream code, keep them in a `test-only` commit.
4. If a commit changes a `.proto` file, run `hack/update/codegen.sh` after
   you resolve it. Do not resolve conflicts in generated `.pb.go` files by
   hand. If a commit changes `go.mod`, run `hack/update/go-modules.sh`.
5. Compare the old and the new stack. The script prints the command:

   ```bash
   git range-diff v1.0.1..<old-head> v1.0.2..HEAD
   ```

6. Run the checks:

   ```bash
   go build ./... && go test -race ./... && hack/verify-all.sh
   hack/fork/fork.sh check
   ```

7. Push `stigenai/rebase-v1.0.2` and open a PR to `stigenai/main` for review.
   Put the `range-diff` output in the PR description. Do not merge the PR.
   After the approval, force-push the rebased head to `stigenai/main`:

   ```bash
   git push --force-with-lease origin stigenai/rebase-v1.0.2:stigenai/main
   git tag v1.0.2-stigenai.1 && git push origin v1.0.2-stigenai.1
   ```

## Review the stack as patch files

```bash
hack/fork/fork.sh export ../substrate-patches
```

This command writes one `.patch` file for each commit. It also writes a
`series` file. The `series` file shows the topic and the upstream status of
each patch. After each rebase, commit the export to the `stigenai/patches`
branch. The history of that branch then shows how each patch changed from one
base to the next.

## Send a candidate upstream

1. Make a branch from `upstream/main`. Then cherry-pick the topic commits on that branch.
2. Remove the trailers. Then follow the upstream `CONTRIBUTING.md`.
3. When upstream releases the change, the next rebase drops our commit.
4. Set the register status below to `proposed <link>`, then to `merged`.

## Patch register

Principle V of `.specify/memory/constitution.md` requires this register. It
lists each topic that edits upstream files. The status of each topic is
`fork-only`, `candidate`, `test-only`, `proposed <link>` or `merged`.

`hack/fork/fork.sh series` shows the commits of each topic. Topics that have only
new files have no entry: `aws`, `static-worker` and `layerfs-e2e`.

### e2e-slow-cluster

- **Status:** `candidate`
- **Upstream files:** `internal/e2e/atenet_dataplane.go`,
  `internal/e2e/atenet_dataplane_test.go`, `internal/e2e/suites/parking/parking_test.go`
  and `internal/e2e/suites/demo/crashed_request_test.go`.
- **Reason:** Slow CI clusters can delay actor requests. Retry specific test
  requests within the existing limits.
- **Remove when:** an upstream release includes the test fixes.

### ate-setup-version-tests

- **Status:** `candidate`
- **Upstream files:** `cmd/ate-setup/internal/ko/ko_test.go` and
  `cmd/ate-setup/internal/steps/version_test.go`.
- **Reason:** Git can find the outer checkout when a test uses a temporary
  directory inside it. The tests set a Git ceiling to stop that search.
- **Remove when:** an upstream release includes the test fix.

### fork-meta

- **Status:** `fork-only`
- **Upstream files:** `hack/util/verify-boilerplate.py` and
  `hack/third_party/kubernetes/verify-shellcheck.sh`. Each skips `.specify/`.
- **Reason:** `specify init` writes the Spec Kit files. They have no license
  header, and their scripts fail shellcheck. A new `specify init` writes over
  any header that we add.
- **Remove when:** the fork stops using Spec Kit.

### k0s

- **Status:** `fork-only`
- **Upstream files:** `cmd/ate-setup/internal/config/{config,load,setting}.go`,
  `cmd/ate-setup/internal/steps/{delete,deploy,overlay,postgres}.go`,
  `manifests/ate-install/atenet-egress.yaml` and
  `cmd/ate-setup/internal/steps/egress_dns_test.go`.
- **Reason:** `ate-setup` cannot select an install profile directory.
  `ATE_INSTALL_PROFILE=k0s` and `ATE_INSTALL_PROFILE=aws` use this switch. The
  fleet has no IPv6 egress, so the egress DNS cache uses `V4_PREFERRED`.
  Upstream uses `ALL`.
- **Remove when:** upstream adds a profile switch and a setting for the DNS
  address family.

### aws

- **Status:** `fork-only`. It has new files only.
- **Install:**

  ```bash
  ATE_INSTALL_PROFILE=aws go run ./cmd/ate-setup --kind deploy ate-system \
    --image-repo REPO --image-tag TAG \
    --storage-bucket-name BUCKET --snapshot-location s3://BUCKET/
  kubectl apply -f manifests/ate-install/aws/sandboxconfig-gvisor.yaml
  ```

- **Values to edit before an install.** Each value has an `EDIT` mark:

  | File | Value |
  |---|---|
  | `manifests/ate-install/aws/ate-api-server/kustomization.yaml` | Role ARN and region |
  | `manifests/ate-install/aws/atelet/kustomization.yaml` | Role ARN and region |
  | `manifests/ate-install/aws/sandboxconfig-gvisor.yaml` | S3 URI of the gVisor mirror |

### devenv

- **Status:** `fork-only`
- **Upstream files:** `.gitignore`, `hack/protoc.sh` and
  `hack/util/verify-boilerplate.py`, which skips `devenv.lock`.
- **Reason:** the fleet builds in a cached devenv. `hack/protoc.sh` must stop
  with an error when an HTTP error occurs. It must not save the error page.
- **Remove when:** the fleet stops using devenv.

### image-pull-keychain

- **Status:** `proposed https://github.com/agent-substrate/substrate/pull/4183`
- **Upstream files:** `cmd/atelet/main.go`
- **Reason:** atelet pulls images with the GCP keychain only. A non-GCP fleet
  needs the Docker config keychain.
- **Remove when:** upstream merges it.

### atelet-dialer

- **Status:** `proposed https://github.com/agent-substrate/substrate/pull/4184`
- **Upstream files:** `cmd/ateapi/internal/controlapi/dialer.go` and its tests.
- **Reason:** the v1.0.1 dialer keeps the old connection open. This happens when
  Kubernetes replaces the atelet pod, when the node has no atelet, or when the
  atelet has no IP.
- **Remove when:** upstream merges it.

### microvm-fuse

- **Status:** `proposed https://github.com/agent-substrate/substrate/issues/4186`
- **Upstream files:** the WorkerPool API types and the generated deepcopy and
  CRD, the WorkerPool controller, `cmd/ateworker-microvm`, `internal/ocispec`,
  `docs/api-guide.md` and the e2e probe.
- **Reason:** a microVM actor must mount a FUSE file system, for example
  LayerFS. The guest has no `/dev/fuse`, and the actor cannot `mknod` it. The
  operator uses `WorkerPool.spec.guestDevices` to turn on the device.
- **Remove when:** upstream merges it, or adds a different device API for
  microVM actors.

### native-tls-gateway

- **Status:** `fork-only`
- **Upstream files:** `cmd/atenet/internal/router/{cmd,config,router}.go`,
  `cmd/atenet/internal/router/egress/egress.go`,
  `internal/egresspolicy/egresspolicy.go` and `.github/workflows/pr-workflow.yaml`.
- **Reason:** the Fabriek native-TLS plane needs one fixed destination for each
  gateway. The actor sees the certificate of the origin. The gateway also makes
  sure that the actor UID in the certificate is the UID of the actor that runs.
  It is an addition to the upstream `tls_passthrough`.
- **Remove when:** upstream passthrough can pin one destination for each
  gateway and need an identity that binds the actor UID.

### egress-tls-pools

- **Status:** `candidate`
- **Upstream files:** `manifests/ate-install/atenet-egress.yaml` and
  `egresspolicymanifest_test.go`.
- **Reason:** Envoy offers a cached TLS session to a different SNI. Origins
  behind Cloudflare then return 503. `max_session_keys: 0` on the three upstream
  TLS clusters stops this.
- **Upstream:** issue #3805 and PR #1764 are open. Comment on the issue. Do not
  open a new PR.
- **Remove when:** upstream sets `max_session_keys: 0`, or Envoy keys the
  sessions by SNI. Envoy v1.40 keys them by SNI (envoyproxy/envoy#45982).

### egress-paths

- **Status:** `proposed https://github.com/agent-substrate/substrate/issues/4187`
- **Upstream files:** `api/ateapi/v1/ateapi.proto` and the generated code,
  `cmd/ateapi/internal/apivalidation/egress_policy.go`,
  `internal/egresspolicy/egresspolicy.go`,
  `cmd/atenet/internal/router/egress/request.go`, `go.mod` and
  `docs/guides/egress-credential-injection.md`.
- **Reason:** two HTTPS rules for one host cannot inject different
  credentials. `HTTPSRule` adds path prefixes and exact `paths`. The check
  rejects paths that a server can decode to a different path.
- **Rollout:** Do not create a policy that uses `paths` before every atenet
  runs this commit. An older atenet ignores `paths`. The rule then applies to
  all paths on the host.
- **Remove when:** upstream merges it, or adds a path matcher that does the
  same work.

### fabriek-bootstrap

- **Status:** `fork-only`
- **Upstream files:** the activation and bootstrap fields in `ateapi`,
  `ateletpb` and `ateworkerpb`; the issue path in `workflow_resume`,
  `workerservice`, `ateletauth` and `actoridjwt`; lifecycle rules in
  `workflow_suspend`, `snapshot_report` and `workload_spec`; atelet
  validation and the snapshot exclusion.
- **Reason:** upstream has no hook for an activation identity or a projected
  token for each actor. The fields must be in the shared messages.
- **Remove when:** upstream adds a bootstrap for protected workloads, or we
  retire the Fabriek supervisor.

### supervisor-termination

- **Status:** `fork-only`
- **Upstream files:** the Terminate response path through the workers, atelet
  and the control plane; the delete workflow; `atepg` and migration
  `000005_supervisor_termination.sql`, with its v1.2 replacement
  `fork_migrations/900001_supervisor_termination.sql` and separate ledger
  (see "Proto fields and migrations"); the `Control.ReadSupervisorTermination`
  RPC and its authz rule; the cgroup stop. The workers stop a protected actor
  with no acknowledgement when Terminate has no supervisor activation.
- **Reason:** delete and terminate are fixed steps in the core workflow. The
  receipt must be written in the same transaction as the actor delete.
- **Remove when:** upstream adds a verified stop or a deletion receipt, or we
  stop using protected actors.

### pqc-mlkem

- **Status:** `candidate`
- **Upstream files:** `manifests/ate-install/atenet-egress.yaml`,
  `cmd/atenet/internal/router/xds.go`, `cmd/ate-setup/internal/steps/csi.go`
  and `overlay.go`, `hack/setup-csi-nfs-kind.sh`, and their tests and docs.
- **Reason:** the egress and CSI NFS Envoy TLS offer the hybrid key exchange
  `X25519MLKEM768` first, then `X25519` and `P-256`.
- **Remove when:** upstream offers `X25519MLKEM768`.

### apitool-enums

- **Status:** `candidate`
- **Upstream files:** `tools/apitool/internal/k8smodel/k8smodel.go` and its
  test.
- **Reason:** the API reference does not show the enum values of CRD list
  items.
- **Remove when:** upstream merges it.

### atelet-disk-usage

- **Status:** `candidate`
- **Upstream files:** `cmd/atelet/main.go`, `internal/ateattr/ateattr.go`,
  `docs/metrics/registry/metrics.yaml`, `docs/metrics/substrate.yaml` and
  `docs/guides/observability.md`.
- **Reason:** kubelet evicted pods for ephemeral-storage, and no metric showed
  which class of state filled `/var/lib/ate`. atelet exports
  `atelet.disk.usage` for the image cache, the actor dirs and the snapshot dirs.
  `atelet.disk.skipped_entries` identifies partial walks of actor and snapshot dirs.
- **Remove when:** upstream merges it.

### microvm-snapshot-walk

- **Status:** `candidate`
- **Upstream files:** `cmd/ateworker-microvm/snapshotborrow*.go`,
  `internal/safefs/walksorted*.go` and `internal/tarutil/tarutil*.go`.
- **Reason:** A large actor directory can exhaust worker memory during a
  checkpoint. Both checkpoint walks limit directory reads. Tar entries keep
  their lexical order.
- **Remove when:** upstream merges it.

### router-keep-capacity-error

- **Status:** `candidate`
- **Upstream files:** `cmd/atenet/internal/router/ingress/resumer.go` and
  `cmd/atenet/internal/router/ingress/resumer_test.go`.
- **Reason:** a parked request keeps only the last retryable error. A late
  lease conflict (Aborted) hid the capacity verdict, so the 503 body was wrong.
  An Aborted error no longer replaces a stored error of another code.
- **Remove when:** upstream merges it.

### atelet-nofollow-walk

- **Status:** `candidate`
- **Upstream files:** `internal/imagecache/removeall.go`,
  `internal/safefs/walk.go` and their tests.
- **Reason:** `filepath.WalkDir` opens each directory by path and reads all its
  entries at once. An actor in a microVM can write the host rootfs upper. It
  can swap a directory for a symlink during the walk, so atelet (root) changes
  a mode outside the bundle. `safefs.Walk` opens each directory relative to its
  parent and reads 64 names at a time. It does not open a directory that is 256
  levels below the start, so a deep tree cannot make atelet hold thousands of
  descriptors. `cmd/atelet/diskusage.go` is a fork file (`atelet-disk-usage`)
  that uses it too.
- **Remove when:** upstream merges it.

### x-net-bump

- **Status:** `merged`
- **Upstream files:** `go.mod`, `go.sum`, `tools/apitool/go.mod`,
  `tools/apitool/go.sum` and `vendor/`.
- **Reason:** govulncheck reports GO-2026-7051 in golang.org/x/net v0.62.0.
  Upstream `main` has v0.64.0 (agent-substrate/substrate#4591, commit
  698e868b55), but no upstream release has it yet.
- **Remove when:** the stack moves to an upstream tag with x/net v0.64.0 or newer.

### ci-lint-cache

- **Status:** `fork-only`
- **Upstream files:** `.github/workflows/pr-workflow.yaml` and `.golangci.yaml`.
- **Reason:** upstream saves the Go caches only from `main`. The fork uses
  `stigenai/main`, so each PR started cold and golangci-lint passed its 5m
  timeout. The workflow now runs on a push to `stigenai/main` and saves the
  unit and verify caches there. The lint timeout is 10m.
- **Remove when:** the fork's default branch is `main`, or upstream saves caches
  from the default branch.

### ci-govulncheck

- **Status:** `fork-only`
- **Upstream files:** `.github/workflows/govulncheck.yaml`.
- **Reason:** upstream runs govulncheck on a push to `main` only. The fork uses
  `stigenai/main`, so only the weekly schedule scanned it. The workflow now also
  runs on a push to `stigenai/main`.
- **Remove when:** the fork's default branch is `main`.

### pgx-bump

- **Status:** `merged`
- **Upstream files:** `go.mod`, `go.sum` and `vendor/`.
- **Reason:** pgx v5.11.0 keeps the read timeout of a canceled query. The next
  query on the same pooled connection then fails with `i/o timeout`
  (jackc/pgx#2673). Upstream `main` has v5.12.0
  (agent-substrate/substrate#4507, commit ca89b3db24), but no upstream release
  has it yet.
- **Remove when:** the stack moves to an upstream tag with pgx v5.12.0 or newer.
  Keep the test.

### golden-tag-test-flake

- **Status:** `merged`
- **Upstream files:** `cmd/ateapi/internal/functionaltest/actors_test.go`
- **Reason:** `TestCreateActor_GoldenTagDeleting` can fail when the template
  lease is still held and `DeleteActorTemplate` returns Aborted. Upstream
  `main` retries the call (agent-substrate/substrate#4507, commit ca89b3db24),
  but no upstream release has it yet.
- **Remove when:** the stack moves to an upstream tag with ca89b3db24.

### actor-isolation-delete

- **Status:** `test-only`
- **Upstream files:** `internal/e2e/suites/security/actor_isolation_test.go`
- **Reason:** `DeleteActor` can return `Aborted` while another operation holds
  the victim's lease. Retry that call before the snapshot removal check.
- **Remove when:** upstream retries the victim delete on lease conflict.

### microvm-rootfs

- **Status:** `candidate`
- **Upstream files:** `cmd/ateworker-microvm/{rootfsupper,checkpoint,restore}.go` and
  `rootfsupper_test.go`.
- **Reason:** an actor writes the rootfs upper dir. `os.RemoveAll` holds one
  descriptor for each level, so a deep tree stops the removal with EMFILE.
  `imagecache.RemoveAllWritable` holds a limited number of descriptors.
- **Remove when:** upstream merges it.

### egress-dns-recovery

- **Status:** `candidate`
- **Upstream files:** `manifests/ate-install/atenet-egress.yaml`,
  `cmd/atenet/internal/router/{router.go,README.md}`,
  `cmd/ate-setup/internal/steps/{deploy,overlay}_test.go`,
  `hack/verify-egress-demo.sh`, `demos/egress/{README.md,test-egress.sh}`,
  `docs/dev/mitm-egress-test-runbook.md` and
  `docs/guides/egress-credential-injection.md`.
- **Reason:** one egress gateway pod stops all actor egress during a rollout
  or a node drain. The gateway runs two pods with a PodDisruptionBudget. A pod
  that cannot resolve names stayed ready. ext-proc is now not ready while the
  Envoy DNS probe cluster keeps failing.
- **Remove when:** upstream merges it.

### microvm-sandbox-cleanup

- **Status:** `candidate`
- **Upstream files:** `cmd/ateworker-microvm/internal/kata/cleanup_linux{,_test}.go`
- **Reason:** Deep sandbox trees can exhaust file descriptors and prevent cleanup.
- **Remove when:** upstream merges it.

### crash-worker-cleanup

- **Status:** `candidate`
- **Upstream files:** `api/ateapi/v1/ateapi.proto`,
  `internal/proto/ateletpb/atelet.proto` and their generated code,
  `cmd/ateapi/internal/controlapi/{crash,workflow,workflow_delete,workflow_resume,workflow_suspend,workflow_worker_delete}.go`,
  `cmd/atelet/main.go`, `cmd/atelet/internal/apivalidation` and
  `cmd/ateapi/internal/functionaltest/harness/atelet.go`.
- **Reason:** upstream releases the worker of a crashed actor and leaves the
  sandbox on it. After a lost Restore reply, revert and delete then named no
  worker, and the sandbox stayed. The fork stops the sandbox after the crash
  with the atelet `StopWorkload` RPC, which keeps the snapshots, and names the
  crash worker in revert and delete.
- **Remove when:** upstream stops the sandbox of a crashed actor.

### egress-e2e-capacity

- **Status:** `candidate`
- **Upstream files:** `internal/e2e/suites/egressmitm/egressmitm_test.go` and
  `internal/e2e/suites/egresscredinject/egresscredinject_test.go`.
- **Reason:** `ResumeActor` can return `ResourceExhausted` right after a worker
  becomes free, because each `ate-api-server` replica has its own worker cache.
  The helpers now use `e2e.ResumeActorAwaitCapacity`.
- **Remove when:** upstream merges it.

### egress-clienthello-timeout

- **Status:** `merged`
- **Upstream files:** `manifests/ate-install/atenet-egress.yaml`,
  `cmd/atenet/internal/router/egressmanifest_test.go` and
  `docs/guides/egress-traffic.md`.
- **Reason:** `mitm_listener` waited 1 s for the ClientHello. A busy actor sent
  it later, so the gateway closed the connection. Upstream `main` waits 5 s
  (agent-substrate/substrate#4584, commit a66c590e), but the base of this stack
  does not have it.
- **Remove when:** the stack moves to an upstream tag with a66c590e.

### egress-dns-refresh

- **Status:** `merged`
- **Upstream files:** `manifests/ate-install/atenet-egress.yaml` and
  `cmd/ate-setup/internal/steps/egress_dns_test.go`.
- **Reason:** Envoy caches a resolver error (timeout, SERVFAIL) for 60 s, then
  answers 503. The egress DNS cache now caches it for 1 s to 5 s. Upstream
  `main` has the settings (agent-substrate/substrate#4584, commit a66c590e79),
  but no upstream release has them yet.
- **Remove when:** the stack moves to an upstream tag with a66c590e79.

### ci-e2e-pod-logs

- **Status:** `candidate`
- **Upstream files:** `.github/workflows/pr-workflow.yaml`.
- **Reason:** The job log keeps 300 lines for each container and can lose the lines at the failure time.
- **Remove when:** upstream merges the change.

### e2e-keep-failed-pools

- **Status:** `candidate`
- **Upstream files:** `internal/e2e/fixture.go`, `internal/e2e/probe.go`,
  `internal/e2e/namespace.go`, `internal/e2e/README.md`,
  `internal/e2e/suites/security/README.md`, `hack/cleanup-e2e.sh`,
  `internal/e2e/suites/demo/{sandboxconfig,sandboxruntime}_test.go` and these
  manifests in `internal/e2e/fixtures`: `capabilities/capabilities`, `probe/probe-multiactor`,
  `probe/probe-parking`, `probe/probe-sized`, `security/atespace-a-pool`,
  `security/atespace-b-namespace`, `testserver/grpcecho` and
  `testserver/websocket` (all `.yaml.tmpl`).
- **Reason:** cleanup deleted the worker pool of a failed test, and the worker
  logs with it. The pool now stays, and each fixture namespace carries
  `ate.dev/e2e` so `hack/cleanup-e2e.sh` can delete it. The demo tests also
  keep their SandboxConfigs, which carry the same label.
- **Remove when:** upstream merges the change.

## Proto fields and migrations

Upstream v1.1.0 took numbers that the fork used on v1.0.1. The fork now uses:

| Message or directory | Fork number | Upstream number |
|---|---|---|
| `HttpsRule.path_prefixes`, `HttpsRule.paths` | 5, 6 | 4 is `tls_effects` |
| `ActorStatus.supervisor_activation`, `supervisor_stop`, `supervisor_stop_node` | 9, 10, 11 | 8 is `external_volumes` |
| `ActorCrash.worker_pod_uid` | 3 | 2 is `crash_time` |
| `atepg` migration `supervisor_termination` | 000005 now, 900001 from v1.2 | 000002 is `csi_drivers`; 000005 is `external_volume_reference_policies` on `main` |

Before a new fork release, pick the next free numbers above upstream.

### The supervisor_termination migration and v1.2

Goose records only the version number. A v1.1.0-stigenai.2 database would skip
upstream's 000005 and not create the ReferencePolicy tables. The replacement,
`cmd/ateapi/internal/store/atepg/fork_migrations/900001_supervisor_termination.sql`,
records 900001 in a separate ledger, `fork_schema_migrations`. It also deletes
the fork's row 5 from `schema_migrations`. It also adds a trigger that rejects
TRUNCATE on the receipts, which the fork's
`000005_supervisor_termination.sql` does not have.

`ateapi` does not run it yet. The rebase onto v1.2 must do these steps:

1. Replace `migrations/000005_supervisor_termination.sql` with upstream's 000005.
   Move the fork file to `testdata`, because the upgrade test reads it.
2. At startup, run `fork_migrations` after the unversioned schema check and
   before the upstream migrations, under the same lock.
3. Gate readiness on both ledgers.

Do not start a v1.1 `ateapi` between the fork migration and upstream's 000005.
It can try to create the receipt table again. After both commit, roll back
binaries only.
