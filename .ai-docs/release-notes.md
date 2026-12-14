# Release Notes Mechanism

This document describes how release notes are produced for **Morpheus-Lumerin-Node**. It explains the curation workflow, the merge-commit settings that must remain unchanged, and how the curated body reaches the final GitHub Release.

## Who writes the curated body and where

- A maintainer opens a **promote PR** from `dev` into `test` with the title `promote: ...`. The PR body is a summary of the `dev` changes being shipped.
- A maintainer opens a **Release PR** from `test` into `main` with the title `Release vX.Y.Z — <themes>` and a body summarizing what the release delivers.
- Feature/fix PRs target `dev`; their bodies are **not** published directly.

## Merge setting that must stay

The repository merge-commit settings are:

- `merge_commit_title=PR_TITLE`
- `merge_commit_message=PR_BODY`

When a promote or Release PR is merged with a merge commit, these settings cause the curated PR body to become the body of the merge commit. The merge commit message consists of the PR title, a blank line, then the PR body.

**Squash and rebase merges, or changing these settings, would put something other than the curated body in the release and must never be used for these PRs.**

## How the body reaches the release

1. A promote or Release PR is merged with a merge commit.
2. The release job (`.github/workflows/build.yml`, the **UI-Release** job) runs on push to `test` (pre-release) or `main` (full release).
3. The job writes a notes file containing:
   - For a full release: a download table, then a `---` rule, then `## 📝 Release Notes`, then `git log -1 --pretty=format:%B` of the pushed merge commit.
   - For a UI-only release: the desktop-update download section, then the same block.
4. The job calls `gh release create --notes-file <file>` with the notes file content.

Nothing is released from `dev`.

## Checklist for the promote / Release PR author

- [ ] Open the PR with the correct title format (`promote: ...` or `Release vX.Y.Z — <themes>`).
- [ ] Write the PR body as a concise summary of what ships (feature/fix PR bodies into `dev` are not published).
- [ ] Merge using **merge commit** (not squash or rebase).
- [ ] Leave the commit title and body unedited in the merge dialog — the merge-commit settings will use the PR title and body automatically.
- [ ] `Refs #N` lines are not required in promote/Release bodies; the issue tracker ignores these commit messages (see `.ai-docs/issue-tracker.md`).
