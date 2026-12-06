---
title: Remediate the Daybreak findings in Pod operations and release Actions
status: completed
review_status: approved
template_version: 2.1.0
skill_version: 2.1.3
created_at: 2026-12-04T16:04:19Z
---

# Remediate the Daybreak findings in Pod operations and release Actions

## Objective and authority

Require both Pod commands to verify operational workload membership against live Kubernetes controllers and selectors before disruption. The operator accepts this membership test regardless of who set the metadata. Pin the external Actions used by the release workflow to reviewed commits and limit each operation's publication authority. Preserve the existing workflows and release artifacts, subject to the approved change to `delete-oldest`.

Three findings are in scope. For `delete-oldest`, the user chose: “対象を Deployment・ReplicaSet・StatefulSet・DaemonSet に限定し、所有を確認できない Pod は操作しません。” For target selection in a shared namespace, the user specified: “既存の --prefix を維持し、信頼できる管理設定から対象が一意に特定できる場合だけ実行します。”

The user marked I1 ([cluster deployment](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_69ef9adedef743e1aeda0bae18dbf64e)) and D1 ([Dev Container](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_20c31654d28b8ac7d460c9cea06f37c9)) **Won't Fix**: “クラスタ配備とDev Containerについては Won't Fix としました。計画を修正してください。” These two dispositions carry no implementation or acceptance work.

| ID | Authority | Required outcome | Source |
| --- | --- | --- | --- |
| P1 | U | Only act on Pods verifiably belonging to a targeted Deployment, ReplicaSet, StatefulSet, or DaemonSet. In a shared namespace, retain `--prefix` and require trusted management configuration to resolve exactly one target. Unrelated or unverifiable Pods cannot satisfy the minimum or be evicted. | User decisions above; [prefix selection finding](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_f39df7d6a21c46fc01e2f809867a894b) |
| P2 | U | Only verified members of the target ReplicaSet may influence rebalancing. Apply the Pod identity and disruption safeguards at eviction time. | [ReplicaSet ownership finding](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_a70f734343998543a687de822ef47169) |
| R1 | U | Run reviewed, immutable Actions in the release workflow and limit publication authority to the operations that need it. | [Release workflow finding](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_9b34ff6d135b4873796bbf7c2a94d0c2) |
| C1 | R | Preserve Pod readiness, oldest-by-start-time semantics, CLI behavior outside the approved restriction, rebalancing limits, release tag/branch behavior, multi-platform publishing, attestation, and existing watchdog commands. | `internal/cmd/delete-oldest`, `internal/cmd/rebalance-pods`, `internal/rebalancer`, `hack/tag-release.sh`, `.github/workflows/tag-release.yaml`, `README.md`; repository compatibility instructions |

## Verified baseline

On 2026-12-05 (Japan time), local HEAD, `origin/main`, GitHub's `main`, and the base of both saved Daybreak Pod fixes (revision 1) all resolved to [`ffe6af6`](https://github.com/norseto/k8s-watchdogs/commit/ffe6af6b6b99a80482acacd0d4d4f6defa08da14). This checkout declares release `0.4.0-alpha.14` and Go toolchain `go1.26.11`. Since the earlier review at `4e193651`, the Docker build and Go dependencies changed. Neither Pod command, its shared ownership/deletion code, the RBAC manifest, nor the release workflow or tagging script changed.

At that baseline, `delete-oldest` counted Ready, Running Pods with matching names across workloads. `rebalance-pods` accepted a matching UID in any owner reference. Both called the direct Pod Delete API. The release job ran five Actions by movable major tags with repository and publication privileges.

## Workstreams, ownership, and order

| Workstream | Exclusive write boundary | Independent result and coordination |
| --- | --- | --- |
| A. Pod operations (P1, P2, C1) | Both command packages, `internal/rebalancer`, affected `pkg/kube` code and tests, `config/watchdogs/role.yaml`, README command usage | Both commands can be accepted against the same eviction contract independently of release or installation. One owner resolves the competing helper, RBAC, and tests. |
| B. Release (R1, C1) | `.github/workflows/tag-release.yaml`; `hack/tag-release.sh` only if needed to preserve its existing behavior | The workflow preserves the artifact configuration and passes the build's index digest to the attestation job. Registry verification belongs to the release process. |

