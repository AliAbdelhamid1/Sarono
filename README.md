# Sarono

Sarono watches disk space on your Mac, flags sudden drops, and shows which
caches grew. When space runs low, it can clear old package downloads,
build artifacts and selected app caches from categories you approve. It runs locally without
administrator privileges. The scanner and periodic check also run on Linux.

The name comes from the Greek **σαρώνω** (*sa-RO-no*), meaning both
“to scan” and “to sweep.”

## Get started

Build with Go 1.25 or newer. The resulting binary has no third-party
dependencies. Keep it in a stable location while monitoring is enabled.

```sh
git clone https://github.com/AliAbdelhamid1/Sarono.git
cd Sarono
mkdir -p "$HOME/.local/bin"
go build -trimpath -o "$HOME/.local/bin/sarono" .
"$HOME/.local/bin/sarono" scan
```

The examples below assume `~/.local/bin` is on your PATH.
Run `./sarono` instead if you're using a binary in the current directory.

### Monitor on macOS

```sh
sarono enable
sarono status
sarono disable
```

`enable` starts a per-user login agent immediately. Without `--auto`, it only
reports. The agent runs while you are logged in and the Mac is awake.
Notifications use macOS's AppleScript notification service. Check your
notification settings if banners don't appear. Use `status` to see the last
reading, recent changes, scan gaps, and cleanup results even without banners.

### Find large files and folders

```sh
sarono large
sarono large --min-mib 1024 --limit 10
sarono large --path .cache
sarono large --path Downloads
```

`large` ranks the 15 biggest folders, nested build or dependency directories,
and individual files in separate lists. The default minimum is 512 MiB
of allocated space regardless of age. Folder totals include the nested rows
and files, so avoid adding the lists together. Large items are **read-only**.
Their size alone never makes them eligible for removal.

The default view groups items by top-level home folder and breaks out
common storage locations such as app support, developer tools and caches.
On macOS it skips Desktop, Documents, Downloads, media folders, Trash and
most of Library to avoid privacy prompts. Pass a home-relative directory
to `--path` for its immediate subfolder totals and a recursive file search.
Use `--path .` to request a full home scan, which may trigger permission
prompts. The scanner skips symlinks, other owners and other volumes.
It counts hard-linked data once, under the first path encountered.

`scan --deep` includes these lists. With `enable --deep`, the daily scan
saves the top paths and sizes locally for `sarono status`. A new entry
or growth of at least 512 MiB since the previous ranking triggers an
alert with counts. Only the local report shows the large-item paths.

### Find temporary builds and caches

Run `sarono temp` to see sizes by folder and type. Use `sarono temp --files`
for individual paths. This read-only inventory includes files of any age,
including running programs and the only copy of a benchmark. Never
assume the whole folder is disposable.

Sarono checks your files in `/private/tmp` on macOS or `/tmp` on Linux.
It looks up to three directories deep for Rust compiler caches marked by
`.rustc_info.json` and Swift module caches, then follows recognized build
layouts up to ten levels deep. In the first two directory levels and the
root, it checks executable and gzip headers for Mach-O and ELF binaries.
It never runs them. It also recognizes Next.js webpack, ESLint and
TypeScript cache files under `.next/cache` in temporary builds and the
home cache roots (`~/.cache` and, on macOS, `~/Library/Caches`).

`sarono scan --deep` includes this report. With `enable --deep`, Sarono
refreshes it during cache scans, normally hourly. It alerts at 512 MiB
and again after another 512 MiB of growth. A drop lowers the baseline.
`sarono status` shows the 15 largest groups and the size of other old
package and app caches outside your automatic cleanup selection.
Use `sarono scan --days 7 --files` to review those older caches.

### Automatic cleanup of temporary compiler caches

Preview the narrower set of files eligible for removal with
`sarono scan --auto temp --days 7 --files`. To include idle Rust worktrees
and keep deep monitoring on a Mac, use the following settings after
disabling any existing login agent.

```sh
sarono enable --deep --auto rust,temp --days 7 --min-free 25
```

The `temp` category checks compiler caches on the home volume under the
system temporary directory. It requires a Rust cache marker
(`.rustc_info.json`) and existing Cargo profile locks for Rust, or
`modules.timestamp` in a recognized Swift cache. Only Rust compiler
intermediates and hashed Swift and Clang module files qualify.
Executables, archives, Next.js caches, source files and directories stay
outside automatic temporary cleanup.

