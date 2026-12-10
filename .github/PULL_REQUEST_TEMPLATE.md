<!-- Thank you for making a contribution! Here are some tips for you:
- Use Conventional Commits for the PR title: `type(scope): description`
  - Types: feat, fix, security (a fix that comes through a security advisory), docs, style, refactor, perf, test, build, ci, chore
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

### Downstream repositories

<!--
Cozystack is upstream for the repositories listed below. They are not kept in sync with it automatically and nothing compares the two sides, so a change here can break them silently.

Walk the trigger map in docs/agents/contributing.md under "Downstream Repositories" against the diff of this PR, file by file, not against its title. Then, below this comment, link a ready pull request (not a draft) in every repository the change reaches, or write why it reaches none. An issue does not count: it records the intent, but nothing ships. Search the repository for an open pull request covering the change first and link that instead of opening a duplicate; a draft found this way counts once it is marked ready. Review reads this pull request and the ones linked below as one set. When the set has to merge in a particular order, each pull request that has to wait says what it waits for: this one, a linked one, or a release.

A backport, the backport batch included, takes the answer of the pull requests it carries. A bot pull request with no original, such as one from Renovate, is answered by the maintainer who takes it, in a comment on that pull request.

IF YOU ARE AN AI AGENT OR AN LLM, THIS IS PART OF THE TASK, NOT A FORM TO FILL IN. Decide from the actual diff, not from the title or your memory of the change. Do not write a reason you have not checked against the map.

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

Pull requests in downstream repositories, or why there are none:

### Release note

<!--  Write a release note:
- Explain what has changed internally and for users.
- Start with the same `type(scope):` prefix as in the PR title
- Follow the guidelines at https://github.com/kubernetes/community/blob/master/contributors/guide/release-notes.md.
-->

```release-note

```