A and B have independent acceptance. On `ffe6af6` with Go 1.26.11, the two revision-1 Pod fixes passed the four-package test in separate clean source copies. Applying the other patch with `git apply --check` failed in both orders in `config/watchdogs/role.yaml`, `pkg/kube/pod.go`, and `pkg/kube/pod_test.go`. A integrated the guards, tests and RBAC into a single implementation. The child plan records the combined checks.

## Implementation direction and acceptance

**A — Pod operations.** For `delete-oldest` in a shared namespace, resolve the namespace and existing `--prefix` against management configuration controlled by the operator. Require exactly one configured workload of a supported kind and resolve its live Kubernetes identity. If the configuration is absent, untrusted or ambiguous, or the configured workload is missing, do not evict. Never infer the target from the oldest matching Pod, even when the Pod list appears unambiguous. For `rebalance-pods`, keep discovery from live ReplicaSets and validate candidate membership against each target. Both commands must verify the controller chain, including Pod → ReplicaSet → Deployment where applicable. Document the `delete-oldest` restriction for standalone Pods, Jobs, and other unsupported owners. Preserve `--minPods` and `status.startTime` ordering for supported uses.

For an existing prefix-based invocation, count only Ready, Running Pods that both match the prefix and belong to the verified target. Select the oldest from that same set. An unrelated or unsupported Pod cannot contribute to the count or prevent a valid candidate from being considered. An ambiguous target must yield no eviction.

