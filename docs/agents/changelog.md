# Changelog generation

Use the [release-tools generator](https://github.com/cozystack/release-tools#generate-a-changelog-locally) and its [instructions](https://github.com/cozystack/release-tools/blob/main/docs/changelog.md). Use the revision pinned in [changelog-generate.yaml](../../.github/workflows/changelog-generate.yaml) for the scripts and the prompt. Read [the release checks](../release/changelogs.md) before publishing.

1. Work in a full checkout with tags. Check out the release-candidate tag being promoted or the stable tag for a backstop run. Leave any existing changelog intact.
2. Set `RELEASE_TOOLS` to a checkout of the pinned revision. Run the generator from the Cozystack root. Pass the stable version without its leading `v` and the checked-out tag including its `v`.

```bash
python3 "$RELEASE_TOOLS/hack/generate-changelog.py" 1.8.1 v1.8.1-rc.1
```

3. Check the exit status before using the draft. A failed review can leave a complete-looking file. Check the release range, upgrade instructions and references in `docs/changelogs/v1.8.1.md`. The caller handles commits and publication.

Only changes in cozystack/cozystack enter the inventory. Dependency updates appear when this repository updates its pins.

The RC and stable tag workflows read the Actions repository variables `CHANGELOG_MODEL` and `CHANGELOG_REASONING_EFFORT` (defaults `claude-opus-5.6` and `high`). Set `CHANGELOG_REVIEW_MODEL` or `CHANGELOG_REVIEW_REASONING_EFFORT` to override either setting for review and rechecks. The same names work as local environment variables.

When generation runs, download `changelog-debug-vX.Y.Z` from the job artifacts within seven days to inspect the inventory, prompts, draft, review findings, revisions and timings. Only a successful run includes `final.md`. Promotion and RC staging consume the separate `changelog-vX.Y.Z` artifact. For a local run, pass `--debug-dir` with a new directory path.

