# Incident Response

This document is the public summary of how the Cozystack maintainers respond to
a confirmed security vulnerability or incident. Detailed operational procedures
(contact trees, credential inventories, and step-by-step checklists) are
maintained privately by the maintainers; this page describes the process and
the mechanisms it relies on so that reporters and users know what to expect.

It complements, and does not replace:

- [`SECURITY.md`](../../SECURITY.md) — how to report a vulnerability, response
  commitments, and the disclosure timeline.
- [`CONTRIBUTOR_LADDER.md`](../../CONTRIBUTOR_LADDER.md) — the offboarding
  procedure, including access revocation and credential rotation.

## Who runs it

The maintainers run the whole process: they triage reports, write, review and release the fixes, and publish the advisories, and any maintainer can take any step. They hold the rights it needs on the advisories, on the security mirror, and on the temporary private forks. On `cozystack/cozystack` the `maintainers` team has the `advisory-manager` repository role: the write role plus creating, editing, accepting, closing and publishing security advisories and requesting their CVEs.

## Lifecycle

1. **Intake.** A report arrives through GitHub Private Vulnerability Reporting or
   a private maintainer contact (see `SECURITY.md`). Receipt is acknowledged
   within **3 business days**.
2. **Triage and severity.** The maintainers reproduce the issue and assign a
   CVSS v3.1 severity within **7 business days**. This drives the remediation
   target and disclosure window (see `SECURITY.md` → *Disclosure timeline*).
3. **Containment.** Where an immediate mitigation or workaround exists (a
   configuration change, a policy, or disabling an affected feature), it is
   documented and shared with the reporter and, if warranted, with affected
   adopters under embargo.