A recently used regular file anywhere in the cache protects the group.
Sarono skips Git checkouts and checks for open files and working
directories in the enclosing temporary workspace with `lsof`. It repeats
these checks, compares the cache contents with the scan and holds Cargo
locks during Rust cleanup. A failed check leaves the cache alone.
Swift has no equivalent Cargo lock. Timestamps and visible processes can
miss activity, especially with containers or shared builds. Leave `temp`
disabled for those workloads. The category works without `--deep`.

Temporary caches follow `--days` by default. To trim them sooner while
keeping the longer period for Rust worktrees and every other category,
add `--temp-hours`. It accepts 24 hours up to the `--days` period and
requires `temp` in `--auto`. Preview first, then disable and re-enable
the login agent to change its settings.

```sh
sarono scan --auto rust,temp --days 3 --temp-hours 24 --files
sarono enable --deep --auto rust,temp --days 3 --temp-hours 24 --min-free 25
```

The shorter period changes only how long a temporary cache must sit idle.
Every file in the cache must still be older than it by both access and
modification time, and the marker, lock, open-file, Git and recheck rules
above still apply. The 5 GiB daily limit stays shared with the other
categories. With a 24-hour window, a paused build may need to recompile
if its temporary cache is removed.

With `--auto temp`, `sarono scan` shows the eligible size or protection
reason for each temporary compiler cache. Recent activity includes the
last access or modification time. `sarono status` shows the 15 largest
temporary groups from the last scan.

### Review cleanup candidates

Run `sarono scan --deep` to include a review in a cache preview. Use
`sarono enable --deep` to add a daily review to the five-minute monitor.
The monitor alerts when the review finds selectable items and the count or
displayed size changes. `sarono status` shows the last summary. A review finding
**never authorizes deletion**. Automatic cleanup applies separate rules to
individual cache files in the categories you enable.
The macOS login agent skips Downloads so a permission prompt there cannot
stall monitoring. Run `sarono review` manually to include downloaded installers.

```sh
sarono review
sarono review --projects Work --days 14
sarono review --clean
```

Review uses a separate 30-day cutoff. Only `review --days` changes it
(minimum 7). To use the same settings for removal, repeat any custom flags
with `--clean`. Select one numbered item, check the warning and type
`DELETE`. Press Return to cancel. Sarono repeats the checks before acting.
**Manual cleanup is permanent and has no size limit.** Close relevant apps
and back up anything you cannot reproduce. A failed cleanup may be partial.

| Review area | What Sarono checks |
| --- | --- |
| Node dependencies | Stale `node_modules` in projects with a package manifest and lockfile |
| Build output | Cargo and Tauri `target`, Next.js, Nuxt, Turborepo, SwiftPM and Xcode build intermediates |
| Docker | Local engine estimates for images and build cache. Each action prunes a group of old dangling images or unused build cache. Tagged images, containers and volumes are preserved. |
| Xcode simulators | Individual unavailable, shut down devices in the default location. Deletion includes the device’s app data. |
| App versions and installers | Older versioned Claude and Cursor Agent executables, keeping the active and two newest versions. Also installer formats and disk images in Downloads and recognizable Homebrew downloads. |
| AI worktrees | Broken Git pointers in Codex and Claude worktrees. Only recognizable stale Python virtual environments are offered for orphan cleanup. The checkout stays in place. |

Sarono looks at projects directly under your home directory and up to
three levels below common folders such as `Projects`, `Developer`, `src`
and `code`. Add another home-relative directory with `--projects`. Recent
source changes, missing rebuild markers, tracked output or an unreadable
Git index block ordinary project cleanup. A dash marks a protected item.
Review checks file metadata again before removal. It can unlink symlinks
inside a selected tree without following their targets. A stale directory
can still contain local edits, pinned tools or unique data.

Git, Docker and Xcode checks use installed command-line tools. Docker totals
cover all ages and can exceed what a prune frees. Docker applies the age
filter at cleanup time. Dangling images can include local builds. Simulator
checks use device metadata timestamps. Missing services can leave gaps in
the report. Run `sarono review` to see detailed findings and diagnostics.

### Opt in to automatic cleanup

