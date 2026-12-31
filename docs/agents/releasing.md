# Release Process

This document provides instructions for AI agents on how to handle release-related tasks.

## When to Use

Follow these instructions when the user asks to:
- Create a new release
- Prepare a release
- Tag a release
- Perform release-related tasks

## Instructions

For detailed release process instructions, follow the steps documented in the pages under `docs/release/`, starting from their index:

**[docs/release.md](../release.md)**

## Quick Reference

The release process is promotion-based — a stable release is a renamed release-candidate, never a hand-cut tag or a rebuild. At a high level it involves:
1. Refreshing the engine versions the applications offer, and for a minor deprecating and removing engine lines, before the first rc; checking the line's engine versions before every rc cut from `release-X.Y` (both in the [pre-release checklist](../release/pre-release-checklist.md)); then cutting a release candidate (`Cut Pre-release Tag` workflow) and watching its mandatory full E2E.
2. Promoting the rc (`Promote RC` workflow), which generates the changelog, opens the parked `cozystack/website` docs PR, and opens the promote PR.
3. Reviewing and merging the promote PR (no squash-merge).
4. Finalize on merge (CI cuts the write-once tag, retags the rc images to stable by digest, publishes the stable chart, and last publishes the release from the merged release notes, or the changelog when there are none).
5. Merging the parked website docs PR once the release is published.

All detailed steps, workflows, and failure modes are documented in the pages under `docs/release/`, one per topic, and `docs/release.md` links each of them.

What a patch release carries is decided by the rules in [`docs/release/backports.md`](../release/backports.md), not per pull request: fixes reach the release lines through the backport batch, and nobody labels or opens a backport. For a patch release, or any rc cut from a `release-X.Y` branch, check the branch before tagging with `./backport-batch check --line release-X.Y --cut`, installed at the release-tools version [`backport-batch.yaml`](../../.github/workflows/backport-batch.yaml) pins, with `api-gate` built from `main`, as [its README](https://github.com/cozystack/release-tools/blob/main/cmd/backport-batch/README.md#usage) describes. It exits 1 while a pull request the rules take is not on the line, including one that is only on the open batch pull request, which the cut would not carry, and prints the URLs; what the batch deferred prints as warnings. Once it exits 0, the line also has to pass [Before every rc cut from a release line](../release/pre-release-checklist.md#before-every-rc-cut-from-a-release-line). See [`cmd/backport-batch/README.md`](https://github.com/cozystack/release-tools/blob/main/cmd/backport-batch/README.md) and [Cherry-pick triage before a patch](https://github.com/cozystack/release-tools/blob/main/docs/backport-mechanics.md#cherry-pick-triage-before-a-patch). Do not report a branch as ready to cut on the strength of a list of merged pull requests or of the batch pull request's description — they list what merged or was picked, not what arrived.

