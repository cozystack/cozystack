## Pre-release verification checklist

Run each part at the point its heading names. Each item is here because something has shipped without it and broken users.

### Before merging the promote PR

- [ ] **The published rc passed mandatory full E2E.** Confirm the promote PR says `✅ RC full e2e was verified`; the normal promote PR itself runs no E2E. Add `full-e2e` manually only when a repeat is required, and treat a ⚠️ bypass line as an explicit release-risk decision.
- [ ] **Upgrade from the previous patch** (`vX.Y.(Z-1)`) on a real cluster, for a patch release. `helm upgrade` succeeds, all HelmReleases reach Ready, no CRD schema rejections.
- [ ] **Upgrade from the previous minor** (its newest patch, `vX.(Y-1).*`) for a minor release. Same assertions.
- [ ] **At least one tenant with `publishing.ingressName != tenant-root`** and a real Let's Encrypt-staging cert issuance.
- [ ] **Apply-mutate-reapply** on the kubernetes umbrella HelmRelease (catches second-reconcile bugs).
- [ ] **For every CRD-source bump** (kubevirt, cert-manager, flux, cilium, kamaji): `helm template | kubectl apply --dry-run=server` against the freshly-installed CRDs.
- [ ] **For every flux / helm-controller / kubevirt-operator / cert-manager bump:** paste the upstream breaking-changes section of the bump's CHANGELOG into the PR body before merge.
- [ ] **The promote PR carries `docs/changelogs/vX.Y.Z.md` and it was verified** per [Changelog pre-publish verification](./changelogs.md#changelog-pre-publish-verification). Finalize publishes this file as the release body, so verifying it before merge is verifying the release notes.
- [ ] **The `cozystack/website` docs PR stays parked until publish.** Promotion opens it early; merging it before the GitHub release for `vX.Y.Z` is live 404s the new version's docs and API links. Merge it right after finalize publishes the release (regular-release step 6, patch step 7).

### After merging the promote PR

- [ ] **Watch `pull-requests-release.yaml::Finalize Release`.** If it fails on `Draft release for v... not found` while the release is still a draft, nothing has been written to the registry yet, so undrafting the release by hand would publish it without its stable images and chart. If the release is already published, this is a re-run after `Publish draft release` failed past the undraft: the images and the chart went out in the earlier attempt, so only check that `latest` sits on the newest stable (`gh release edit <tag> --latest`). Fix the cause and re-run the failed job; a re-run uses the same workflow file, so for a workflow regression run `hack/promote-retag.sh` and push the stable chart by hand first (the commands are the `Retag rc images to stable` and `Publish stable cozy-installer chart` steps), then undraft. If the step lost its `github-token` again, file the workflow regression: it lists releases with the CI app token, and while it ran without it, until `7d2fe2f7`, the lookup found no draft on any release.
