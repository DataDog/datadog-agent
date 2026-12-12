---
name: resolve-sync-conflict
description: >-
  Resolve a merge conflict while importing public DataDog/datadog-agent main into
  internal ddoghq/datadog-agent main, when the hourly sync workflow failed and
  disabled itself. Prepares and verifies the resolution, then publishes it with
  one command once the human approves.
---

# Resolve an internal main sync conflict

**Ownership:** maintained by `@DataDog/agent-devx`.

Internal `main` is a stable integration branch. The hourly workflow merges public
`main` without rebasing or force-pushing existing internal history. On a conflict
it leaves remote main unchanged, disables itself, and alerts `#agent-devx-ops`.

Prepare and verify the resolution, then publish it only after the human
explicitly approves that exact merge (step 5). Never push or enable the workflow
any other way.

## 1. Start a fresh merge

Use a `ddoghq/datadog-agent` clone, where the sync script and workflow live;
this public source repository only carries the shared skill. First check:

```bash
tools/ci/sync-public-main.sh --help
```

The help must describe **merging**, not rebasing. If it still describes a rebase,
stop: the merge-based sync implementation must land internally before using this
procedure. Then run:

```bash
tools/ci/sync-public-main.sh --manual
```

Work in the printed worktree. Do not reuse a worktree prepared by the former
rebase workflow: keep any valuable resolution notes, then start a fresh merge.
The script stores the original and upstream SHAs in worktree-specific state.

## 2. Understand both sides

```bash
base=$(git merge-base refs/sync-public-main/origin refs/sync-public-main/upstream)
git diff "$base" refs/sync-public-main/origin -- <file>
git diff "$base" refs/sync-public-main/upstream -- <file>
```

During this merge, **ours is internal** and **theirs is public upstream**.
Resolve hunk by hunk, preserving internal adaptations and upstream changes.
Do not replace whole files with either side unless you have checked all changes.
Retain internal CI identities and the public Go module/import paths. If upstream
removed or moved edited code, follow the new structure and explain the resolution.

The script keeps a **rewrite table**: files whose internal content is expected to
be a deterministic rewrite of the upstream file (identity mappings such as the
ddoghq organization and repository names). `.github/CODEOWNERS` is one entry;
so are the `tasks/` files whose only internal change is repo identity. For each
entry, the script regenerates the file from upstream and resolves its conflicts
only when the old internal file exactly matches that rewrite at the merge base;
otherwise the file stays conflicted for manual resolution.

- If a file in the table stays conflicted, the internal file has changes beyond
  the rewrite (or upstream moved it): resolve it manually and preserve those
  internal changes.
- If a new personal handle or identity has no mapping, ask for its internal
  account and add it to the script's rewrite rules before regenerating; do not
  silently publish public personal handles.
- When the same file conflicts again later with only identity lines, add it to
  the rewrite table in `tools/ci/sync-public-main.sh` (with rules that reproduce
  the internal file from upstream) instead of hand-resolving the same class
  repeatedly. Prefer shrinking the table upstream: when the internal-only change
  can be expressed with the public `GITHUB_ORG` / `GITHUB_REPO_NAME` /
  `PUBLIC_GITHUB_REPO_NAME` constants, upstream that refactor to
  DataDog/datadog-agent instead, so the internal file becomes identical to
  upstream and never conflicts.

Scan newly imported CI configuration for new public repository identity references
that Git merged cleanly. Retain public Go imports, documentation links, dependency
repositories, and explicit public-source remotes. Explain any additional internal
identity rewrites in the hand-over.

## 3. Finish the merge

```bash
git diff --check
git add <resolved-files>       # or git rm for accepted deletions
git merge --continue
```

To abandon this attempt: `git merge --abort`. Never rebase, reset, squash, or
force-push internal main to resolve the sync.

## 4. Verify

```bash
tools/ci/sync-public-main.sh --continue --dry-run
git show --stat HEAD
git diff refs/sync-public-main/origin HEAD   # changes introduced into internal main
```

The dry run checks that both the original internal tip and the captured public
tip remain ancestors and that the working tree is clean. It also warns when the
active `gh` account cannot bypass the rulesets on main. Run checks appropriate
to the resolved files. Report each resolution and any additional identity rewrites.

## 5. Publish once approved

Run the publication yourself only when the help from step 1 mentions the bypass
check. With an older script, hand the human the command below and stop there.

Ask the human whether to publish. Your question names what they approve:

- the merge SHA (`Resulting internal main` in the dry run) and the target,
  internal `ddoghq/datadog-agent` `main`;
- the publishing account, from `gh api user --jq .login`;
- the dry-run result, including any bypass warning, and the checks you ran;
- each resolution and any additional identity rewrites.

An approval covers only that SHA and that account. On an explicit yes, run this
single command, with the script path and worktree in full:

```bash
<clone>/tools/ci/sync-public-main.sh --continue --workdir <worktree>
```

It checks that the active `gh` account can bypass the rulesets on main, pushes
normally, re-enables the workflow, and removes the worktree.

When it stops before pushing because the account cannot bypass the rulesets,
ask the human to get the admin role on `ddoghq/datadog-agent` or to
`gh auth switch` to their ddoghq account. Never change roles or permissions
yourself. Once they have, rerun the dry run and ask for approval again, naming
the now-active account.

If internal main advanced meanwhile and the push is rejected, start a fresh
`--manual` merge from the updated main and reapply the reviewed resolution. The
result can differ on the new base: verify it again (step 4) and ask for approval
of the new SHA. Never force the push.

## 6. Report the outcome

Read the command's output and report each part separately, so that a partial
failure is not retried as a whole:

```text
Published internal main <new-sha> (was <old-sha>) as <login>.
Workflow: re-enabled.
Worktree: removed.
```

When the push succeeded, never rerun `--continue`; finish only the parts that
failed:

```text
Published internal main <new-sha> (was <old-sha>) as <login>.
Workflow: NOT re-enabled. Run: gh workflow enable sync-public-main.yml --repo ddoghq/datadog-agent
Worktree: kept, it holds notes.txt. Save it, then: git worktree remove --force <worktree>
```
