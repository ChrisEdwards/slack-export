---
name: upgrade-slackdump
description: Upgrade or review Slackdump versions in slack-export. Use for CLI, Go reader, bundled release or installer version changes, and for verifying archive compatibility after deduplication.
---

# Upgrade Slackdump in slack-export

Slackdump writes SQLite through an external executable. The exporter reads it through a Go library compiled into `slack-export`. A successful resume and unchanged message counts can still hide missing Markdown replies. In the 4.6.0 upgrade, the old reader lost 120 entire files after exact deduplication. See commit `0e191a4` for the fix.

## Align the versions

1. Check the target tag, upstream migrations, reader queries and release notes. Verify the revision of any local upstream checkout. Check the target CLI's `help resume` and `help tools dedupe` for flag changes.
2. Update `github.com/rusq/slackdump/v4` in `go.mod`, run `go mod tidy` and inspect `go.sum` and dependency changes. The release workflow derives the CLI tag from that module and checks both binaries before publishing. Match the install command in `cmd/slack-export/main.go` and the manual instructions in `README.md`. Verify the published pair with `INSTALL_DIR="$(mktemp -d)" sh install.sh` and inspect the reported versions.
3. Review `MinSlackdumpVersion` in `internal/export/slackdump.go` separately. It controls which PATH binaries qualify. Raise it and adjust selection tests only if compatibility requires it. Check the fallback beside the executable, especially when `slackdump version` reports an unknown development build.
4. Confirm bootstrap, daily resume and full sweeps still pass `-files=false`. Preserve thread fetching, scoped entity lists via `@file` and the distinction between daily sync and full-sweep dedupe. Run `make check-test` and `make build`. Inspect the reader with `go version -m ./slack-export` and the actual CLI with `slackdump version` or `go version -m` on its path.

## Prove archive compatibility

Use a representative fixture or a consistent snapshot taken under the archive lock or via SQLite backup. Copy the channel-name mapping too. Keep test data private and outside Git. Opening an archive with a new reader can migrate it. Keep an untouched original and separate writable copies for each run.

* Render the old exporter on the original snapshot and the candidate exporter on an equivalent copy. Investigate missing files, removed lines and changed edits. Account for intentional improvements separately.
* Run the candidate exporter on equivalent copies before and after the candidate CLI's **exact** dedupe. For v4.6.0, run `slackdump tools dedupe -mode exact -execute <copy-directory>` on the disposable copy, then omit `-execute` to check remaining duplicates. The command takes the directory containing `slackdump.sqlite`. Avoid `message-key` because it collapses differing payloads.
* For each render use a fresh output directory, the same time zone, explicit seed date and end date. The archive root contains the workspace subdirectory. For example, run the following from the repository with the variables set to isolated paths.

```sh
SLACK_EXPORT_ARCHIVE_DIR="${archive_root:?}" SLACK_EXPORT_OUTPUT_DIR="${output_dir:?}" \
  SLACK_EXPORT_SEED_DATE="${seed_date:?}" SLACK_EXPORT_TIMEZONE="${timezone:?}" \
  ./slack-export render --full
```

* Compare relative paths and file bytes across the two candidate renders. Require identical, nonempty output for exact dedupe. Check SQLite integrity and distinct channel/timestamp pairs. Exercise same-day broadcasts, late replies, edited broadcasts and threads whose only surviving copy is in one chunk. See `internal/export/renderer.go` and `TestSameDayBroadcastSurvivesExactDedupe`. Compare runtime too. If rendering slows after index migrations, test `ANALYZE` on a copy.

## Roll out within scope

A repository upgrade alone leaves live data and installed tools untouched. Report any untested checks or unexplained differences. Keep the original archive in service if comparisons fail. For an authorized deployment, verify a restorable backup and the previous binaries, coordinate with the archive lock, and confirm the scheduler resolves the intended pair. Verify a normal incremental sync completes, renders changed dates and keeps downloads disabled. Treat live dedupe and full sweeps as separate operations requiring scope from the user.
