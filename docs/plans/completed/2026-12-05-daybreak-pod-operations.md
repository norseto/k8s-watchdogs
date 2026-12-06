---
title: Verify workload membership before evicting Pods
status: completed
review_status: approved
template_version: 3.1.0
skill_version: 2.1.1
created_at: 2026-12-05T14:34:17Z
---

# Verify workload membership before evicting Pods

Parent: [Daybreak remediation strategy](../../strategies/completed/2026-12-05-daybreak-remediation.md), workstream A.

| ID | Authority | Required outcome |
| --- | --- | --- |
| P1 | U | Resolve the namespace and existing prefix to exactly one operator-selected Deployment, ReplicaSet, StatefulSet or DaemonSet. Only verified Ready, Running members matching the prefix can meet the minimum or be evicted. |
| P2 | U | Only verified members of the live target ReplicaSet influence rebalance decisions. Revalidate before eviction. |
| C1 | R | Preserve start-time ordering, readiness, rate and rollout limits, and the other commands. |

## Scope and procedure

1. Implement and exercise the shared UID/resourceVersion-bound eviction operation and corresponding RBAC. This is independent of the source of membership evidence.
2. Bind namespace and prefix to a single explicit operator argument, such as `--workload Deployment/web`, in delete-oldest. Reject absent, invalid and repeated bindings. Rebalance continues to select live ReplicaSets automatically. Assess membership from live controller references, UIDs and selectors for both commands. Creator provenance is immaterial under the approved operator contract.
3. Implement live controller identity and selector verification in the affected `pkg/kube` files. Verify Pod to ReplicaSet to Deployment ancestry where applicable. Exclude unsupported and unverified Pods before counting or ordering. Re-read the grounds for mutation, including desired and Ready replica counts in `internal/rebalancer`.
4. Use the shared eviction operation in both commands. Honor PDB and conflict errors. Update the command usage in `README.md` and the affected package tests.

## Acceptance and evidence

Run `go test ./internal/cmd/delete-oldest ./internal/cmd/rebalance-pods ./internal/rebalancer ./pkg/kube` against the combined changes. Check the observed eviction request or absence of mutation for zero/one/multiple target matches, four supported kinds, unrelated and unverifiable Pods, minimum and oldest-by-start-time selection, rollout and rate limits and changes to Pod or workload state. Test real RBAC, membership controls and PDB rejection in a disposable API server. Preserve direct delete permissions required by other commands.

Observed evidence: all four baseline packages passed at `ffe6af6`. The same four packages passed after step 1. HTTP transport tests exercised the shared operation with client-go. They verified the policy/v1 eviction body, Pod identity and resourceVersion preconditions, zero requests on missing identity, and a single failed request on HTTP 409 or HTTP 429 with Retry-After.

A disposable Kubernetes v1.37.0 API server accepted the updated role (Git blob `c9217c4`). An impersonated test ServiceAccount had create permission on the eviction subresource. With a Ready test Pod, the server returned 429 for a PDB allowing zero disruptions and 201 after the PDB allowed a disruption. This exercised the API separately from the application command paths.

On cleanup of the first test cluster, kind removed the node but attempted to lock the default kubeconfig after the dedicated path was omitted from the delete command. The read-only filesystem rejected the lock. The node and the dedicated temporary configuration were confirmed removed.

The integrated command tests exercise the four supported workload kinds, command-line bindings, minimum threshold, Pod start-time order and ties, owner and selector mismatches, unavailable controller reads, workload or Pod replacement, changed desired and Ready counts, rolling updates, node changes, rebalance rate and the number of operations reported after a PDB rejection. The original four-package test command, `make test` (including vet), `make lint`, `make vulcheck` and `make seccheck` passed. Initial environment process limits required serialized runs during validation.

With the built CLI against a disposable single-node cluster, delete-oldest evicted a member of Deployment/web and its controller created a replacement. With one web Pod and three web-sibling Pods, a minimum of two blocked eviction. With two Ready web Pods and a PDB requiring both, eviction was denied and both Pod UIDs remained. On one node, rebalance-pods reported zero rebalanced ReplicaSets out of one, and both Pods kept their UIDs and remained Ready. Positive multi-node rebalance behavior was verified by HTTP client tests. A three-node attempt exceeded the environment's process limit before the test Pods could start. The existing logger printed a flag parsing warning for the hidden, valid `--kubeconfig` flag. The CLI tests used the explicitly selected disposable cluster.

## Verification outcome

- **P1 and C1 passed.** Only Ready, Running members of the single specified workload contributed to the minimum and oldest-by-start-time selection. The disposable-cluster checks confirmed eviction of a target member, exclusion of the sibling workload, and refusal when its PDB allowed zero disruptions.
- **P2 and C1 passed.** The command verified ReplicaSet membership, rechecked Pod identity, readiness, replica counts and placement imbalance, and respected the rollout, rate and PDB limits. The scheduler chooses placement for a replacement Pod later. Two additional HTTP fixtures each observed an eviction request when the candidate filter overlooked a required node-name field or the combined CPU requests of two containers. These observations describe the filter's limits. Guaranteeing a destination was outside the approved eviction contract.

The final implementation review ran `go test -p 1 -count=1 ./...` successfully against the combined working tree based on `ffe6af6`.

The [post-merge Daybreak rescan](../../strategies/completed/2026-12-05-daybreak-remediation.md#post-merge-daybreak-rescan) did not report P1 or P2 again. Daybreak marks both as `fixed`. The operator accepted the separate ReplicaSet starvation finding as **Won't Fix**.

## Authorization and closure

Implementation approval quote: "実行を承認します。実装してください。" (2026-12-05T14:34:17Z)

Planning review result: GO. The operator clarified “運用管理用途なので、誰のものであろうと構わない。” and specifically approved the target flag and live controller/selector agreement: “はい。所属情報を誰が設定したかの追加証明は不要です。” (2026-12-05T14:47Z).

Both commands send UID and resourceVersion on each eviction. Kubernetes v1.33 has a [server-side exception](https://github.com/kubernetes/kubernetes/blob/v1.33.0/pkg/registry/core/pod/storage/eviction.go#L217-L275) that can replace the supplied resourceVersion if the Pod has become unready under some PDB conditions.

Outcome approval quote: "それでは、今回の3件を完了として、検証結果を計画に反映してください。" (2026-12-05T16:24:09Z)
