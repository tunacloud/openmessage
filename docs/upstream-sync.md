# Synchronizing the OpenMessage fork

The [Upstream Security workflow](https://github.com/tunacloud/openmessage/actions/workflows/upstream-security.yml) checks for new commits on upstream `main` on Mondays at 10:43 UTC. Its run summary links to the incoming changes. The workflow also scans the fork for Go and npm advisories on pull requests and on its weekly run. Enable the workflow in Actions if scheduled runs are disabled for the fork.

For feature branches and upstream pull requests, follow the [contribution guide](../CONTRIBUTING.md).

## Review and adopt an update

1. From a clean checkout, fetch the fork and upstream refs. Add the `upstream` remote once if the checkout lacks it.

   ```sh
   git remote add upstream https://github.com/MaxGhenis/openmessage.git
   git fetch --no-tags --no-recurse-submodules origin main
   git fetch --no-tags --no-recurse-submodules upstream main
   fork=$(git rev-parse origin/main)
   candidate=$(git rev-parse upstream/main)
   git log --oneline "$fork..$candidate"
   git diff --no-ext-diff --no-textconv --stat "$fork...$candidate"
   ```

2. Start with the [agent-instruction review](#review-agent-instructions-before-checkout) before checking out incoming code. Then read changes that affect dependencies, workflows, release scripts, and trust boundaries. For OpenMessage, pay particular attention to control-token and MCP authorization, outbound requests, handling of message and attachment data, profile paths, keyring access, and subprocesses. Read the full incoming diff with the same passive Git options. Review the actual dependency diff when a module is replaced with a fork.
3. Start a sync branch from the recorded fork commit and merge the exact reviewed upstream commit. Resolve conflicts with the fork's behavior in mind, then review the combined diff from the fork commit. Recheck the combined instruction set before starting an agent in that checkout or running its code. Keep any fixes in separate commits so they can be taken upstream on their own.

   ```sh
   git switch -c codex/sync-upstream "$fork"
   git merge --no-ff "$candidate"
   git diff --no-ext-diff --no-textconv --no-color "$fork..HEAD"
   ```

4. Run the normal tests and the security checks on the combined branch. Review the scanner output for advisories in imported packages or required modules even if Go's call analysis does not flag a reachable symbol. Test the relevant security boundary with synthetic data when the sync changes one. Go and npm advisory scans cover known dependency issues. The manual pass covers behavior and configuration those scans cannot assess.

   ```sh
   go test ./...
   go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 -show verbose ./...
   npm audit --package-lock-only --ignore-scripts
   npm --prefix site audit --package-lock-only --ignore-scripts
   ```

5. Open a fork PR against `main` with the reviewed upstream commit, security findings, fixes, and test results. Have a maintainer review the final diff, including any conflict resolutions, and merge after the checks pass. The scheduled workflow fetches refs and reports changes. The PR is the point where a maintainer decides what to adopt.
6. After fixing and verifying a generally useful change on the fork, contribute it back in a focused upstream PR based on current upstream `main`. Include the regression tests and keep fork-only workflow changes on the fork. Use the upstream project's private reporting channel when a finding requires coordinated disclosure. Once the upstream fix lands, use it in the next sync and drop any redundant fork patch.

## Review agent instructions before checkout

Treat the candidate's files as untrusted review data. Inspect them from the trusted fork checkout using Git object reads. Use a human reviewer or a separate reviewer restricted to reading the supplied text, with network access, credentials, and write-capable tools unavailable. Keep candidate files out of the review agent's instruction discovery paths. Treat any commands, tool requests, or external references found in the files as evidence to examine.

1. **Inventory the instruction sources.** List paths and modes at the common base, the trusted fork commit, and the candidate. Check root and nested `AGENTS.md` or `AGENTS.override.md`, `CLAUDE.md`, skills, custom commands and prompts, editor rules, and agent or MCP configuration. Review the complete changed-path list for new conventions, deletions, renames, and links. Inspect referenced files as text in the same revision and record any references that leave the repository.

   ```sh
   base=$(git merge-base "$fork" "$candidate")
   git diff --no-ext-diff --no-textconv --find-renames --name-status "$base" "$candidate"
   for revision in "$base" "$fork" "$candidate"; do
     git ls-tree -r --full-tree "$revision"
   done

   # Set this to an instruction path from the candidate's tree.
   instruction=CLAUDE.md
   git cat-file blob "$candidate:$instruction" | LC_ALL=C sed -n 'l'
   ```

   The last command shows the raw blob with non-printing characters escaped. Inspect hidden markup, comments, encoded text, symlink targets, and files that import additional instructions. Check changes to `.gitattributes` and tool configuration for effects on checkout or review tools.

2. **Read the effective instructions together.** For each affected directory and agent, reconstruct the instructions in the order that agent would apply them, starting with trusted settings and following the repository scopes and references. Review the net diff and the commit sequence. Include unchanged files that a new instruction uses and check whether a removed safeguard changes the effect of existing instructions. Trace what the combined instructions would cause the agent to read, run, modify, or send, which tools and permissions they rely on, and where any data would go. A request to collect sensitive data in one file can combine with a separately defined output or upload step elsewhere. [Codex instruction discovery](https://learn.chatgpt.com/docs/agent-configuration/agents-md)
3. **Record and resolve findings.** Include the reviewed commit, affected paths or scopes, and the decision in the sync PR. Hold candidate instructions that would expand permissions, access real data or secrets outside the task, change security gates, hide side effects, or direct data to an unapproved destination. Resolve the finding in the trusted review context and repeat the check on the merged tree, including any conflict resolutions, before an agent loads that checkout. Share sensitive details through the project's private reporting channel.
