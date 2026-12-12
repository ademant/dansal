---
name: release
description: Release a dansal version (vX.Y.Z): what "bump to vX.Y.Z" / "release" / "tag" means here, pre-release check of the full E2E suite, tagging, watching the release run, and what to do when a tag run fails. Use when the user asks to bump, tag or release a version, or why GitHub shows no new release.
---

# Release (tag → release.yml → GitHub release)

WHAT SETS THE VERSION
- Only the git tag `vX.Y.Z`. Binaries get it from `git describe --tags` at build time (Makefile `VERSION`); untagged main builds report `v<last tag>-<n>-g<sha>`.
- `publiccode.yml` (`softwareVersion`, `releaseDate`) is catalogue metadata only. Bumping it changes no version. No other file carries the version.
- So "bump to vX.Y.Z" = create and push the tag. Say that up front; a PR that only edits `publiccode.yml` is not a bump (v1.8.1 was prepared that way and never tagged).
- Pushing a tag publishes (release run → GitHub release + .deb). Needs the user's explicit yes for that tag on that commit; approval of an earlier tag doesn't carry over.

WHAT THE TAG RUN DOES (`.github/workflows/release.yml`)
- Quality (gofmt, vet, govulncheck, `go test ./...`, build) + `E2E (full)` (calls `e2e.yml` with suite=full: every journey on desktop AND mobile, @public-smoke on firefox/webkit/webkit-iphone, WCAG sweep). `Package (.deb)` + "Create GitHub release" run only if both pass.
- PRs and pushes to main run only the E2E smoke subset → full-suite problems first show on the tag run. The full suite also runs nightly (03:00 UTC) and on manual dispatch.
- The tag run uses the workflow files AND code of the tagged commit. Re-running a failed tag run only helps for flaky failures; a CI/code fix needs a new tag.

STEPS
1. Pre-check main is green: `gh run list --branch main --limit 6`; last nightly full E2E: `gh run list --workflow e2e.yml --event schedule --limit 3` (`scripts/ci-failures.sh <run-id>` if red). Optional full run on main before tagging: `gh workflow run e2e.yml --ref main -f suite=full`.
2. Next version: `git ls-remote --tags origin 'v*'` and `gh release list` (tags without a release exist: v1.8.0, v1.8.2, v1.8.3 failed their runs). Never reuse or move a pushed tag; a failed tag stays without a release and the fix ships as the next patch.
3. Tag the exact commit the user approved, annotated: `git switch main && git pull --prune && git tag -a vX.Y.Z -m "vX.Y.Z" <sha> && git push origin vX.Y.Z`.
4. Watch: `gh run list --workflow release.yml --limit 1` → run id; wait in the background (full E2E ≈ 10–15 min), then `gh release view vX.Y.Z --json tagName,publishedAt,assets`.
5. Failed → `scripts/ci-failures.sh vX.Y.Z` (failed jobs, Playwright tests still failing after retry with their errors, go test FAIL lines; works while the run is in progress).
   - Same test fails on desktop and mobile and again on `gh run rerun <id> --failed` → real bug: discuss → issue → fix → new patch tag.
   - Fails once, passes on rerun → flaky; rerun is enough to publish, note it.
6. `publiccode.yml`: bump `softwareVersion`/`releaseDate` with the next change that goes through a PR, or in its own PR if the user wants it in the tagged commit; not required for the tag.
7. Deploying the release is separate (deploy skill, only when asked).

KNOWN TAG-RUN FAILURE CAUSES (fixed; recognise them if they return)
- "Too many login attempts" in many specs: CI E2E instance must raise `login_rate_limit` (packaging default 5/min per IP), like `rate_limit`/`account_mutation_rate_limit` (#2128, e2e.yml).
- Test passes Mon–Thu, fails Fri–Sun: index fixtures put events on later days late in the week; in the full suite those are beyond the first 100 upcoming events and go through the load-more paths (#2132: markers there lacked `title`).
- `go.mod requires go >= X (running go Y; GOTOOLCHAIN=local)`: a workflow pins `go-version` instead of `go-version-file: go.mod` (#2126).
