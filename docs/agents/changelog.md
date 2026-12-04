# Changelog Generation Instructions

This file contains detailed instructions for AI-powered IDE on how to generate changelogs for Cozystack releases.

## When to use these instructions

Follow these instructions when the user explicitly asks to generate a changelog.

## Scope and boundaries

**Your single deliverable is the file `docs/changelogs/v<version>.md`.** Write the complete, verified changelog to that path. That is the entire task. Exit as soon as the file is written and verified against the checklist in Step 9.

Unless the caller explicitly instructs otherwise:

- **In the cozystack working tree**, do not run `git commit`, `git push`, `git checkout` (to switch branches), `git branch`, `git tag`, `git reset`, `git merge`, or `git rebase`. Do not write to local branches, tags, or HEAD. `git fetch` is expected and fine (see the read-only analysis list below).
- **Do not** push to any remote, open pull requests, or issue GitHub API write calls (POST / PATCH / DELETE) for any repository.
- In the cozystack working tree, the **only** file you create or modify is `docs/changelogs/v<version>.md`. Cloning auxiliary repositories under `_repos/` for cross-repo analysis (see Step 6) is fine; local git operations inside those disposable clones (`git checkout`, `git pull`, etc.) are allowed — just never push from them or open PRs against them.

The caller — a GitHub Actions workflow in CI, or a developer running you interactively — owns branching, committing, pushing, and PR creation. They will perform those actions after you exit. Do not pre-empt them even if the working tree looks ready.

Read-only analysis is expected and encouraged: `git log`, `git show`, `git fetch`, `git diff`, `gh pr view`, `gh api` GET requests, and reading any file in the repository.

## Required Tools

Before generating changelogs, ensure you have access to `gh` (GitHub CLI) tool, which is used to fetch commit and PR author information. The GitHub CLI is used to correctly identify PR authors from commits and pull requests.

## Changelog Generation Process

When the user asks to generate a changelog, follow these steps in the specified order:

**CHECKLIST - All actions that must be completed:**
- [ ] Step 1: Update information from remote (git fetch)
- [ ] Step 2: Check the working tree is at one of the valid starting points listed in Step 2
- [ ] Step 3: Determine release type and previous version (minor vs patch release)
- [ ] Step 4: Determine versions and analyze existing changelogs
- [ ] Step 5: Get the list of commits for the release period
- [ ] Step 6: Check additional repositories (website is REQUIRED, optional repos if tags exist)
  - [ ] **MANDATORY**: Check website repository for documentation changes WITH authors and PR links via GitHub CLI
  - [ ] **MANDATORY**: Check ALL optional repositories (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack) for tags during release period
  - [ ] **MANDATORY**: For ALL commits from additional repos, get GitHub username via CLI, prioritizing PR author over commit author.
- [ ] Step 7: Analyze commits (extract PR numbers, authors, user impact)
  - [ ] **MANDATORY**: For EVERY PR in main repo, get PR author via `gh pr view <PR_NUMBER> --json author --jq .author.login` (do NOT skip this step)
  - [ ] **MANDATORY**: Extract PR numbers from commit messages, then use `gh pr view` for each PR to get the PR author. Do NOT use commit author. Only for commits without PR numbers (rare), fall back to `gh api repos/cozystack/cozystack/commits/<hash> --jq '.author.login'`
- [ ] Step 8: Form new changelog (structure, format, generate contributors list)
- [ ] Step 8b: Verify every operator-facing statement against the code at the upper-bound tag (section 8b)
- [ ] Step 9: Verify completeness and save, after running the checks in `docs/release/changelogs.md` (section 9)

### 1. Updating information from remote

```bash
git fetch --tags --force --prune
```

This is necessary to get up-to-date information about tags and commits from the remote repository.

### 2. Checking the working tree

Verify the working tree is at a sensible starting point. Three configurations are valid:

- **Interactive use:** the working tree is on the `main` branch.
  ```bash
  git branch --show-current   # should print "main"
  ```
- **CI use (backstop):** HEAD is detached at the release tag being generated (this is how `.github/workflows/tags.yaml` runs).
  ```bash
  git describe --exact-match HEAD   # should print e.g. "v1.3.1"
  ```
- **CI use (promotion):** HEAD is detached at the **release-candidate** tag being promoted, while the changelog you are asked to write is for the *stable* version that candidate becomes (this is how `.github/workflows/promote-rc.yaml` runs, and it is the normal path — the stable tag does not exist yet at that point).
  ```bash
  git describe --exact-match HEAD   # should print e.g. "v1.3.1-rc.2"
  ```
  In this configuration the caller tells you both versions. Use the rc tag as the upper bound of every commit range, and write the *stable* version into the filename, the header, the "Full Changelog" link, and the leading release-link comment. Never write the rc tag into the changelog's own contents.

If none holds, stop — the caller invoked you from the wrong place. Do **not** switch branches yourself; the "Scope and boundaries" section forbids it.

### 3. Determining release type and previous version

**Important**: Determine if you're generating a changelog for a **minor release** (vX.Y.0) or a **patch release** (vX.Y.Z where Z > 0).

**For minor releases (vX.Y.0):**
- Each minor version lives and evolves in its own branch (`release-X.Y`)
- You MUST compare with the **previous minor version** (v(X-1).Y.0), not the last patch release
- This ensures you capture all changes from the entire minor version cycle, including all patch releases
- Example: For v0.38.0, compare with v0.37.0 (not v0.37.8)
- Run a separate cycle to check the diff with the zero version of the previous minor release

**For patch releases (vX.Y.Z where Z > 0):**
- Compare with the previous patch version (vX.Y.(Z-1))
- Example: For v0.37.2, compare with v0.37.1

### 4. Determining versions and analyzing existing changelogs

**Determine the last published version:**
1. Get the list of version tags:
   ```bash
   git tag -l 'v[0-9]*.[0-9]*.[0-9]*' | sort -V
   ```

2. Get the last tag:
   ```bash
   git tag -l 'v[0-9]*.[0-9]*.[0-9]*' | sort -V | tail -1
   ```

3. Compare tags with existing changelog files in `docs/changelogs/` to determine the last published version (the newest file `vX.Y.Z.md`)

