## Cleanup after release

- The `release-X.Y.Z` branch is deleted by GitHub when its PR merges. The `release-X.Y` maintenance branch is created by `cut-prerelease.yaml` at the rc freeze (create-only, never force-moved) and fast-forwarded afterwards by `pull-requests-release.yaml::Ensure maintenance branch`.
- The draft release is published by the same workflow.
- The release body is set by finalize at publication from `docs/releasenotes/vX.Y.Z.md`, or from `docs/changelogs/vX.Y.Z.md` when the release has no release notes. Afterwards, `update-releasenotes.yaml` re-syncs the body from the same choice of file on any push to `main` that touches either — so edits to it land on the release page the next time `main` moves.
- Local cleanup: remove your worktree (`git worktree remove`) and prune merged release branches.