Preview the exact categories and age limit you want. Disable an existing
agent before changing its settings.

```sh
sarono scan --auto go,pip,brew,vsix,code --days 7 --files
sarono enable --auto go,pip,brew,vsix,code --days 7 --min-free 25
```

**Enabling automatic cleanup can permanently delete eligible files on the
first check.** There is no Trash or undo. Future checks evaluate the current
files, so the preview can change. Select only caches you can rebuild or
download again. Package availability can change and offline builds may fail.
Clearing web caches can increase network use or make cached content unavailable
offline. Close the relevant apps before testing cleanup.

New commands use a 25 GiB free-space target and seven-day retention period.
The 5 GiB daily cap applies to all automatic cleanup after upgrading.
Existing login agents keep their explicit settings until you disable and
re-enable them. Use `--min-free 15` to keep the previous space target.
Preview a shorter window with `sarono scan --days 3` before opting in.

### Rust build caches in idle worktrees

Run `sarono rust` for a fresh, read-only check of supported Git worktrees.
It shows the total size of each target, the subset matching compiler cache
patterns and how much passes every cleanup check. A protected target
shows the first blocking reason. An age threshold is the earliest time
the observed file activity could pass the age check. Further use moves
that time forward, and all other checks must still pass.

```sh
sarono rust
sarono rust --days 14 --files
```

With automatic Rust cleanup enabled, `sarono status` also shows the last
Rust scan, the free-space shortfall and any daily limit in effect. This
scan runs with the routine cache scans, independently of the daily large
item snapshot. Growth alerts use the full target size, including active
builds. Worktree paths stay in local reports.

Preview the `rust` category before enabling it. On a Mac with an existing
monitor, run `sarono disable` before the new enable command.

```sh
sarono scan --auto rust --days 7 --files
sarono enable --deep --auto rust --days 7 --min-free 25
```

Sarono checks Git worktrees under `~/.t3/worktrees`, `~/.codex/worktrees`
and `~/.claude/worktrees`, including nested Cargo workspaces. Both
`Cargo.toml` and `Cargo.lock` must be tracked. The local `target` directory
must be ignored, contain no tracked files and have Cargo cache markers.

Recent source changes, recent target file activity, an open file or working
directory in the checkout, or a busy Cargo lock block cleanup. Sarono needs
Git and `lsof` and skips cleanup if these checks fail. It repeats the checks
and holds the existing Cargo locks during deletion. These checks depend
on filesystem timestamps and the processes visible to the current user.
Sarono skips symbolic links inside a target without following or removing
them. A link change between inspection and cleanup invalidates the scan.
A linked target root, manifest, required marker or Cargo lock still blocks
cleanup.
A build in a VM or container may be invisible to the host. Leave the rule
disabled for shared worktrees if builds do not honor the host locks.

Only recognized compiler intermediates under `debug` and `release` are
eligible. Sarono preserves final executables, hard links, source, lockfiles,
custom profiles and unknown files. It never runs project build scripts or
removes a whole target automatically. Rebuilding may take longer. Large
caches can take several days to trim under the shared daily limit, and
cleanup stops when free space recovers.

## How it decides

- Every five minutes, read available space on the home volume. Warn below
  25 GiB by default or after a drop of at least 2 GiB within an hour.
- Measure monitored folders roughly hourly, on a new low-space event, and
  during rapid losses. Report the largest increase of at least 100 MiB in
  history. Alert when a folder grows by at least 1 GiB between scans.
- Repeat routine warnings at most once every six hours. A new low-space
  event, a drop below 2 GiB free, large folder growth, or a cleanup can
  trigger an earlier alert.
- Only trim below the free-space target. Start with the oldest modification
  times. Group each Rust target by its oldest candidate, trimming incremental
  data and object files before library files to reduce rebuild costs.
  Recheck space during cleanup and stop once the target is observed.
  A single file can overshoot the target.
- Limit automatic cleanup to one batch of up to 5 GiB per 24 hours,
  shared across all approved categories.
  A confirmed empty batch leaves the allowance available for a later scan.
  A crash or a partial deletion keeps the reservation.
- Leave files alone if they were accessed **or** modified within the
  retention period (7 days by default, minimum 3). With `--temp-hours`,
  temporary compiler caches alone use that shorter period (minimum 24
  hours). Filesystem access times
  can be stale or disabled. A timestamp doesn't prove a file is unused.

