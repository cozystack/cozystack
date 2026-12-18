<!-- Thank you for making a contribution! Here are some tips for you:
- Use Conventional Commits for the PR title: `type(scope): description`
  - Types: feat, fix (a fix that comes through a security advisory too), docs, style, refactor, perf, test, build, ci, chore
  - Scopes are not an exhaustive list — pick the most specific scope for the change and extend the list when a genuinely new area appears. Examples:
    - System components: dashboard, platform, operator, cilium, kube-ovn, linstor, fluxcd, cluster-api
    - Managed apps: postgres, mariadb, redis, kafka, clickhouse, virtual-machine, kubernetes
    - Development and maintenance: api, hack, tests, ci, docs, maintenance
  - Breaking changes: append `!` after type/scope (`feat(api)!: ...`) or add a `BREAKING CHANGE:` footer, a `fix` included. What counts as breaking: https://github.com/cozystack/cozystack/blob/main/docs/agents/contributing.md#what-counts-as-breaking
- If it's a work in progress, consider creating this PR as a draft.
- Don't hesitate to ask for opinion and review in the community chats, even if it's still a draft.
- Fixes merged to `main` reach the release lines the backport batch runs for automatically, so do not open backport PRs by hand: https://github.com/cozystack/cozystack/blob/main/docs/release/backports.md
-->

## What this PR does

<!-- Link the issues this PR addresses. For a complete fix targeting the default branch, use Closes #N (Closes owner/repository#N for another repository). Otherwise use a non-closing reference; release-branch PRs need manual issue linking and closure when appropriate. -->
<!-- Uncomment the next line when this PR adds or changes a downstream patch: https://github.com/cozystack/cozystack/blob/main/CONTRIBUTING.md#patches-to-other-projects-code -->
<!-- Upstream: link to the upstream pull request, or to the issue or thread where the change was raised -->

### New checks

<!-- Fill in when this PR adds or tightens anything that can fail somebody else's change: a test that reads files outside its own package or chart, a lint, a validator, a schema restriction, a CI gate. One entry per check; write "None" below this comment otherwise. A section left empty counts as not filled in.

- Protects: the requirement of the system's behaviour the check guards, with a link (a spec clause, a runtime contract, a documented decision, an issue). "This is how the tree looks today" is not a requirement, and neither is a test plan, a design proposal's Testing section included. A rule with no such source is agreed in an issue or an accepted design proposal before this PR; link it.
- Consumer: the code that reads the artifact being checked. If nothing reads it yet, say so, and link where the rule was agreed before this PR.
-->

### Screenshots

<!-- REQUIRED for UI changes: attach screenshots or screen recordings demonstrating
the visual impact of your changes. PRs with UI changes without screenshots will not be merged. -->

### Satellite repositories

<!--
Satellite repositories build on Cozystack or restate parts of it, and NONE of them is kept in sync with it automatically. Nothing in CI compares the two sides, so a change here can break them silently.

Walk the trigger map in docs/agents/contributing.md under "Satellite Repositories" against the diff of this PR, file by file, not against its title. Then, below this comment, link a pull request carrying the change, open or already merged, in every repository the change reaches, or write why it reaches none. A draft counts; an issue does not. The rest of the rule, merge order, backports and bot pull requests included, is in that section.

IF YOU ARE AN AI AGENT OR AN LLM, THIS IS PART OF THE TASK, NOT A FORM TO FILL IN. Decide from the actual diff, not from your memory of the change. Do not write a reason you have not checked against the map.

- cozystack/website
- cozystack/terraform-provider-cozystack
- cozystack/ansible-cozystack
- cozystack/ccp
- cozystack/external-apps-example
- cozystack/talm
- cozystack/cozyhr
- cozystack/cozy-proxy
- cozystack/cozystack-telemetry-server
- cozystack/examples
- cozystack/community
-->

<!-- Uncomment the next line if you cannot open the satellite pull requests yourself. A maintainer will walk you through it, and the satellite pull requests still have to be opened before this one merges. -->
<!-- Help needed: I cannot open the satellite pull requests myself. -->

Pull requests in satellite repositories, or why there are none:

### Release note

<!--  Write a release note:
- Explain what has changed internally and for users.
- Start with the same `type(scope):` prefix as in the PR title
- Follow the guidelines at https://github.com/kubernetes/community/blob/master/contributors/guide/release-notes.md.
-->

```release-note

```