4. **Private fix development.** The maintainers develop, review and test the fix in the security mirror, `cozystack/cozystack-security-mirror`, a private repository of the project, as [Developing a fix](#developing-a-fix) describes. The advisory carries the conversation with the reporter. Its temporary private fork is opened only when the reporter or another outside collaborator brings a fix of their own, as [A fix from the reporter](#a-fix-from-the-reporter) describes, and nothing is ever merged from it.
5. **Coordinated release.** On the release day the mirror transfers the fix to `cozystack/cozystack` as ordinary pull requests to `main` and to every line it affects among the supported lines and any line in its rc window, carrying the commits reviewed in the mirror unchanged, and patch releases are cut from the released lines among them, as [Release day](#release-day) describes. The supported lines are those of the *Supported Versions* table in `SECURITY.md`.
6. **Disclosure.** Once the patch releases are out, the patched versions are set on the advisory, and the advisory is published with them and, when applicable, a CVE, after the delay that `SECURITY.md` → *Disclosure timeline* sets, or earlier when the vulnerability is already public or is being exploited. Until then the release notes of a fix developed under embargo say only which component has a security fix, how severe it is, and that users should upgrade. If the coordinated-disclosure window committed in `SECURITY.md` ends first, the advisory is published then, with the mitigations available, unless the reporter agrees to extend the window. Public disclosure follows the outbound channels: GitHub Releases and release notes, the changelog, and the advisory itself. The reporter is credited unless anonymity is requested.
7. **Access and credential hygiene.** If the incident involved a compromised or
   departing maintainer or leaked credential, the access-revocation and
   credential-rotation steps in `CONTRIBUTOR_LADDER.md` are executed (GitHub team
   access, org roles, Actions secrets, registry tokens, and App keys), completed
   within five business days.
8. **Retrospective.** After resolution the maintainers record what happened, the
   root cause, and any follow-up hardening, and open tracking issues for
   preventative work.

## Where the work happens

The process follows the [security release process of the Kubernetes Security Response Committee](https://github.com/kubernetes/committee-security-response/blob/main/security-release-process.md): a fix is developed and reviewed in a private copy of the repository, never merged there, and cherry-picked unchanged into the public repository on the release day.

| Place | Who can see it | What it is for |
| --- | --- | --- |
| The advisory | the maintainers, repository admins, security managers, and the collaborators added to it, which include the reporter of a private report | the report, the conversation with the reporter, severity, the CVE request, affected and patched versions, credits, and the publication |
| The advisory's temporary private fork | the same people | a fix that the reporter or anyone else who is not a maintainer brings; nothing is merged from it |
| The security mirror, `cozystack/cozystack-security-mirror` | the maintainers | the fix pull requests for every branch the fix has to reach, their review and CI, and the tracking issue of each advisory |
| `cozystack/cozystack` | everyone | the release day pull requests, and nothing about the advisory before them |

Access to the mirror is repository-wide, so whoever has it sees every advisory in it. The `maintainers` team has it, and nobody else: anyone who is not a maintainer brings a fix through the advisory's temporary private fork, as [A fix from the reporter](#a-fix-from-the-reporter) describes.

Until the workflows that run the sync, the tracking issues, the transfer and the publication date land in the mirror, the maintainers do those steps by hand, as the mirror's README describes.

### Where this differs from Kubernetes

Kubernetes gives its Private Distributors List each vulnerability that gets a CVE at least 7 days before public disclosure, with patches, mitigations and a proof of concept where it has them, and announces the vulnerability on the day of the patch release. Cozystack does neither. It has no list of its adopters to notify and is not large enough to keep one, so nobody can patch or mitigate before the release, and the release is the first time users can upgrade. The advisory therefore follows the release after the delay that `SECURITY.md` → *Disclosure timeline* sets rather than on the same day, and in between the release notes say that a security fix is in and how severe it is, without the details.

### The advisory's merge button

The advisory offers a *Merge pull request(s)* button for its temporary private fork. It is not used. It merges every open pull request of the fork at once with no CI behind any of them, since none runs in the fork, and GitHub documents neither an API for it nor that the merges land all together or not at all. Each merge lands as a `Merge commit from fork` that names no pull request, a commit the backport batch never takes ([`docs/release/backports.md`](../release/backports.md#what-the-batch-takes)), so nothing ties a line's copy of the fix to the one on `main`. Publishing the advisory then deletes the fork together with its pull requests and their review.

## Developing a fix

### Embargo or not

A critical or high severity fix is developed under embargo, as the rest of this page describes. For a medium severity issue the maintainers decide whether the fix can be developed in the open instead, and a low severity issue is fixed in the open by default, as is one in code that no release carries yet. In the open means an ordinary pull request in `cozystack/cozystack`, written as [What a fix says in public](#what-a-fix-says-in-public) describes, while the security discussion stays in the advisory. Such a fix reaches the release lines the way any fix does, by the rules of [`docs/release/backports.md`](../release/backports.md), with a maintainer override when those rules keep it out. Its release notes list it as an ordinary fix, and the advisory is published once patch releases carry it, after the delay that `SECURITY.md` → *Disclosure timeline* sets. An advisory about code that no release carries has no affected version to publish, and is closed instead.

### What a fix says in public

Everything a fix brings into `cozystack/cozystack` is public from the moment it is pushed, and stays public: its commits, pull requests, branch names, tests and CI logs. A fix is public before its release for as long as the lines take to cut, test and promote it, a day or more, and before its advisory for longer still, so none of it may tell a reader how to use the vulnerability. The diff cannot be hidden, but the text around it can. It is written for the public from the first commit, in the mirror too, because the release day pull requests reuse the mirror's titles and descriptions and the commits keep their messages.

- The title takes the `fix` type, like any other correction of wrong behaviour, and a scope that names the component; `security` and words like it are not a scope. Nothing then marks the fix as security-related before its release notes do.
- A commit message, a pull request description and a code comment say what the code does now and why it is built that way, and not what was possible before: no attacker, entry point or impact, no "anyone can", no exploit input and no default secret, no severity, affected version, advisory or CVE identifier, and no reporter credit. Those belong to the advisory and the tracking issue.
- A test pins the rule with the smallest input that exercises it, and its name says what the code does, not what it stops. A test that reproduces the exploit, such as the proof of concept from the report, stays in the mirror; if the repository needs it, it lands in a pull request of its own after the advisory is published.
- A branch name says what the change does, with no `ghsa`, `cve` or `security` in it.
- Commits and pull requests do not name the advisory, because a link to an unpublished advisory marks the fix as clearly as a title would, and where they need a reference, they refer only to what is public. In the mirror a label ties them to the advisory and its tracking issue, and the advisory links to the public pull requests in its description.

A fix developed in the open follows the same rules, and so does a fix from the reporter, whose own commits keep their author as [A fix from the reporter](#a-fix-from-the-reporter) describes.

### When a vulnerability shows up in public

A vulnerability, or a link to an advisory that is not published, can show up in an issue, a pull request, a review comment or a bot finding. Nobody discusses its impact or the advisory there: whoever sees it tells the maintainers through the private channels in `SECURITY.md`, and the maintainers decide whether the change lands as an ordinary fix, as [Embargo or not](#embargo-or-not) describes, or moves to a private report.

### Syncing the mirror

The mirror keeps `main` and every line the backport batch runs for, the supported lines and any line in its rc window as `backport-batch lines` prints them, as copies of `cozystack/cozystack`. A workflow of the mirror pushes them every hour, when started by hand, and before every transfer, in one atomic push of fast-forwards. It never pushes a tag: a pushed tag runs `tags.yaml` as the tagged commit carries it, and a tag cut before the repository guard below existed carries none, so the mirror would build a release. Nobody else pushes to these branches, and a ruleset of the mirror holds them to that. Nothing is merged in the mirror, so a sync is always a fast-forward. The synced branches are the bases of the fix pull requests: they show each pull request's diff against what `cozystack/cozystack` has now, and whether it still merges.

The mirror's default branch carries only the mirror's own workflows, so the scheduled and manually started workflows of `main` never run there.

A push of the synced branches runs the push workflows they carry, including the `build-release.yaml` of a line cut before the repository guard existed. The sync therefore keeps every workflow of the mirror disabled except the pull request checks of [CI in the mirror](#ci-in-the-mirror), before each push and after it. A workflow the sync brings in for the first time can start once before it is disabled, and finds no registry credentials in the mirror, so it publishes nothing. The guard keeps every job of a workflow that a push or a schedule starts to `cozystack/cozystack`, and `hack/workflow-repo-guard.bats` holds every such workflow to it.

### The pull requests in the mirror

The maintainers open a pull request in the mirror against `main` and against each synced release line the fix has to reach, and label it with the advisory's label. A line the fix is not needed on gets none, and the transfer is told so. How a line's pull request is made is up to them: a pick of the commits on `main`, a port that differs from them, or a fix of its own. The pull request against `main` carries the title the fix will have on `main`, and a line's pull request is titled `[Backport release-X.Y] <title of the fix>`. Titles, descriptions and commits go to `cozystack/cozystack` unchanged, so they are written as [What a fix says in public](#what-a-fix-says-in-public) describes. Review follows the repository's usual rules.

Pull requests in the mirror are never merged there. When the synced base moves and a pull request no longer merges cleanly, its author rebases it in the mirror.

### CI in the mirror

The mirror must not be given the credentials of the public image registry. Pull request CI pushes every image it builds and the packages artifact, which carries the full chart tree, to that registry, and the registry is anonymously readable, tag listing included, so a run in the mirror would publish the fix before the release. Until pull request CI can push to a private registry instead, a run in the mirror is red by design for any code change: `Build` and `Build Talos`, when they are selected, fail at the registry login and leave `Finalize` skipped, `Finalize` fails there itself when neither is selected, and E2E never starts. What must be green, and what a transfer checks, is `Plan build`, `Unit & controller tests` and `Values injection check` in the `Pull Request` workflow, and `pre-commit` and `Commit trailers` in `Pre-Commit Checks`, each where the workflows of the pull request's base branch have that job.

CodeQL needs reading with care: code scanning on a private repository needs a GitHub Code Security license, so without one it fails in the mirror for a reason unrelated to the fix. CodeQL runs on the release day, on the pull request against `main`. E2E runs there too, and on each line in the `rc-e2e` gate of the next release candidate cut from it.

## A fix from the reporter

The reporter of a vulnerability reported through private vulnerability reporting is a collaborator on the advisory and can open its temporary private fork; for anyone else a maintainer opens it. When they, or anyone else who is not a maintainer and whom a maintainer adds to the advisory, want to bring a fix, they push it to the fork and open a pull request against `main` there. That pull request is where the maintainers review it with them, since the fork is the only place the reporter and the maintainers share.

Nothing runs in the fork: GitHub gives a temporary private fork no CI and lets no integration reach it. Before the branch goes anywhere else, a maintainer reads all of it, changes under `.github/` included, since pushing a branch runs the push workflows it carries before any pull request exists. Pull request CI in the mirror runs on the mirror's own branches, with the mirror's secrets and on the project's self-hosted runners, so pushing an outside branch there runs outside code with both. `cozystack/cozystack` keeps credentials away from a fork's pull request by splitting its workflows; in the mirror, that reading is the only thing that does. Once it is read, the maintainer pushes the branch to the mirror unchanged, opens the pull request there as above, and posts the result of each run on the pull request in the fork, since the reporter has no access to the mirror. The ports to the release lines are the maintainers' work.

Every commit needs its author's own `Signed-off-by`, which the DCO check requires on `main` and which nobody can add on the author's behalf, so ask for it before the review starts. The commits keep their author through every pick, and the advisory credits the reporter as `remediation_developer` as well as `reporter`. Those commits show the author's name and email in public history, so a reporter who asked to stay anonymous agrees on how their patch is attributed before it is taken.

Before the advisory is published, the pull request in the fork is closed with links to the public pull requests, because publishing deletes the fork.

## Release day

The maintainers pick the day, a weekday other than Friday.

1. Check that every line can be cut that day: its open batch pull request, if there is one, is merged, and `./backport-batch check --line <line> --cut` exits 0. From step 2 on the fix is public, and a release that stalls after that leaves it public with nothing to upgrade to.
2. A maintainer writes `/transfer` on the tracking issue. The mirror syncs its branches, then checks that `main` and every synced release line have exactly one open pull request with the advisory's label, except the lines the command names as not needing the fix (`/transfer --skip release-1.7`), so that a forgotten port stops the transfer. It checks that each of them is approved, with the checks of [CI in the mirror](#ci-in-the-mirror) passing on its head and merging cleanly into the synced base, and that `cozystack/cozystack` has no branch of its name. When a check fails, it lists what failed on the issue and transfers nothing; the maintainers fix it in the mirror and write `/transfer` again. When all pass, it pushes the head of each pull request to `cozystack/cozystack` under the same branch name, so the commits keep their hashes, opens a pull request there with the same title and description, labels the one against `main` `backport/skip`, and lists the pairs and the skipped lines on the issue. The lines get the fix through their own pull requests, and the label keeps the backport batch from picking it again and `backport-batch check` from asking for it ([`docs/release/backports.md`](../release/backports.md#maintainer-overrides)).
3. Merge each line's pull request once it is approved and its checks other than E2E have passed on it: `release-*` requires none, and the mirror ran them on the line as it was before step 1. Its E2E is not waited for: the next release candidate cut from the line runs E2E in its `rc-e2e` gate before anything is promoted.
4. Merge the pull request against `main` with a merge commit once its required checks pass. Once the synced branches carry a pull request's commits, GitHub shows the mirror's pull request as merged; a squash or a rebase merge gives the commits new hashes, and the sync then closes the mirror's pull request with a link to its public pair.
5. Cut a patch release from each line that has a stable release, as [`docs/release/patch-releases.md`](../release/patch-releases.md) describes. A line still in its rc window has none to patch: its next rc carries the fix ([`docs/release/release-candidates.md`](../release/release-candidates.md)). The release notes name the component and the severity of the fix and ask users to upgrade, with no details of the vulnerability. The fix carries a `fix` title like any other, so the maintainer who cuts the release writes that entry into the *Security* section.
6. Once the releases are out, set the patched versions on the advisory, link the public pull requests in its description, and close the pull request in the temporary private fork, if there is one, with links to the public ones. Once every line with a stable release has a patch release that carries the fix, the mirror writes into the tracking issue those versions and the date the advisory is to be published, after the delay that `SECURITY.md` → *Disclosure timeline* sets, and labels the issue `ready-to-disclose`.
7. Publish the advisory on that date.

## Tracking an advisory

Each draft advisory has a tracking issue in the security mirror. A workflow of the mirror opens it once the report is accepted, which turns a privately reported advisory from triage into a draft, with the advisory's summary as its title, a link to the advisory, and a label for the advisory, and keeps the title and the link in step with the advisory. Its first comment is the advisory's description as it is then, the report, because the advisory's own description is rewritten for publication. Nothing else is copied, and nothing goes from the issue back to the advisory: the advisory stays the channel with the reporter and holds its own text, severity, CVE, affected and patched versions and credits.

The issue is where the maintainers discuss the advisory and its fix, read only by people with access to the mirror. Its description links the advisory, the fix pull requests carry its label, and the transfer adds the public pull requests next to the mirror's. Once the releases are out, the mirror adds the versions that carry the fix and the date the advisory is to be published. The issue is closed when the advisory is published, and as not planned when the advisory is closed.

A `state/` label shows where the advisory is:

- `state/not-started`: nobody works on the fix yet; a maintainer takes it by assigning themselves.
- `state/in-progress`: someone is assigned and no fix pull request is open yet.
- `state/in-review`: the fix pull requests are open in the mirror.
- `state/transferred`: the fix pull requests are open in `cozystack/cozystack`.
- `state/ready-to-disclose`: the releases with the fix are out and the advisory waits for its publication date.

The advisory itself shows the same state: a draft whose patched versions are set for every affected range has its fix released and waits for publication. These drafts are listed with:

```bash
gh api --paginate 'repos/cozystack/cozystack/security-advisories?state=draft&per_page=100' \
  --jq '.[] | select((.vulnerabilities | length) > 0 and all(.vulnerabilities[]; (.patched_versions // "") != "")) | .ghsa_id'
```

## Severity and timelines

Severity classification (CVSS v3.1) and the target remediation and disclosure
timelines are defined once, authoritatively, in
[`SECURITY.md`](../../SECURITY.md) → *Disclosure timeline*. They are not
duplicated here to avoid drift.