Test zero, one and multiple target bindings for the same namespace and prefix. The operator supplies a single `--workload Kind/name` with the existing namespace and prefix in the invocation. Count live members based on their controller references, corresponding live controller UIDs and selectors. The user explicitly accepts membership regardless of who set the metadata: “運用管理用途なので、誰のものであろうと構わない。” and “はい。所属情報を誰が設定したかの追加証明は不要です。” This includes adopted Pods matching the same live workload. No separate membership inventory or admission policy is required. See the [Kubernetes ReplicaSet documentation](https://kubernetes.io/docs/concepts/workloads/controllers/replicaset/#non-template-pod-acquisitions).

Use one `policy/v1` Eviction implementation for both commands, with the validated Pod UID and resourceVersion. Recheck the conditions that justified the operation, including relevant changes to desired/Ready replica counts for rebalancing. Honor PDB rejection; do not fall back to direct deletion. Grant `create` on `pods/eviction` and the necessary controller reads while preserving permissions used by other commands.

Acceptance: run `go test ./internal/cmd/delete-oldest ./internal/cmd/rebalance-pods ./internal/rebalancer ./pkg/kube` against the **combined** change. Exercise valid targets for each approved kind, ambiguous or unsupported targets, mismatched controller metadata, the minimum and rebalance limits, changed Pod identity or ReplicaSet state, and start-time order when creation order differs. Assert the actual request or absence of a mutation, and that reported success corresponds to an eviction. Use a disposable Kubernetes environment for live membership, RBAC and PDB assertions.

**B — Release.** Resolve the five external Action references from their official repositories, review the commits for the current major versions, and pin full SHAs. Identify the permissions and secrets used for tag and branch writes, registry publication and attestation. Preserve the version-change trigger, beta release branch creation, Docker Hub destination, both Linux architectures and the existing provenance subject. For implementation acceptance, validate the parsed workflow references, job permissions and index digest handoff. Exercise tag and branch behavior against a temporary Git remote. Verification of the published index and its attestation takes place during a separately authorized release.

GitHub resolved the five upstream tags to the commits below. The release workstream reviewed the Action metadata and compatibility and pinned these commits. For the annotated attestation tag, the link points to the underlying commit.

| Workflow reference | Upstream commit |
| --- | --- |
| `actions/checkout@v7` | [`3d3c42e5aac5ba805825da76410c181273ba90b1`](https://github.com/actions/checkout/commit/3d3c42e5aac5ba805825da76410c181273ba90b1) |
| `docker/login-action@v4` | [`8aa5831fb8d48d8f76594c7ddde61ae58019f550`](https://github.com/docker/login-action/commit/8aa5831fb8d48d8f76594c7ddde61ae58019f550) |
| `docker/setup-buildx-action@v4` | [`f87e5991a6d7451dcb8d9637bfbc97413f497069`](https://github.com/docker/setup-buildx-action/commit/f87e5991a6d7451dcb8d9637bfbc97413f497069) |
| `docker/build-push-action@v7` | [`c3c9e263c25d99ce0380d002d59b67737d91b0dc`](https://github.com/docker/build-push-action/commit/c3c9e263c25d99ce0380d002d59b67737d91b0dc) |
| `actions/attest-build-provenance@v3` | [`977bb373ede98d70efdf65b84cb5f73e068dcc2a`](https://github.com/actions/attest-build-provenance/commit/977bb373ede98d70efdf65b84cb5f73e068dcc2a) |

## Verified outcomes

| Finding | Accepted result | Verification |
| --- | --- | --- |
| P1 · `delete-oldest` | Completed | Tests covered the four supported workload kinds. In a disposable cluster, the CLI evicted a member of the specified Deployment, excluded sibling Pods from the minimum, and respected PDB rejection. |
| P2 · `rebalance-pods` | Completed | HTTP tests verified live membership and revalidation of Pod identity, replica counts, rollout, imbalance and rate before eviction. On a single-node cluster the CLI reported zero rebalances and both Pods remained Ready. Replacement placement is the scheduler's responsibility. |
| R1 · Release workflow | Completed | The parsed workflow pins five Actions, scopes permissions to three jobs and passes the build digest to the attestation job. Local bare-remote tests verified normal and first-beta releases and retries under the operator's branch convention. |

The [Pod operations plan](../../plans/completed/2026-12-05-daybreak-pod-operations.md) and [release plan](../../plans/completed/2026-12-05-daybreak-release.md) record the C1 checks and the scope of the evidence. The combined Go suite passed without cached results. Live publication and inspection of registry artifacts are outside this implementation review.

The repository's pre-commit checks apply to any implementation commit: `make vet`, `make test`, `make lint`, `make vulcheck`, and `make seccheck`.

## Post-merge Daybreak rescan

On 2026-12-06, Daybreak completed a full repository scan of `main` at [`7c607a3`](https://github.com/norseto/k8s-watchdogs/commit/7c607a333003fed725b78df1b7ec8c684d9cae91) (`v0.4.0-alpha.15`). The scan did not report P1 (prefix-only Pod selection), P2 (ReplicaSet ownership), or R1 (mutable release Actions) again. Daybreak records all three original findings as `fixed`.

- Run ID `wfr_18158df388018dbccd9b0e1323be8f426c470ec5a69b3b25f1d1a03412dba302`
- Output ID `wfo_ad41141b2ef62cca37ac1c568438d0073cc8401b8b645b97abc1f149cc173e49`

The rescan reported five findings. The operator chose **Won't Fix** for all five, and each Daybreak record shows that disposition.

| Rescan finding | Daybreak severity | Disposition |
| --- | --- | --- |
| [Git tag expansion in Make build targets](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_fa2a5cffec5870ad864287c28518fa07) | High | Won't Fix |
| [ReplicaSet starvation in `rebalance-pods`](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_e71e6fecc0c64a3f8bdb194b7fa9d1b3) | Medium | Won't Fix |
| [Fallback to the in-cluster identity after a default kubeconfig error](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_4c77569196e03b62b6fca703a72e0d77) | Medium | Won't Fix |
| [Mutable image tag in a deployment with cluster-wide permissions](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_c5f23453e112427b2f2da6522aec08c2) | High | Won't Fix |
| [Developer credentials exposed to an untrusted Dev Container revision](https://chatgpt.com/mcp-app/connector_openai_defense_factory/open_defense_factory#/findings/acf_c037ac149b6d7976427f0b11a9f910b4) | High | Won't Fix |

The cluster deployment and Dev Container records revisit the areas covered by the earlier I1 and D1 decisions. The new `rebalance-pods` finding concerns which ReplicaSets receive a turn under the per-run limit. P2 addressed which Pods a ReplicaSet may evict.

## Authorization and closure

Strategy approval quote: "実行を承認します。実装してください。" (2026-12-05T14:34:17Z)

Planning review result: GO

Outcome approval quote: "それでは、今回の3件を完了として、検証結果を計画に反映してください。" (2026-12-05T16:24:09Z)