The watcher sees overall free space. It measures individual sizes under
`~/.cache`, npm and Cargo download caches, and selected desktop app caches.
On macOS it also measures `~/Library/Caches`, `~/Library/Logs` and Xcode DerivedData.
Growth outside these folders can trigger a disk warning without a known
cause. Sizes use allocated blocks. Shared blocks, snapshots, open files,
and concurrent writes can change how much space actually returns.

### Automatic cleanup categories

| Category | Eligible files in default locations |
| --- | --- |
| `go` | Hashed Go build cache entries |
| `pip` | Hashed pip HTTP v2 records and bodies |
| `npm` | SHA-512 objects in the npm content cache |
| `rust` | Hashed compiler libraries, metadata, object files and incremental caches in idle worktrees |
| `temp` | Idle temporary Rust compiler intermediates and hashed Swift and Clang modules |
| `cargo` | Downloaded .crate archives from the default crates.io sparse registry |
| `brew` | Hashed Homebrew bottle archives on macOS |
| `thumb` | Hashed desktop thumbnail PNGs on Linux |
| `vsix` | Versioned extension installer downloads in editor caches |
| `code` | Compiled JavaScript and WebAssembly cache entries |
| `web` | HTTP cache entries for supported desktop apps |
| `browser` | HTTP cache entries for Chrome, Chromium, Brave and Edge in standard profiles |

Editors include VS Code, VS Code Insiders, Cursor and Antigravity. The
`web` and `code` categories also cover Slack, Discord, Claude, Codex and
T3 Code. Installed extensions, offline application storage, cookies, history,
passwords and service worker data are outside these rules.

Sarono skips these four categories if it finds a profile lock or socket.
For Chromium-based caches it also requires an old cache index and skips
entries with additional streams or sparse data. These checks run again
before removal. They cannot reliably detect every running application.
Cache indexes are left to the application to reconcile on its next launch.

There is no automatic
removal of projects, installed dependencies, browser profiles, Trash,
Downloads, or entire directories. Sarono checks file type, owner,
device, link count, age, and file identity. It skips symlinks, executables,
other devices, and unreadable entries. No Full Disk Access is required.
It cannot guarantee safety against a hostile process switching files at
the instant of deletion or a bind mount on the same device. Use it only
with a trusted home directory and the standard cache layouts.

## Local data and removal

`scan` is read-only. `check` runs one monitoring cycle and writes to
`~/.sarono/state.json` in a private directory. The state includes recent
free-space samples, monitored folder names and totals, the latest policy,
the batch timestamp, Rust target summaries when enabled, temporary build
folder names and totals in deep mode, daily review results,
and up to 20 events.

After an automatic cleanup, the notification and `sarono status` show the
categories, file count and total allocated size. Recent events include
per-target Rust totals and free space measured before and after cleanup.
For the time and exact paths of the latest completed batch, run
`cat ~/.sarono/last-cleanup.log`. This private report lists the allocated
bytes of each deleted file. Checks that remove nothing leave it intact.
The next completed batch that removes files replaces it. If a batch
fails, check `sarono status` for an interrupted report. These private
`cleanup-*.tmp` files may be incomplete, especially after a crash or disk
write failure.

Sarono sends no telemetry. Docker checks use a local Unix socket.
Treat paths and notifications as private when sharing diagnostics.

`sarono disable` stops the macOS agent and removes
`~/Library/LaunchAgents/local.sarono.monitor.plist`. Disable it before
moving the executable. You can then remove the binary, state file and cleanup report.
Removing state resets the daily limit. If the state is corrupt, cleanup
stops. Disable monitoring and inspect or back up the file before resetting it.

## Linux

Use a user timer or cron to run `check`. Desktop notifications and
`enable` / `disable` are specific to macOS. For example, this crontab entry
updates local history in report-only mode. Use `sarono status` to read it.

```cron
*/5 * * * * "$HOME/.local/bin/sarono" check >/dev/null
```

## Development

```sh
go vet ./...
go test -race ./...
```

Tests use temporary home directories and simulated disk readings. New
cleanup rules should be narrow, explain how the cache is regenerated, and
include tests for both matching files and nearby files that must survive.

MIT licensed. See [LICENSE](LICENSE).