**Study existing changelog format:**
- Review recent changelog files to understand the format and structure
- Pay attention to:
  - **Feature Highlights format** (for minor releases): Use `## Feature Highlights` with `### Feature Name` subsections containing detailed descriptions (2-4 paragraphs each). See v0.35.0 and v0.36.0 for examples.
  - Section structure (Major Features and Improvements, Security, Fixes, Dependencies, etc.)
  - PR link format (e.g., `[**@username**](https://github.com/username) in #1234`)
  - Change description style
  - Presence of Breaking changes sections, etc.

### 5. Getting the list of commits

**Important**: Determine if you're generating a changelog for a **minor release** (vX.Y.0) or a **patch release** (vX.Y.Z where Z > 0).

**⚠️ CRITICAL — use the tag, not HEAD:** Always compare the previous version against the **tag for the release you are generating** (e.g. `v1.3.1`), never against `HEAD`. Patch releases are cut from `release-X.Y` branches, so when CI checks out the tag and runs `git log v<prev>..HEAD` you might get the right answer — but if the tag is missing locally, or if a developer runs this on `main`, `HEAD` will contain commits merged to main that are NOT in the release. Using the tag explicitly removes this footgun.

**For patch releases (vX.Y.Z where Z > 0):**
Get the list of commits between the previous patch tag and the new tag:

**⚠️ CRITICAL: Do NOT use --first-parent flag! It will skip merge commits including backports!**

```bash
# Get all commits including merge commits (backports), bounded by the new tag
git log v<previous_version>..v<new_version> --pretty=format:"%h - %s (%an, %ar)"
```

For example, if generating changelog for `v0.37.2`:
```bash
git log v0.37.1..v0.37.2 --pretty=format:"%h - %s (%an, %ar)"
```

