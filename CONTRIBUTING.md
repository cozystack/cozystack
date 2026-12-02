# Contributing to Cozystack

Welcome! We are glad that you want to contribute to our Cozystack project! 💖

As you get started, you are in the best position to give us feedbacks on areas of our project that we need help with, including:

* Problems found while setting up the development environment
* Gaps in our documentation
* Bugs in our GitHub actions

First, though, it is important that you read the [CNCF Code of Conduct](https://github.com/cncf/foundation/blob/master/code-of-conduct.md).

The guidelines below are a starting point. We don't want to limit your
creativity, passion, and initiative. If you think there's a better way, please
feel free to bring it up in a GitHub discussion, or open a pull request. We're
certain there are always better ways to do things, we just need to start some
constructive dialogue!

## Ways to contribute

We welcome many types of contributions including:

* New features
* Builds, CI/CD
* Bug fixes
* [Documentation](https://GitHub.com/cozystack/cozystack-website/tree/main)
* Issue Triage
* Answering questions on Slack or GitHub Discussions
* Web design
* Communications / Social Media / Blog Posts
* Events participation
* Release management

## Ask for Help

The best way to reach us with a question when contributing is to drop a line in
our [Telegram channel](https://t.me/cozystack), or start a new GitHub discussion.

## Patches to other projects' code

A downstream patch is a change Cozystack carries on top of someone else's code: a source patch under `packages/*/*/images/*/patches/`, a patch to a vendored chart under `packages/*/*/patches/`, a fork pin, a carried backport. A pull request that adds or changes one links the same change offered upstream: the upstream pull request or patch submission, or at least the upstream issue or thread where it was raised and what came of it. A patch file's header names that link and the condition for dropping the patch. A patch with no upstream counterpart says why, in the pull request and in place of the link in its header, for example that the change is specific to Cozystack and upstream would not take it.

## Where do I file?

Cozystack work is split across two repositories. Use this table to land in the right place:

| You have… | Where it goes |
|---|---|
| A **bug** | [New issue → Bug report](https://github.com/cozystack/cozystack/issues/new/choose) in this repo (`kind/bug`) |
| A **concrete, scoped feature** | [New issue → Feature request](https://github.com/cozystack/cozystack/issues/new/choose) in this repo (`kind/feature`) |
| A **usage question** or an early idea | [GitHub Discussions](https://github.com/cozystack/cozystack/discussions) |
| A **cross-cutting / architectural change** — affects multiple components or APIs, or needs a decision before code | A [design proposal](https://github.com/cozystack/community/tree/main/design-proposals) in the [**community**](https://github.com/cozystack/community) repo |
| **Governance, process, or community** matters | The [community](https://github.com/cozystack/community) repo |

Rule of thumb: **bugs and concrete features live here; "what or whether we should build it" lives in [community](https://github.com/cozystack/community)** as a design proposal or discussion. A large feature often starts as a Discussion, graduates to a design-proposal PR, then spawns implementation issues here.

A pull request that implements a design proposal waits for that proposal to be accepted, that is, merged into [community](https://github.com/cozystack/community). An issue can start the discussion, but acceptance requires a merged design-proposal pull request. Until then it stays in draft, however clean the code is: code merged ahead of its design becomes the contract the design then has to follow. Opening the implementation early as a proof of concept is welcome, and linking it from the proposal helps the review. If the proposal is closed without being accepted, the implementation is closed with it.

## Raising Issues

When raising issues, please specify the following:

- A scenario where the issue occurred (with details on how to reproduce it)
- Errors and log messages that are displayed by the involved software
- Any other detail that might be useful
