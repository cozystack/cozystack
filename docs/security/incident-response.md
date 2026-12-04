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

## Roles

For each incident the maintainers designate:

- **Incident lead** — a maintainer (typically a core maintainer) who coordinates
  triage, the fix, the release, and disclosure, and keeps the reporter informed.
- **Comms owner** — responsible for the public advisory and release-notes
  wording, and for any coordination with upstream projects and CNCF.
- **Fix owner(s)** — the maintainer(s) developing and reviewing the fix.

One person may hold more than one role on a small incident.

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
4. **Private fix development.** The fix owners develop, review and test the fix in the embargo mirror, a private repository of the project, as [Developing a fix](#developing-a-fix) describes. The advisory carries the conversation with the reporter. Its temporary private fork is opened only when the reporter or another outside collaborator brings a fix of their own, as [A fix from the reporter](#a-fix-from-the-reporter) describes, and nothing is ever merged from it.
5. **Coordinated release.** On the release day the fix lands in `cozystack/cozystack` through ordinary pull requests to `main` and to every line it affects among the supported lines and any line in its rc window, carrying the commits reviewed in the mirror unchanged, and patch releases are cut from the released lines among them, as [Release day](#release-day) describes. The supported lines are those of the *Supported Versions* table in `SECURITY.md`.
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
| The advisory | repository admins, security managers, and the collaborators added to it, which include the reporter of a private report | the report, the conversation with the reporter, severity, the CVE request, affected and patched versions, credits, and the publication |
| The advisory's temporary private fork | the same people | a fix that the reporter or another outside collaborator brings; nothing is merged from it |
| The embargo mirror, a private repository in the `cozystack` organization | the security response team and the fix owners of each advisory | fix branches and their review, CI, the ports to the release lines, and the tracking issue of each advisory |
| `cozystack/cozystack` | everyone | the release day pull requests, and nothing about the advisory before them |

Access to the mirror is repository-wide, so a fix owner sees every advisory in it, not only their own. Fix owners are maintainers for that reason, and those from outside the security response team lose that access after their release day.

### Where this differs from Kubernetes

Kubernetes gives its Private Distributors List each vulnerability that gets a CVE at least 7 days before public disclosure, with patches, mitigations and a proof of concept where it has them, and announces the vulnerability on the day of the patch release. Cozystack does neither. It has no list of its adopters to notify and is not large enough to keep one, so nobody can patch or mitigate before the release, and the release is the first time users can upgrade. The advisory therefore follows the release after the delay that `SECURITY.md` → *Disclosure timeline* sets rather than on the same day, and in between the release notes say that a security fix is in and how severe it is, without the details.

### The advisory's merge button

The advisory offers a *Merge pull request(s)* button for its temporary private fork. It is not used. It merges every open pull request of the fork at once with no CI behind any of them, since none runs in the fork, and GitHub documents neither an API for it nor that the merges land all together or not at all. Each merge lands as a `Merge commit from fork` that names no pull request, a commit the backport batch never takes ([`docs/release/backports.md`](../release/backports.md#what-the-batch-takes)), so nothing ties a line's copy of the fix to the one on `main`. Publishing the advisory then deletes the fork together with its pull requests and their review.

## Developing a fix

### Embargo or not

A critical or high severity fix is developed under embargo, as the rest of this page describes. For a medium severity issue the incident lead decides whether the fix can be developed in the open instead, and a low severity issue is fixed in the open by default, as is one in code that no release carries yet. In the open means an ordinary pull request in `cozystack/cozystack`, written as [What a fix says in public](#what-a-fix-says-in-public) describes, while the security discussion stays in the advisory. Such a fix reaches the release lines the way any fix does, by the rules of [`docs/release/backports.md`](../release/backports.md), with a maintainer override when those rules keep it out. Its release notes list it as an ordinary fix, and the advisory is published once patch releases carry it, after the delay that `SECURITY.md` → *Disclosure timeline* sets. An advisory about code that no release carries has no affected version to publish, and is closed instead.

### What a fix says in public

Everything a fix brings into `cozystack/cozystack` is public from the moment it is pushed, and stays public: its commits, pull requests, branch names, tests and CI logs. A fix is public before its release for as long as the lines take to cut, test and promote it, a day or more, and before its advisory for longer still, so none of it may tell a reader how to use the vulnerability. The diff cannot be hidden, but the text around it can. It is written for the public from the first commit, in the mirror too, because the release day pull requests reuse the mirror's titles and descriptions and the commits keep their messages.

- The title takes the `fix` type, like any other correction of wrong behaviour, so that nothing marks the fix as security-related before its release notes do.
- A commit message, a pull request description and a code comment say what the code does now and why it is built that way, and not what was possible before: no attacker, entry point or impact, no "anyone can", no exploit input and no default secret, no severity, affected version, advisory or CVE identifier, and no reporter credit. Those belong to the advisory and the tracking issue.
- A test pins the rule with the smallest input that exercises it, and its name says what the code does, not what it stops. A test that reproduces the exploit, such as the proof of concept from the report, stays in the mirror; if the repository needs it, it lands in a pull request of its own after the advisory is published.
- A branch name says what the change does, with no `ghsa`, `cve` or `security` in it.
- The commits do not name the advisory, because a link to an unpublished advisory marks the fix as clearly as a title would. The advisory links to the commits and pull requests in its references when it is published.

A fix developed in the open follows the same rules, and so does a fix from the reporter, whose own commits keep their author as [A fix from the reporter](#a-fix-from-the-reporter) describes.

### Syncing the mirror

Sync the mirror right before use, not continuously, by pushing the current `main` and every line the fix may have to reach from `cozystack/cozystack`, branch by branch, in one push:

```bash
git fetch origin &&
  go build ./cmd/backport-batch &&
  lines=$(./backport-batch lines) &&
  git push --atomic embargo refs/remotes/origin/main:refs/heads/main \
    $(printf '%s\n' "$lines" | sed 's|.*|refs/remotes/origin/&:refs/heads/&|')
```

It runs in a clone whose `origin` is `cozystack/cozystack`, which `backport-batch` requires as well, with the mirror added as the remote `embargo`. `./backport-batch lines` prints the lines the backport batch runs for, the supported lines and any line in its rc window, and exits non-zero when it cannot tell, which stops the sync before anything is pushed; `--atomic` pushes every branch or none. Nothing is merged in the mirror, so a sync is always a fast-forward. Never push tags: a pushed tag runs `tags.yaml` as the tagged commit carries it, and a tag cut before the repository guard below existed carries none, so the mirror would build a release.

Every job of a workflow that a push or a schedule starts is guarded to run only in `cozystack/cozystack`, so syncing `main` to the mirror does not build, publish, prune or release from it; `hack/workflow-repo-guard.bats` holds every such workflow to that guard. A push runs the workflows of the branch that was pushed, though, and a release line carries the workflows it was cut with, so pushing a line cut before the guard existed starts that line's `build-release.yaml` in the mirror; `git show origin/release-X.Y:.github/workflows/build-release.yaml` shows whether a line has the guard. With registry credentials kept out of the mirror, as below, that build cannot publish anything and fails at its registry login, but it still occupies a runner.

### The pull requests in the mirror

The fix owners branch from the mirror's `main` and open a pull request against it with the title and description the fix will carry on `main`, written as [What a fix says in public](#what-a-fix-says-in-public) describes. Review follows the repository's usual rules.

For each line the fix has to reach, they branch from the mirror's `release-X.Y`, pick every commit of the fix with `git cherry-pick -x`, and open a pull request against that line titled `[Backport release-X.Y] <title of the fix>`. A port that needed changes says in its description which commits differ from the commits they were picked from, and why, as a batch pull request does.

Pull requests in the mirror are never merged. They stay open as the record of review and CI until the release day, and the mirror's branches stay copies of the public ones. When the fix changes after review, its commits are rewritten and every port is picked again, so that the commits the ports name are the commits that land on `main`. A fix branch is not rebased only because `main` moved: the ports name its commits by hash, and its pull request on the release day is tested merged into `main` as it stands when that CI runs.

### CI in the mirror

The mirror must not be given the credentials of the public image registry. Pull request CI pushes every image it builds and the packages artifact, which carries the full chart tree, to that registry, and the registry is anonymously readable, tag listing included, so a run in the mirror would publish the fix before the release. Until pull request CI can push to a private registry instead, a run in the mirror is red by design for any code change: `Build` and `Build Talos`, when they are selected, fail at the registry login and leave `Finalize` skipped, `Finalize` fails there itself when neither is selected, and E2E never starts. What must be green is `Plan build` and `Unit & controller tests` in the `Pull Request` workflow, and `pre-commit` in `Pre-Commit Checks`, with `Commit trailers` beside it on a line whose workflow has that job.

CodeQL needs reading with care: code scanning on a private repository needs a GitHub Code Security license, so without one it fails in the mirror for a reason unrelated to the fix. CodeQL runs on the release day, on the pull request against `main`. E2E runs there too, and on each line in the `rc-e2e` gate of the next release candidate cut from it.

Each run is recorded on the advisory's tracking issue: a link to it, the commit of `main` or of the line the mirror was synced to, and the head commit of the pull request.

## A fix from the reporter

The reporter of a vulnerability reported through private vulnerability reporting is a collaborator on the advisory and can open its temporary private fork. When they, or another outside collaborator the incident lead adds, want to bring a fix, they push it to the fork and open a pull request against `main` there. That pull request is where the fix owners review it with them, since the fork is the only place the reporter and the maintainers share.

Nothing runs in the fork: GitHub gives a temporary private fork no CI and lets no integration reach it. Before the branch goes anywhere else, a fix owner reads all of it, changes under `.github/` included, since pushing a branch runs the push workflows it carries before any pull request exists. Pull request CI in the mirror runs on the mirror's own branches, with the mirror's secrets and on the project's self-hosted runners, so pushing an outside branch there runs outside code with both. `cozystack/cozystack` keeps credentials away from a fork's pull request by splitting its workflows; in the mirror, that reading is the only thing that does. Once it is read, the fix owner pushes the branch to the mirror unchanged, opens the pull request there as above, and posts the result of each run on the pull request in the fork, since the reporter has no access to the mirror. The ports to the release lines are the fix owners' work.

Every commit needs its author's own `Signed-off-by`, which the DCO check requires on `main` and which nobody can add on the author's behalf, so ask for it before the review starts. The commits keep their author through every pick, and the advisory credits the reporter as `remediation_developer` as well as `reporter`. Those commits show the author's name and email in public history, so a reporter who asked to stay anonymous agrees on how their patch is attributed before it is taken.

Before the advisory is published, the pull request in the fork is closed with links to the public pull requests, because publishing deletes the fork.

## Release day

The incident lead agrees the day with the release managers, on a weekday other than Friday.

1. Check that every line can be cut that day: its open batch pull request, if there is one, is merged, and `./backport-batch check --line <line> --cut` exits 0. From step 3 on the fix is public, and a release that stalls after that leaves it public with nothing to upgrade to.
2. Sync the mirror again. A pull request in the mirror that no longer merges cleanly into its base goes back to the fix owners: rebase it, pick the ports again, and wait for CI again.
3. Push the fix branch and every port branch from the mirror to `cozystack/cozystack`, and open their pull requests together, with the titles and descriptions they had in the mirror: one against `main` and one against each line. Label the one against `main` `backport/skip`. The lines get the fix through their own pull requests, and the label keeps the backport batch from picking it again and `backport-batch check` from asking for it ([`docs/release/backports.md`](../release/backports.md#maintainer-overrides)).
4. Merge each line's pull request once it is approved, without waiting for its E2E: the next release candidate cut from the line runs E2E in its `rc-e2e` gate before anything is promoted.
5. Merge the pull request against `main` with a merge commit once its required checks pass. A squash or a rebase merge gives the commits new hashes, and the `(cherry picked from commit …)` lines of the ports would then name commits `main` does not have.
6. Cut a patch release from each line that has a stable release, as [`docs/release/patch-releases.md`](../release/patch-releases.md) describes. A line still in its rc window has none to patch: its next rc carries the fix ([`docs/release/release-candidates.md`](../release/release-candidates.md)). The release notes name the component and the severity of the fix and ask users to upgrade, with no details of the vulnerability. The fix carries a `fix` title like any other, so the incident lead gives the release managers that entry for the *Security* section.
7. Once the releases are out, set the patched versions on the advisory and add the public pull requests to its references, comment on it the date it will be published, after the delay that `SECURITY.md` → *Disclosure timeline* sets, and close the pull requests in the mirror, and in the temporary private fork if there is one, with links to the public ones. Fix owners from outside the security response team lose their access to the mirror.
8. Publish the advisory on that date.

## Tracking an advisory

Each advisory has a tracking issue in the embargo mirror, which the incident lead opens when the report is accepted; accepting turns a privately reported advisory from triage into a draft, and only a draft can be published. The advisory is no place for internal state: the reporter reads it, and it has no field for dates or progress. The issue is read only by people with access to the mirror, and it outlives the fork. Its description holds:

- the advisory, its severity, and its CVE once requested;
- the acknowledgement date and the end of the disclosure window that follows from it in `SECURITY.md`;
- the release day, once agreed;
- the publication date, once the releases are out;
- the lines the fix has to reach;
- each pull request in the mirror, with its last run and the commit it ran on;
- the public pull requests and the releases that carry the fix;
- the state: `triage`, `fixing`, `ready`, `landed`, `released`, `published` or `closed`.

The issue is closed once the advisory is published and the pull request against `main` has merged.

Besides the issue, the advisory itself shows one state: a draft whose patched versions are set for every affected range has its fix released and waits for publication, the `released` state above. These drafts are listed with:

```bash
gh api --paginate 'repos/cozystack/cozystack/security-advisories?state=draft&per_page=100' \
  --jq '.[] | select((.vulnerabilities | length) > 0 and all(.vulnerabilities[]; (.patched_versions // "") != "")) | .ghsa_id'
```

## Severity and timelines

Severity classification (CVSS v3.1) and the target remediation and disclosure
timelines are defined once, authoritatively, in
[`SECURITY.md`](../../SECURITY.md) → *Disclosure timeline*. They are not
duplicated here to avoid drift.
