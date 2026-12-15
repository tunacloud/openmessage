# Contributing to OpenMessage

Start each change from the base it will be reviewed against. Use TunaCloud’s `main` for work on the fork and MaxGhenis’s `main` for upstream PRs.

## Set up the remotes

| Remote | Role |
| --- | --- |
| `origin` | The TunaCloud fork. Fetch its `main` and push branches for fork PRs. |
| `upstream` | MaxGhenis’s OpenMessage repository. Fetch its `main` for integrations and upstream PRs. |
| `personal` | Your personal GitHub fork of upstream. Push the branches that will open PRs against MaxGhenis’s repository. |

In a TunaCloud checkout, add any missing remotes once. Replace `YOUR-LOGIN` with your GitHub login.

```sh
git remote add upstream https://github.com/MaxGhenis/openmessage.git
git remote add personal git@github.com:YOUR-LOGIN/openmessage.git
```

## Work on the fork

Create a worktree for each change so concurrent work can keep its own branch and working files. Run these commands from the repository checkout and choose a directory name specific to the change.

```sh
git fetch --no-tags origin main
git worktree add --no-track -b codex/my-change ../openmessage-worktrees/my-change/openmessage origin/main
cd ../openmessage-worktrees/my-change/openmessage
```

If you're moving work out of an older checkout, identify which changes have already landed and transfer only the outstanding patches. Keep the original checkout until you verify where each pending change belongs.

| Change | Where to start |
| --- | --- |
| Command or daemon configuration | `cmd/` |
| Bridge contracts, capabilities, and platform adapters | `internal/bridge/` and `internal/bridgeadapters/` |
| Incoming events and their persisted representation | `internal/ingest/` and `internal/storage/sqlite/` for v2, `internal/db/` for legacy |
| Read models for web and MCP | `internal/v2read/` and `internal/readsource/` |
| HTTP routes or browser UI | `internal/web/` and `e2e/` |
| MCP tools | `internal/tools/` |

Run the tests for the packages you touched, then run the broader checks for the behavior you changed. A change to message storage or routing can affect both legacy and v2 readers. Use the demo server or test fixtures for browser checks. [Development commands](README.md#development)

Review the branch diff before pushing it to the fork. Keep generally useful changes in separate commits so they can be carried upstream independently.

```sh
git diff --check origin/main...HEAD
git diff --stat origin/main...HEAD
git push -u origin HEAD
```

## Take a verified change upstream

After validating the fix on the fork, put the relevant commits on a fresh branch from upstream `main`. In the example below, replace `SHA_FROM_FORK_PR` with the commit you want to contribute.

```sh
git fetch --no-tags upstream main
git worktree add --no-track -b codex/my-change-upstream ../openmessage-worktrees/my-change-upstream/openmessage upstream/main
cd ../openmessage-worktrees/my-change-upstream/openmessage
git cherry-pick -x SHA_FROM_FORK_PR
git log --oneline upstream/main..HEAD
git diff --check upstream/main...HEAD
git diff --stat upstream/main...HEAD
```

Resolve conflicts using upstream’s contracts and conventions, then check the full diff for dependencies on fork-only behavior. Rerun the affected tests in this worktree. Push the branch to your personal fork and open a PR against `MaxGhenis/openmessage:main`. Include the behavior change, the tests, and a link to the fork PR when it provides useful context.

```sh
git push -u personal HEAD
```

When the change lands upstream, reconcile the fork’s copy during the next sync. [Upstream sync checklist](docs/upstream-sync.md)