**⚠️ IMPORTANT: Check for backports.** They reach a release line in two shapes:
- A backport batch ([`docs/release/backports.md`](../release/backports.md)): a merge commit titled `fix(backport): batch for release-X.Y, <date> (#BATCH_PR)`. Inside it each original is one merge commit that carries the original's merge message from `main`, `Merge pull request #ORIGINAL_PR from …` or `<original title> (#ORIGINAL_PR)`, and ends in a `Backported-from: <sha>` trailer, with the original's own commits, picked with `-x`, on its second parent; an original squash-merged into `main` is one commit with its subject, `<original title> (#ORIGINAL_PR)`, and a `(cherry picked from commit <sha>)` line. Read the original's number, title and author from those, list the batch with `git log --first-parent` inside it, and never write an entry for the batch PR itself or for a picked commit of an original. An original whose pick differs from it is listed under "Check these notes" in the batch merge's message, which carries the batch PR's body, and in its record's `changed` list: write its entry from what its pick changed on the line, read with the `git range-diff` and `git diff` commands listed there, not from the original's release note.
- A single backport PR, from before the batch (the retired label-driven bot) or a release-only fix: commits with "[Backport release-X.Y]" in the message, whose original PR number is in the backport commit message or PR description.
- Use the original PR author (not the backport or batch PR author) when creating changelog entries
- **MUST** combine the original and backport into a **single entry** with both PR numbers (e.g. `#1606, backport #1609`, where a batch's original reads `#1606, backport #BATCH_PR`). Do NOT list the original and the backport as two separate entries — that produces duplicates in the changelog.

**For minor releases (vX.Y.0):**
Minor releases must include **all changes** from patch releases of the previous minor version. Get commits from the previous minor release tag up to the new tag:

**⚠️ CRITICAL: Do NOT use --first-parent flag! It will skip merge commits including backports!**

```bash
# For v0.38.0, get all commits since v0.37.0 (including all patch releases v0.37.1, v0.37.2, etc.)
git log v<previous_minor_version>..v<new_version> --pretty=format:"%h - %s (%an, %ar)"
```

For example, if generating changelog for `v0.38.0`:
```bash
git log v0.37.0..v0.38.0 --pretty=format:"%h - %s (%an, %ar)"
```

This will include all commits from v0.37.1, v0.37.2, v0.37.3, etc., up to v0.38.0.

**⚠️ IMPORTANT: Always check merge commits:**
- Merge commits may contain backports that need to be included
- Check all commits in the range, including merge commits
- For backports, always find and reference the original PR

### 6. Analyzing additional repositories

**⚠️ CRITICAL: This step is MANDATORY and must NOT be skipped!**

Cozystack release may include changes from related repositories. Check and include commits from these repositories if tags were released during the release period:

**Required repositories:**
- **Documentation**: [https://github.com/cozystack/website](https://github.com/cozystack/website)
  - **MANDATORY**: Always check this repository for documentation changes during the release period
  - **MANDATORY**: Get GitHub username for EVERY commit. Extract PR number from commit message, then use `gh pr view <PR_NUMBER> --repo cozystack/website --json author --jq .author.login` to get PR author. Only if no PR number, fall back to `gh api repos/cozystack/website/commits/<hash> --jq '.author.login'`

**Optional repositories (MUST check ALL of them for tags during release period):**
- [https://github.com/cozystack/talm](https://github.com/cozystack/talm)
- [https://github.com/cozystack/boot-to-talos](https://github.com/cozystack/boot-to-talos)
- [https://github.com/cozystack/cozyhr](https://github.com/cozystack/cozyhr)
- [https://github.com/cozystack/cozy-proxy](https://github.com/cozystack/cozy-proxy)
- [https://github.com/cozystack/external-apps-example](https://github.com/cozystack/external-apps-example)
- [https://github.com/cozystack/ansible-cozystack](https://github.com/cozystack/ansible-cozystack)

**⚠️ IMPORTANT**: You MUST check ALL optional repositories for tags created during the release period. Do NOT skip this step even if you think there might not be any tags. Use the process below to verify.

**Process for each repository:**

1. **Get release period dates:**
   ```bash
   # Get dates for the release period
   cd /path/to/cozystack
   RELEASE_START=$(git log -1 --format=%ai v<previous_version>)
   RELEASE_END=$(git log -1 --format=%ai v<new_version>)
   ```

2. **Check for commits in website repository (always required):**
   ```bash
   # Ensure website repository is cloned and up-to-date
   mkdir -p _repos
   if [ ! -d "_repos/website" ]; then
     cd _repos && git clone https://github.com/cozystack/website.git && cd ..
   fi
   cd _repos/website
   git fetch --all --tags --force
   git checkout main 2>/dev/null || git checkout master
   git pull
   
   # Get commits between release dates (with some buffer)
   git log --since="$RELEASE_START" --until="$RELEASE_END" --format="%H|%s|%an" | while IFS='|' read -r commit_hash subject author_name; do
     # Extract PR number from commit message
     PR_NUMBER=$(git log -1 --format="%B" "$commit_hash" | grep -oE '#[0-9]+' | head -1 | tr -d '#')
     
     # ALWAYS use PR author if PR number found, not commit author
     if [ -n "$PR_NUMBER" ]; then
       GITHUB_USERNAME=$(gh pr view "$PR_NUMBER" --repo cozystack/website --json author --jq '.author.login // empty' 2>/dev/null)
       echo "$commit_hash|$subject|$author_name|$GITHUB_USERNAME|cozystack/website#$PR_NUMBER"
     else
       # Only fallback to commit author if no PR number found (rare)
       GITHUB_USERNAME=$(gh api repos/cozystack/website/commits/$commit_hash --jq '.author.login // empty')
       echo "$commit_hash|$subject|$author_name|$GITHUB_USERNAME|cozystack/website@${commit_hash:0:7}"
     fi
   done
   
   # Look for documentation updates, new pages, or significant content changes
   # Include these in the "Documentation" section of the changelog WITH authors and PR links
   ```

3. **For optional repositories, check if tags exist during release period:**

   **⚠️ MANDATORY: You MUST check ALL optional repositories (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack). Do NOT skip any repository!**

   **Use the helper script:**
   ```bash
   # Get release period dates
   RELEASE_START=$(git log -1 --format=%ai v<previous_version>)
   RELEASE_END=$(git log -1 --format=%ai v<new_version>)
   
   # Run the script to check all optional repositories
   ./docs/changelogs/hack/check-optional-repos.sh "$RELEASE_START" "$RELEASE_END"
   ```
   
   The script will:
   - Check ALL optional repositories (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack)
   - Look for tags created during the release period
   - Get commits between tags (if tags exist) or by date range (if no tags)
   - Extract PR numbers from commit messages
   - For EVERY commit with PR number, get PR author via CLI: `gh pr view <PR_NUMBER> --repo cozystack/<repo> --json author --jq .author.login` (ALWAYS use PR author, not commit author)
   - For commits without PR numbers (rare), fallback to: `gh api repos/cozystack/<repo>/commits/<hash> --jq '.author.login'`
   - Output results in format: `commit_hash|subject|author_name|github_username|cozystack/repo#PR_NUMBER` or `cozystack/repo@commit_hash`

4. **Extract PR numbers and authors using GitHub CLI:**
   - **ALWAYS use PR author, not commit author** for commits from additional repositories
   - For each commit, extract PR number from commit message first: Extract `#123` pattern from commit message
   - If PR number found, use `gh pr view <PR_NUMBER> --repo cozystack/<repo> --json author --jq .author.login` to get PR author (the person who wrote the code)
   - Only if no PR number found (rare), fallback to commit author: `gh api repos/cozystack/<repo>/commits/<hash> --jq '.author.login'`
   - **Prefer PR numbers**: Use format `cozystack/website#123` if PR number found in commit message
   - **Fallback to commit hash**: Use format `cozystack/website@abc1234` if no PR number
   - **ALWAYS include author**: Every entry from additional repositories MUST include author in format `([**@username**](https://github.com/username) in cozystack/repo#123)`
   - Determine user impact and categorize appropriately
   - Format entries with repository prefix: `[website]`, `[talm]`, etc.
   - **Pin each change to a release of its repository.** A commit merged during the period is not necessarily in a tag. For every entry from an optional repository, list the tags that contain its commit in the repository's clone under `_repos/` (`git -C _repos/<repo> tag --contains <commit_hash>`). If none does, end the entry with "merged after <last tag>, not yet in a <repo> release", and never write in Feature Highlights or the breaking-changes section that a released version of that repository does something only its main branch does.

**Example entry format for additional repositories:**
```markdown
# If PR number found in commit message (REQUIRED format):
* **[website] Update installation documentation**: Improved installation guide with new examples ([**@username**](https://github.com/username) in cozystack/website#123).

# If no PR number (fallback, use commit hash):
* **[website] Update installation documentation**: Improved installation guide with new examples ([**@username**](https://github.com/username) in cozystack/website@abc1234).

# For optional repositories:
* **[talm] Add new feature**: Description of the change ([**@username**](https://github.com/username) in cozystack/talm#456).
```

**CRITICAL**: 
- **ALWAYS include author** for every entry from additional repositories
- **ALWAYS include PR link or commit hash** for every entry
- Never add entries without author and PR/commit reference
- **ALWAYS use PR author, not commit author**: Extract PR number from commit message, then use `gh pr view <PR_NUMBER> --repo cozystack/<repo> --json author --jq .author.login` to get the PR author (the person who wrote the code)
- Only if no PR number found (rare), fallback to commit author: `gh api repos/cozystack/<repo>/commits/<hash> --jq '.author.login'`
- The commit author (especially for squash/merge commits) is usually the person who merged the PR, not the person who wrote the code

### 7. Analyzing commits and PRs

**⚠️ CRITICAL: You MUST get the author from PR, not from commit! Always use `gh pr view` to get the PR author. Do NOT use commit author!**

**Get all PR numbers from commits:**
**⚠️ CRITICAL: Do NOT use --no-merges flag! It will skip merge commits including backports!**

```bash
# Extract all PR numbers from commit messages in the release range (including merge commits)
git log v<previous_version>..v<new_version> --format="%s%n%b" | grep -oE '#[0-9]+' | sort -u | tr -d '#'
```

**⚠️ IMPORTANT: Handle backports correctly:**
- A batch PR has the title `fix(backport): batch for release-X.Y, <date>`. It is not a change of its own: drop its number from the list, and take its originals from the batch's first-parent line, `git log --first-parent <batch merge>^1..<batch merge>^2 --format=%s`, one subject per original, which names it by `(#N)` or `Merge pull request #N`. A picked commit under an original's merge, which that command leaves out, is never taken as an original: it is part of the original it was picked for.
- Backport PRs from before the batch have format: `[Backport release-X.Y] <original title> (#BACKPORT_PR_NUMBER)`
- The backport commit message or PR description usually mentions the original PR number
- For backport entries in changelog, use the original PR author (not the backport PR author)
- **MUST** combine the original and backport PR into a **single changelog entry** with both PR numbers (e.g. `#1606, backport #1609`). NEVER list the original and the backport as two separate entries — that produces visible duplicates and was the primary defect that motivated this rule.
- To find original PR from backport: Check the backport PR description or commit message for "Backport of #ORIGINAL_PR"

**For each PR number, get the author:**
   
   **CRITICAL**: The commit author (especially for squash/merge commits) is usually the person who merged the PR (or GitHub bot), NOT the person who wrote the code. **ALWAYS use the PR author**, not the commit author.
   
   **⚠️ MANDATORY: ALWAYS use `gh pr view` to get the PR author. Do NOT use commit author!**
   
   **ALWAYS use GitHub CLI** to get the PR author:
   
   ```bash
   # Usage: Get PR author - MANDATORY for EVERY PR
   # Loop through ALL PR numbers and get PR author (including backports)
   git log v<previous_version>..v<new_version> --format="%s%n%b" | grep -oE '#[0-9]+' | sort -u | tr -d '#' | while read PR_NUMBER; do
     # Check if this is a backport PR
     BACKPORT_INFO=$(gh pr view "$PR_NUMBER" --json body --jq '.body' 2>/dev/null | grep -i "backport of #" || echo "")
     if [ -n "$BACKPORT_INFO" ]; then
       # Extract original PR number from backport description
       ORIGINAL_PR=$(echo "$BACKPORT_INFO" | grep -oE 'backport of #([0-9]+)' | grep -oE '[0-9]+' | head -1)
       if [ -n "$ORIGINAL_PR" ]; then
         # Use original PR author
         GITHUB_USERNAME=$(gh pr view "$ORIGINAL_PR" --json author --jq '.author.login // empty')
         PR_TITLE=$(gh pr view "$ORIGINAL_PR" --json title --jq '.title // empty')
         echo "$PR_NUMBER|$ORIGINAL_PR|$GITHUB_USERNAME|$PR_TITLE|BACKPORT"
       else
         # Fallback to backport PR author if original not found
         GITHUB_USERNAME=$(gh pr view "$PR_NUMBER" --json author --jq '.author.login // empty')
         PR_TITLE=$(gh pr view "$PR_NUMBER" --json title --jq '.title // empty')
         echo "$PR_NUMBER||$GITHUB_USERNAME|$PR_TITLE|BACKPORT"
       fi
     else
       # Regular PR
       GITHUB_USERNAME=$(gh pr view "$PR_NUMBER" --json author --jq '.author.login // empty')
       PR_TITLE=$(gh pr view "$PR_NUMBER" --json title --jq '.title // empty')
       echo "$PR_NUMBER||$GITHUB_USERNAME|$PR_TITLE|REGULAR"
     fi
   done
   ```
   
   **⚠️ IMPORTANT**: You must run this for EVERY PR in the release period. Do NOT skip any PRs or assume the GitHub username based on the git author name.
   
   **CRITICAL**: Always use `gh pr view <PR_NUMBER> --json author --jq .author.login` to get the PR author. This correctly identifies the person who wrote the code, not the person who merged it (which is especially important for squash merges).
   
   **Why this matters**: Using the wrong author in changelogs gives incorrect credit and can confuse contributors. The merge/squash commit is created by the person who clicks "Merge" in GitHub, not the PR author.
   
**For commits without PR numbers (rare):**
- Only if a commit has no PR number, fall back to commit author: `gh api repos/cozystack/cozystack/commits/<hash> --jq '.author.login'`
- But this should be very rare - most commits should have PR numbers

**Extract PR number from commit messages:**
- Check commit message subject (`%s`) and body (`%b`) for PR references: `#1234` or `(#1234)`
- **Primary method**: Extract from commit message format `(#PR_NUMBER)` or `in #PR_NUMBER` or `Merge pull request #1234`
- Use regex: `grep -oE '#[0-9]+'` to find all PR numbers

**⚠️ CRITICAL: Verify PR numbers match commit messages!**
- Always verify that the PR number in the changelog matches the PR number in the commit message
- Common mistake: Using wrong PR number (e.g., #1614 instead of #1617) when multiple similar commits exist
- To verify: Check the actual commit message: `git log <commit_hash> -1 --format="%s%n%b" | grep -oE '#[0-9]+'`
- If multiple PR numbers appear in a commit, use the one that matches the PR title/description
- For merge commits, check the merged branch commits, not just the merge commit message

3. **Understand the change:**
   ```bash
   # Get PR details (preferred method)
   gh pr view <PR_NUMBER> --json title,body,url
   
   # Or get commit details if no PR number
   git show <commit_hash> --stat
   git show <commit_hash>
   ```
   - Review PR description and changed files
   - Understand functionality added/changed/fixed
   - **Determine user impact**: What can users do now? What problems are fixed? What improvements do users experience?
   - **Read the whole `release-note` block, not its opening.** PR authors put what the operator has to do at the end of the block: "Action required", "before upgrading", "rolls once", "stays off until", "cannot be reversed". Every such sentence reaches the breaking-changes section (section 8b), not only the entry. Never cut a PR text at a character limit or end an entry with an ellipsis; if an entry is too long, rewrite it shorter in your own words.

4. **For release branches (backports):**
   - If commit is from `release-X.Y` branch, check if it's a backport
   - An original a batch carries names its merge commit on `main` in the `Backported-from:` trailer of its merge, and each commit picked under that merge names its source in its `(cherry picked from commit …)` line; read those first
   - Otherwise find original commit in `main` to get correct PR number:
     ```bash
     git log origin/main --grep="<part of commit message>" --oneline
     ```

### 8. Forming a new changelog

Create a new changelog file in the format matching previous versions:

1. **Determine the release type:**
   - **Minor release (vX.Y.0)** - use full format with **Feature Highlights** section. **Must include all changes from patch releases of the previous minor version** (e.g., v0.38.0 should include changes from v0.37.1, v0.37.2, v0.37.3, etc.)
   - **Patch release (vX.Y.Z, where Z > 0)** - use more compact format, includes only changes since the previous patch release

   **Feature Highlights format for minor releases:**
   - Use section header: `## Feature Highlights`
   - Include 3-6 major features as subsections with `### Feature Name` headers
   - Each feature subsection should contain:
     - **Detailed description** (2-4 paragraphs) explaining:
       - What the feature is and what problem it solves
       - How it works and what users can do with it
       - How to use it (if applicable)
       - Benefits and impact for users
     - **Links to documentation** when available (use markdown links). cozystack.io docs are versioned: link `https://cozystack.io/docs/v<X.Y>/<path>/` for the release being written, never `https://cozystack.io/docs/next/...`, which answers 404 on the live site
     - **Code examples or configuration snippets** if helpful
   - Focus on user value and practical implications, not just technical details
   - Each feature should be substantial enough to warrant its own subsection
   - Order features by importance/impact (most important first)
   - Example format:
     ```markdown
     ## Feature Highlights
     
     ### Feature Name
     
     Detailed description paragraph explaining what the feature is...
     
     Another paragraph explaining how it works and what users can do...
     
     Learn more in the [documentation](https://cozystack.io/docs/...).
     ```

   **Important for minor releases**: After collecting all commits, **systematically verify** that all PRs from patch releases are included:
   ```bash
   # Extract all PR numbers from patch release changelogs
   grep -h "#[0-9]\+" docs/changelogs/v<previous_minor>.*.md | sort -u
   
   # Extract all PR numbers from the new minor release changelog
   grep -h "#[0-9]\+" docs/changelogs/v<new_minor>.0.md | sort -u
   
   # Compare and identify missing PRs
   # Ensure every PR from patch releases appears in the minor release changelog
   ```

2. **Structure changes by categories:**
   
   **For minor releases (vX.Y.0):**
   - **Feature Highlights** (required) - see format above
   - **Major Features and Improvements** - detailed list of all major features and improvements
   - **Improvements (minor)** - smaller improvements and enhancements
   - **Bug fixes** - all bug fixes
   - **Security** - security-related changes
   - **Dependencies & version updates** - dependency updates
   - **System Configuration** - system-level configuration changes
   - **Development, Testing, and CI/CD** - development and testing improvements
   - **Documentation** (include changes from website repository here - **MUST include authors and PR links for all entries**)
   - **Breaking changes & upgrade notes** (if any)
   - **Refactors & chores** (if any)
   
   **For patch releases (vX.Y.Z where Z > 0):**
   - **Features and Improvements** - new features and improvements
   - **Fixes** - bug fixes
   - **Security** - security-related changes
   - **Dependencies** - dependency updates
   - **System Configuration** - system-level configuration changes
   - **Development, Testing, and CI/CD** - development and testing improvements
   - **Documentation** (include changes from website repository here - **MUST include authors and PR links for all entries**)
   - **Migration and Upgrades** (if applicable)
   
   **Note**: When including changes from additional repositories, group them logically with main repository changes, or create separate subsections if there are many changes from a specific repository.

   **Note**: A fix that comes through a security advisory carries a `fix` title like any other, so its title does not show that it belongs under **Security**. The incident lead names those pull requests for the release, and each one goes under **Security** as a single entry that names the component and the severity and asks users to upgrade, with nothing about the vulnerability ([incident response](../security/incident-response.md#release-day)).

3. **Entry format:**
   - Use the format: `* **Brief description**: detailed description ([**@username**](https://github.com/username) in #PR_NUMBER)`
   - **Describe the release's final state, not the PR's.** A later PR in the range can supersede, extend or interact with an earlier one: same file, same field, same component. Before describing a PR, list the later PRs that touch its paths (`git log --format='%h %s' <commit>..<new> -- <paths the PR changed>`, where `<commit>` is the PR's commit in the range and `<new>` is the upper-bound tag) and describe what the upper-bound tag does, naming the later PR in the earlier entry where the two meet. A component version stated outside its PR's own entry (a highlight, a version summary) is the one in the tree at the upper-bound tag, never the one in a PR title.
   - **Compare with the previous release, not with the PR's parent.** A field, flag or value is "removed", "renamed" or "moved" only if it exists at `<previous>`: check with `git grep -c '<name>' <previous> -- <path>` before saying so. Something added and moved again inside the same cycle is new to every user of the previous release.
   - **⚠️ The brief description and the detailed description MUST NOT be the same string.** The brief description is typically the conventional-commit subject (e.g. `fix(api): drop legacy field`); the detailed description is a one-or-two-sentence explanation of what the change means for users — what is fixed, what is now possible, what behavior changed. If you find yourself writing `* **fix(foo): X**: fix(foo): X (...)` you have not done the second half of the work — go read the PR body or commit diff and write the user-facing description.
   - **⚠️ Do NOT invent entries.** Every entry must correspond to a commit in the `git log v<previous>..v<new>` range. If you can't find a commit for an entry you wrote, drop the entry. PR numbers from outside the release range (e.g. PRs from years ago, or PRs that were merged after the tag commit) MUST NOT appear in the changelog.
   - **CRITICAL - Get authorship correctly**: 
     - **ALWAYS use PR author, not commit author**: Extract PR number from commit message, then use `gh pr view` to get the PR author. The commit author (especially for squash/merge commits) is usually the person who merged the PR (or GitHub bot), NOT the person who wrote the code.
       ```bash
       # Get PR author from GitHub CLI (correct method)
       # Step 1: Extract PR number from commit message
       PR_NUMBER=$(git log <commit_hash> -1 --format="%s%n%b" | grep -oE '#[0-9]+' | head -1 | tr -d '#')
       
       # Step 2: Get PR author (the person who wrote the code)
       if [ -n "$PR_NUMBER" ]; then
         GITHUB_USERNAME=$(gh pr view "$PR_NUMBER" --json author --jq '.author.login')
       else
         # Only fallback to commit author if no PR number found (rare)
         GITHUB_USERNAME=$(gh api repos/cozystack/cozystack/commits/<commit_hash> --jq '.author.login')
       fi
       ```
       **Example**: For PR #1507, the squash commit has author "kvaps" (who merged), but the PR author is "lllamnyp" (who wrote the code). Using `gh pr view 1507 --json author --jq .author.login` correctly returns "lllamnyp".
     - **For regular commits**: Use the commit author directly:
       ```bash
       git log <commit_hash> -1 --format="%an|%ae"
       ```
     - **Validation**: Before adding to changelog, verify the author by checking:
       - For merge commits: Compare merge commit author vs PR author (they should be different)
       - Check existing changelogs for author name to GitHub username mappings
       - Verify with: `git log <merge_commit>^1..<merge_commit>^2 --format="%an" --no-merges`
   - **Map author name to GitHub username**: Check existing changelogs for author name mappings, or extract from PR links in commit messages
   - **Always include user impact**: Each entry must explain how the change affects users
     - For new features: explain what users can now do
     - For bug fixes: explain what problem is solved for users
     - For improvements: explain what users will experience better
     - For breaking changes: clearly state what users need to do
   - Group related changes
   - Use bold font for important components/modules
   - Focus on user value, not just technical details

4. **Add a link to the full changelog:**
   
   **For patch releases (vX.Y.Z where Z > 0):**
   ```markdown
   **Full Changelog**: https://github.com/cozystack/cozystack/compare/v<previous_patch_version>...v<new_version>
   ```
   Example: For v0.37.2, use `v0.37.1...v0.37.2`
   
   **For minor releases (vX.Y.0):**
   ```markdown
   **Full Changelog**: https://github.com/cozystack/cozystack/compare/v<previous_minor_version>...v<new_version>
   ```
   Example: For v0.38.0, use `v0.37.0...v0.38.0` (NOT `v0.37.8...v0.38.0`)
   
   **Important**: Minor releases must reference the previous minor release (vX.Y.0), not the last patch release, to include all changes from the entire minor version cycle.

5. **Generate contributors list:**

   **⚠️ SIMPLIFIED APPROACH: Extract contributors from the generated changelog itself!**
   
   Since you've already generated the changelog with all PR authors correctly identified, simply extract GitHub usernames from the changelog entries:
   
   ```bash
   # Extract all GitHub usernames from the current release changelog,
   # filtering out CI/bot accounts that should not appear as human contributors.
   # This method is simpler and more reliable than extracting from git history.
   grep -oE '\[\*\*@[a-zA-Z0-9_/-]+\*\*\]' docs/changelogs/v<version>.md | \
     sed -E 's|\[\*\*@||; s|\*\*\]||' | \
     grep -viE '^(app/|.*\[bot\]$|cozystack-ci$|github-actions$|dependabot$|renovate$)' | \
     sort -u
   ```
   
   **⚠️ MANDATORY: Exclude bot/CI accounts from the human Contributors list.** Accounts whose login starts with `app/`, ends with `[bot]`, or matches `cozystack-ci`, `github-actions`, `dependabot`, or `renovate` represent automation, not human contributions, and must NOT appear under "Contributors". They may legitimately appear in **entry attribution** (e.g. a Renovate PR is attributed to `@app/renovate`) — but never in the contributors list.
   
   **Get all previous contributors (to identify new ones):**
   ```bash
   # Extract GitHub usernames from all previous changelogs (filtering out bot/CI accounts).
   # Exclude the current release file (v<version>.md) — otherwise current contributors
   # would also appear in the "previous" set, hiding real first-time contributors.
   find docs/changelogs -maxdepth 1 -name 'v*.md' ! -name 'v<version>.md' -print0 | \
     xargs -0 grep -hoE '\[\*\*@[a-zA-Z0-9_/-]+\*\*\]' | \
     sed -E 's|\[\*\*@||; s|\*\*\]||' | \
     grep -viE '^(app/|.*\[bot\]$|cozystack-ci$|github-actions$|dependabot$|renovate$)' | \
     sort -u > /tmp/previous_contributors.txt
   ```
   
   **Identify new contributors (first-time contributors):**
   ```bash
   # Get current release contributors from the changelog (filtering out bot/CI accounts)
   grep -oE '\[\*\*@[a-zA-Z0-9_/-]+\*\*\]' docs/changelogs/v<version>.md | \
     sed -E 's|\[\*\*@||; s|\*\*\]||' | \
     grep -viE '^(app/|.*\[bot\]$|cozystack-ci$|github-actions$|dependabot$|renovate$)' | \
     sort -u > /tmp/current_contributors.txt
   
   # Get all previous contributors, excluding the current release file
   # (filtering out bot/CI accounts)
   find docs/changelogs -maxdepth 1 -name 'v*.md' ! -name 'v<version>.md' -print0 | \
     xargs -0 grep -hoE '\[\*\*@[a-zA-Z0-9_/-]+\*\*\]' | \
     sed -E 's|\[\*\*@||; s|\*\*\]||' | \
     grep -viE '^(app/|.*\[bot\]$|cozystack-ci$|github-actions$|dependabot$|renovate$)' | \
     sort -u > /tmp/all_previous_contributors.txt
   
   # Find new contributors (those in current but not in previous)
   comm -23 <(sort /tmp/current_contributors.txt) <(sort /tmp/all_previous_contributors.txt)
   ```
   
   **Why this approach is better:**
   - ✅ Uses the already-verified PR authors from the changelog (no need to query GitHub API again)
   - ✅ Automatically handles backports correctly (original PR authors are already in the changelog)
   - ✅ Simpler and faster (no git log parsing or API calls)
   - ✅ More reliable (matches exactly what's in the changelog)
   - ✅ Works for both patch and minor releases
   
   **Add contributors section to changelog:**
   
   Place the contributors section at the end of the changelog, before the "Full Changelog" link:
   ```markdown
   ## Contributors
   
   We'd like to thank all contributors who made this release possible:
   
   * [**@username1**](https://github.com/username1)
   * [**@username2**](https://github.com/username2)
   * [**@username3**](https://github.com/username3)
   * ...
   
   ### New Contributors
   
   We're excited to welcome our first-time contributors:
   
   * [**@newuser1**](https://github.com/newuser1) - First contribution!
   * [**@newuser2**](https://github.com/newuser2) - First contribution!
   ```
   
   **Formatting guidelines:**
   - List contributors in alphabetical order by GitHub username
   - Use the format: `* [**@username**](https://github.com/username)`
   - For new contributors, add " - First contribution!" note
   - If GitHub username cannot be determined, you can skip that contributor or use their git author name
   
   **When to include:**
   - **For patch releases**: Contributors section is optional, but can be included for significant releases
   - **For minor releases (vX.Y.0)**: Contributors section is required - you must generate and include the contributors list
   - Always verify GitHub usernames by checking commit messages, PR links in changelog entries, or by examining PR details

6. **Add a comment with a link to the GitHub release:**
   ```markdown
   <!--
   https://github.com/cozystack/cozystack/releases/tag/v<new_version>
   -->
   ```

### 8b. Verifying claims against the code

Feature Highlights, the breaking-changes section (Migration and Upgrades in a patch release) and every upgrade note are instructions an operator follows during an upgrade. Check each statement in them against the tree at the upper-bound tag `<new>` (the rc tag in the promotion configuration; `<previous>` is the previous version's tag) with `git show <new>:<path>`, not against PR text: a PR description says what its author meant when it was written, and the code at the tag is what ships.

- **Identifiers come from the code.** Every Helm release name, namespace, value path, field type, flag, port, count and list named in an instruction is copied from the files at `<new>`. Write a value path the way its schema types it: a map field by key (`<field>.<key>.password`), never as a list (`<field>[].password`). A selector or a node label matters only where a template reads it: find the object that reads it before saying what breaks without it. A code comment is a claim to check, not evidence. If you cannot find an identifier in the tree, leave it out.
- **Upgrade behaviour comes from the migrations.** An upgrade from `<previous>` runs every `packages/core/platform/images/migrations/migrations/<N>` from `migrations.targetVersion` in `packages/core/platform/values.yaml` at `<previous>` up to one below its value at `<new>`. Read the header comment of each: it states what is carried over, what is not, and sometimes what the release notes must say. Every claim about existing clusters, instances or pools ("adopted without churn", "keep their value", "create X after upgrading") must agree with those scripts, and an object they do not touch (a template the migration does not pin, for example) is not preserved by them.
- **Keep the scope conditions.** Behaviour gated on a platform variant, a value or a version is stated with its condition. Migrations run only where `migrations.enabled` is true in the values files a variant renders, which `cmd/cozystack-operator/main.go` lists per variant: read the flag at `<new>` and name the variants a migration note applies to. A package that only some variants ship (`packages/core/platform/sources/`, `packages/core/platform/templates/bundles/`) affects only those. A default that follows another value (an issuer mode, a version floor) applies only while that value holds.
- **Required actions come from more than `!` commits.** Besides breaking-change commits, the breaking-changes section collects every sentence of a PR `release-note` block that asks the operator to act or warns of a roll, a lockout or an irreversible step; every upgrade or migration section a README or operations doc gained in the range (`git diff --name-only -G'^#+ .*([Uu]pgrad|[Mm]igrat)' <previous>..<new> -- ':(glob)packages/*/*/README.md' ':(glob)docs/**/*.md' ':(exclude)docs/changelogs'` lists the files); and every pod roll the upgrade causes on running workloads.

### 9. Verification and saving

**Check the written file.** Once the draft is in `docs/changelogs/v<new_version>.md`, run the checks in `docs/release/changelogs.md`, sections "Common changelog failure modes" and "Changelog pre-publish verification", with `PREV` and `NEW` set to this release's range. In the promotion configuration `NEW` is the rc tag while the file keeps its stable name, so read every `docs/changelogs/$NEW.md` and `docs/changelogs/v<new>.md` in those checks as `docs/changelogs/v<new_version>.md`. Fix in the changelog every problem they report. A link may answer 404 only if it is the file's own `releases/tag/v<new_version>` or `compare/...v<new_version>` link, whose tag does not exist yet, or, in a minor release, a `https://cozystack.io/docs/v<X.Y>/` link, whose docs go live with the release: check that page under `content/en/docs/next/` in cozystack/website instead. Check F also lists files the caller changed before you started; leave those alone. Then run `hack/validate-changelog.sh docs/changelogs/v<new_version>.md <new_version>` and fix what it reports.

**Before saving, verify completeness:**

**For ALL releases:**
- [ ] Step 5 completed: **ALL commits included** (including merge commits and backports) - do not skip any commits
- [ ] Step 5 completed: **Backports identified and handled correctly** - original PR author used, both original and backport PR numbers included
- [ ] Step 6 completed: Website repository checked for documentation changes WITH authors and PR links via GitHub CLI
- [ ] Step 6 completed: **ALL** optional repositories (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack) checked for tags during release period
- [ ] Step 6 completed: For ALL commits from additional repos, GitHub username obtained via GitHub CLI (not skipped). For commits with PR numbers, PR author used via `gh pr view` (not commit author)
- [ ] Step 7 completed: For EVERY PR in main repo (including backports), PR author obtained via `gh pr view <PR_NUMBER> --json author --jq .author.login` (not skipped or assumed). Commit author NOT used - always use PR author
- [ ] Step 7 completed: **Backports verified** - for each backport PR, original PR found and original PR author used in changelog
- [ ] Step 8 completed: Contributors list generated
- [ ] All commits from main repository included (including merge commits)
- [ ] User impact described for each change
- [ ] Format matches existing changelogs

**For patch releases:**
- [ ] All commits from the release period are included (including merge commits with backports)
- [ ] PR numbers match commit messages
- [ ] Backports are properly identified and linked to original PRs

**For minor releases (vX.Y.0):**
- [ ] All changes from patch releases (vX.Y.1, vX.Y.2, etc.) are included
- [ ] Contributors section is present and complete
- [ ] Full Changelog link references previous minor version (vX.Y.0), not last patch
- [ ] Verify all PRs from patch releases are included:
  ```bash
  # Extract and compare PR numbers
  PATCH_PRS=$(grep -hE "#[0-9]+" docs/changelogs/v<previous_minor>.*.md | grep -oE "#[0-9]+" | sort -u)
  MINOR_PRS=$(grep -hE "#[0-9]+" docs/changelogs/v<new_minor>.0.md | grep -oE "#[0-9]+" | sort -u)
  MISSING=$(comm -23 <(echo "$PATCH_PRS") <(echo "$MINOR_PRS"))
  
  if [ -n "$MISSING" ]; then
    echo "Missing PRs from patch releases:"
    echo "$MISSING"
    # For each missing PR, check if it's a backport and verify change is included by description
  fi
  ```

**Only proceed to save after all checkboxes are verified!**

**Save the changelog:**
Save the changelog to file `docs/changelogs/v<version>.md` according to the version for which the changelog is being generated.

**Then exit.** Do not commit, push, create a branch, or open a pull request — the caller handles all git and GitHub operations after you return. See the "Scope and boundaries" section at the top of this document.

### Important notes

- **After fetch with --force** local tags are up-to-date, use them for work
- **For release branches** always check original commits in `main` to get correct PR numbers
- **Preserve the format** of existing changelog files
- **Group related changes** logically
- **Be accurate** in describing changes, based on actual commit diffs
- **Check for PR numbers** and commit authors
- **CRITICAL - Get authorship from PR, not from commit**: 
  - **ALWAYS use PR author**: Extract PR number from commit message, then use `gh pr view <PR_NUMBER> --json author --jq .author.login` to get the PR author
  - Do NOT use commit author - the commit author (especially for squash/merge commits) is usually the person who merged the PR, not the person who wrote the code
  - For commits without PR numbers (rare), fall back to commit author: `gh api repos/cozystack/cozystack/commits/<commit_hash> --jq '.author.login'`
  - **Workflow**: Extract PR numbers from commits → Use `gh pr view` for each PR → Get PR author (the person who wrote the code)
  - Example: For PR #1507, the commit author is `@kvaps` (who merged), but `gh pr view 1507 --json author --jq .author.login` correctly returns `@lllamnyp` (who wrote the code)
  - Check existing changelogs for author name to GitHub username mappings
  - **Validation**: Before adding to changelog, always verify the author using `gh pr view` - never use commit author for PRs
-  **MANDATORY**: Always describe user impact: Every changelog entry must explain how the change affects end users, not just what was changed technically. Focus on user value and practical implications.

**Required steps:**

- **Additional repositories (Step 6) - MANDATORY**: 
  - **⚠️ CRITICAL**: Always check the **website** repository for documentation changes during the release period. This is a required step and MUST NOT be skipped.
  - **⚠️ CRITICAL**: You MUST check ALL optional repositories (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack) for tags during the release period. Do NOT skip any repository even if you think there might not be tags.
  - **CRITICAL**: For ALL entries from additional repositories (website and optional), you MUST:
    - **MANDATORY**: Extract PR number from commit message first
    - **MANDATORY**: For commits with PR numbers, ALWAYS use `gh pr view <PR_NUMBER> --repo cozystack/<repo> --json author --jq .author.login` to get PR author (not commit author)
    - **MANDATORY**: Only for commits without PR numbers (rare), fallback to: `gh api repos/cozystack/<repo>/commits/<hash> --jq '.author.login'`
    - **MANDATORY**: Do NOT skip getting GitHub username via CLI - do this for EVERY commit
    - **MANDATORY**: Do NOT use commit author for PRs - always use PR author
    - Include PR link or commit hash reference
    - Format: `* **[repo] Description**: details ([**@username**](https://github.com/username) in cozystack/repo#123)`
  - For **optional repositories** (talm, boot-to-talos, cozyhr, cozy-proxy, external-apps-example, ansible-cozystack), you MUST check ALL of them for tags during the release period. Use the loop provided in Step 6 to check each repository systematically.
  - When including changes from additional repositories, use the format: `[repo-name] Description` and link to the repository's PR/issue if available
  - **Prefer PR numbers over commit hashes**: For commits from additional repositories, extract PR number from commit message using GitHub API. Use PR format (`cozystack/website#123`) instead of commit hash (`cozystack/website@abc1234`) when available
  - **Never add entries without author and PR/commit reference**: Every entry from additional repositories must have both author and link
  - Group changes from additional repositories with main repository changes, or create separate subsections if there are many changes from a specific repository

- **PR author verification (Step 7) - MANDATORY**:
  - **⚠️ CRITICAL**: You MUST get the author from PR using `gh pr view`, NOT from commit
  - **⚠️ CRITICAL**: Extract PR numbers from commit messages, then use `gh pr view <PR_NUMBER> --json author --jq .author.login` for each PR
  - **⚠️ CRITICAL**: Do NOT use commit author - commit author is usually the person who merged, not the person who wrote the code
  - **⚠️ CRITICAL**: Do NOT skip this step for any PR, even if the author seems obvious
  - For commits without PR numbers (rare), fall back to: `gh api repos/cozystack/cozystack/commits/<hash> --jq '.author.login'`
  - This ensures correct attribution and prevents errors in changelog entries (especially important for squash/merge commits)

- **Contributors list (Step 8)**: 
  - For minor releases (vX.Y.0): You must generate a list of all contributors and identify first-time contributors.
  - For patch releases: Contributors section is optional, but recommended for significant releases
  - Extract GitHub usernames from PR links in commit messages or changelog entries
  - This helps recognize community contributions and welcome new contributors
- **Minor releases (vX.Y.0)**:
  - Must include **all changes** from patch releases of the previous minor version (e.g., v0.38.0 includes all changes from v0.37.1, v0.37.2, v0.37.3, etc.)
  - The "Full Changelog" link must reference the previous minor release (v0.37.0...v0.38.0), NOT the last patch release (v0.37.8...v0.38.0)
  - This ensures users can see the complete set of changes for the entire minor version cycle
  - **Verification step**: After creating the changelog, extract all PR numbers from patch release changelogs and verify they all appear in the minor release changelog to prevent missing entries
  - **Backport handling**: Patch releases may contain backports with different PR numbers (e.g., #1624 in patch release vs #1622 in main). For minor releases, use original PR numbers from main when available, but verify that all changes from patch releases are included regardless of PR number differences
  - **Content verification**: Don't rely solely on PR number matching - verify that change descriptions from patch releases appear in the minor release changelog, as backports may have different PR numbers

