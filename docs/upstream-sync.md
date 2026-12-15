# Synchronizing the OpenMessage fork

The [Upstream Security workflow](https://github.com/tunacloud/openmessage/actions/workflows/upstream-security.yml) checks for new commits on upstream `main` on Mondays at 10:43 UTC. Its run summary links to the incoming changes. The workflow also scans the fork for Go and npm advisories on pull requests and on its weekly run. Enable the workflow in Actions if scheduled runs are disabled for the fork.

For feature branches and upstream pull requests, follow the [contribution guide](../CONTRIBUTING.md).

## Review and adopt an update

1. From a clean checkout, fetch the fork and upstream refs. Add the `upstream` remote once if the checkout lacks it.

   ```sh
   git remote add upstream https://github.com/MaxGhenis/openmessage.git
   git fetch --no-tags origin main
   git fetch --no-tags upstream main
   fork=$(git rev-parse origin/main)
   candidate=$(git rev-parse upstream/main)
   git log --oneline "$fork..$candidate"
   git diff --stat "$fork...$candidate"
   git diff "$fork...$candidate"
   ```

2. Before running incoming code, read changes that affect dependencies, workflows, release scripts, and trust boundaries. For OpenMessage, pay particular attention to control-token and MCP authorization, outbound requests, handling of message and attachment data, profile paths, keyring access, and subprocesses. Review the actual dependency diff when a module is replaced with a fork.
3. Start a sync branch from the recorded fork commit and merge the exact reviewed upstream commit. Resolve conflicts with the fork's behavior in mind, then review the combined diff from the fork commit. Keep any fixes in separate commits so they can be taken upstream on their own.

   ```sh
   git switch -c codex/sync-upstream "$fork"
   git merge --no-ff "$candidate"
   git diff "$fork..HEAD"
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
