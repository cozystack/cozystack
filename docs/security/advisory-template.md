# Security Advisory Template

This page sets the format of the text of a `cozystack/cozystack` security advisory as it is published. The maintainers ([incident response](./incident-response.md#who-runs-it)) write it, starting from the report and finishing on the release day. It follows the [vulnerability announcement template](https://github.com/kubernetes/committee-security-response/blob/main/comms-templates/vulnerability-announcement-issue.md) of the Kubernetes Security Response Committee, with the changes [Where this differs from Kubernetes](#where-this-differs-from-kubernetes) lists.

## Fields and text

An advisory has structured fields next to its description, and GitHub shows them next to the text on the advisory page. A fact that has a field is written in the field only, so that it is changed in one place:

- the summary, which is the title of the advisory;
- the affected products: one entry per release line, each with the vulnerable version range and the patched version of that line, which is set on the release day;
- the severity, as a CVSS v3.1 vector, rated as `SECURITY.md` → *Disclosure timeline* describes;
- the CWE identifiers;
- the credits, which name the reporter unless they asked to stay anonymous, and also credit a reporter who brought the fix as `remediation_developer`.

The description carries everything else, in the sections of [the template](#template).

## What the description says

The description is written for the operator of an affected installation, who reads it once the patch releases are out and has to decide whether the installation is affected and what to do about it.

- It replaces the text of the report. A report sent through private vulnerability reporting becomes the description of the advisory, and it is written for the maintainers: how the reporter found and reproduced the issue, on which commit, and how they would fix it. None of that stays in the published text, and neither does the name of the reporter, which goes to the credits. The report itself stays as the first comment of the advisory's [tracking issue](./incident-response.md#tracking-an-advisory) in the security mirror.
- It describes one vulnerability, the one a single fix closes. Another way to the same impact that needs a fix of its own gets an advisory of its own, as it would get a CVE identifier of its own. The description never mentions an issue whose fix has not been released.
- It links only the documentation it refers to and, under *Fixed by*, the public pull requests of the fix, which [Release day](./incident-response.md#release-day) adds. Pull requests that only touch the same code, and plans for later work, are not part of it.
- Every `kubectl` command in it carries `--context` and spells options out, as the [working principles](../../AGENTS.md#working-principles) ask.

## Template

```markdown
<One paragraph: what is broken, in which component, who can trigger it and what it gives them.>

### Am I vulnerable?

<The configuration that makes an installation affected, and the commands that show whether it is.>

### How do I mitigate this vulnerability?

Upgrade to a patched version, see <link to the upgrade documentation> for the procedure.

<Action required after the upgrade, when the fix does not undo what was done before it.>

<Mitigation before the upgrade, or a sentence that there is none.>

Fix impact: <the change of behaviour users will notice, when there is one>

### Detection

<How to tell whether the vulnerability was exploited: events, logs, objects.>

If you find evidence that this vulnerability has been exploited, report it through https://github.com/cozystack/cozystack/security/advisories/new

### Additional details

<Optional: as much technical explanation of the vulnerability and of the fix as an operator needs to judge it.>

Fixed by:

- <pull request against main>
- <pull request against each release line>
```

## Where this differs from Kubernetes

The Kubernetes template is written for a GitHub issue and an email, which have no fields, so it carries the severity, the affected and fixed versions and the acknowledgements in the text. Here they are fields of the advisory, as [Fields and text](#fields-and-text) describes, and the text leaves them out. Evidence of exploitation is reported through private vulnerability reporting, as `SECURITY.md` describes, and the labels at the end of the Kubernetes template have no counterpart.
