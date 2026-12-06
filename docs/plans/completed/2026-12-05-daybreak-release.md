---
title: Pin release Actions and isolate publication permissions
status: completed
review_status: approved
template_version: 3.1.0
skill_version: 2.1.1
created_at: 2026-12-05T14:34:17Z
---

# Pin release Actions and isolate publication permissions

Parent: [Daybreak remediation strategy](../../strategies/completed/2026-12-05-daybreak-remediation.md), workstream B.

| ID | Authority | Required outcome |
| --- | --- | --- |
| R1 | U | Use reviewed immutable external Actions in the release workflow and scope publication permissions to their consumers. |
| C1 | R | Preserve the version-change trigger, release refs, image name, platforms, build version and attestation for the published index. |

## Scope and procedure

At `ffe6af6`, one job in `.github/workflows/tag-release.yaml` checks out, pushes refs with `hack/tag-release.sh`, builds the image and attests its digest. Verify the five official Action commits in the parent, their inputs, runtime and delegated actions. Resolve mutable delegation before adoption. Stop on an unverified commit. Separate ref publication, Docker Hub build/push and attestation jobs. Pass tag, Git version and index digest through job outputs. Keep the tagging script unless preserving its contract requires an edit. Actual publication belongs to the separately authorized release process.

## Acceptance and evidence

Parse the workflow and check trigger, complete SHA pins, job dependencies, permissions, checkout credential scope, and the flow of version and digest. Exercise the real tag script against a local bare remote for release, first beta and repeat. Review actual changes against R1 and C1. On the next authorized release, verify the refs, both image platforms, and provenance for the same index digest.

Observed evidence: the workflow pins all five upstream commits listed in the parent. The upstream provenance wrapper pins both delegated Actions. The parsed workflow restricts repository writes to tagging, gives the build read-only checkout, and gives the attestation job OIDC and attestation writes. Both registry jobs authenticate to Docker Hub. The published index digest flows directly from the build output to the attestation subject. The workflow and both tagging scripts passed local syntax and contract checks using yq, jq and Bash; actionlint was unavailable.

Temporary bare-remote tests exercised a stable release, first beta, fresh shallow-checkout retry, an existing tag on another commit, an advanced release branch and recovery from a partially published first beta. The script rejects a conflicting tag, preserves an existing release branch and checks the remote tag before creating a missing branch on retry.

## Verification outcome

**R1 and C1 passed for the approved release workflow.** The final review parsed all five full SHA pins, the three jobs' permissions, the `linux/amd64,linux/arm64` build and the handoff from `steps.build.outputs.digest` to the attestation subject. It also verified the tag and branch behavior above using a local bare remote and a fresh shallow checkout.

The operator confirmed that `CURRENT_VERSION` follows the current branch. In a fixture with a deliberately divergent same-named remote branch, the first beta run failed after pushing the tag and the retry exited successfully. That fixture falls outside the agreed branch convention. Detection of divergent remote history was outside the acceptance criteria.

On an authorized release, the release operator can verify the platforms of the published index and compare its digest with the attestation. This implementation review exercised the configured digest handoff locally. It did not publish an image.

The [post-merge Daybreak rescan](../../strategies/completed/2026-12-05-daybreak-remediation.md#post-merge-daybreak-rescan) did not report R1 again. Daybreak marks R1 as `fixed`. The operator accepted the separate finding about Git tag expansion in Make build targets as **Won't Fix**.

## Authorization and closure

Implementation approval quote: "実行を承認します。実装してください。" (2026-12-05T14:34:17Z)

Planning review result: GO

Outcome approval quote: "それでは、今回の3件を完了として、検証結果を計画に反映してください。" (2026-12-05T16:24:09Z)
