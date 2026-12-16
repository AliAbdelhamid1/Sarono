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

### Opt in to automatic cleanup

Preview the exact categories and age limit you want. Disable an existing
agent before changing its settings.

```sh
sarono scan --auto go,pip,brew,vsix,code --days 7 --files
sarono enable --auto go,pip,brew,vsix,code --days 7 --min-free 15
```

**Enabling automatic cleanup can permanently delete eligible files on the
first check.** There is no Trash or undo. Future checks evaluate the current
files, so the preview can change. Select only caches you can rebuild or
download again. Package availability can change and offline builds may fail.
Clearing web caches can increase network use or make cached content unavailable
offline. Close the relevant apps before testing cleanup.

New commands use a seven-day retention period. Existing login agents keep
their explicit settings until you disable and re-enable them. If you use an
external timer and want to retain the previous default, add `--days 30`.
Preview a shorter window with `sarono scan --days 3` before opting in.

## How it decides

- Every five minutes, read available space on the home volume. Warn below
  15 GiB by default or after a drop of at least 2 GiB within an hour.
- Measure monitored folders roughly hourly, on a new low-space event, and
  during rapid losses. Report the largest increase of at least 100 MiB in
  history. Alert when a folder grows by at least 1 GiB between scans.
- Repeat routine warnings at most once every six hours. A new low-space
  event, a drop below 2 GiB free, large folder growth, or a cleanup can
  trigger an earlier alert.
- Only trim below the free-space target. Start with the oldest modification
  times. Check space again during cleanup and stop once the target is
  observed. Limit cleanup to one batch of up to 2 GiB per 24 hours. An
  interrupted batch still counts. A single file can overshoot the target.
- Leave files alone if they were accessed **or** modified within the
  retention period (7 days by default, minimum 3). Filesystem access times
  can be stale or disabled. A timestamp doesn't prove a file is unused.

The watcher sees overall free space. It measures individual sizes under
`~/.cache`, npm and Cargo download caches, and selected desktop app caches.
On macOS it also measures `~/Library/Caches`, `~/Library/Logs` and Xcode DerivedData.
Growth outside these folders can trigger a disk warning without a known
cause. Sizes use allocated blocks. Shared blocks, snapshots, open files,
and concurrent writes can change how much space actually returns.

### What can be removed

| Category | Eligible files in default locations |
| --- | --- |
| `go` | Hashed Go build cache entries |
| `pip` | Hashed pip HTTP v2 records and bodies |
| `npm` | SHA-512 objects in the npm content cache |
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

Everything else is report-only or outside the scan. There is no automatic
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
the batch timestamp, and up to 20 events. No telemetry or network calls.
Treat paths and notifications as private when sharing diagnostics.

`sarono disable` stops the macOS agent and removes
`~/Library/LaunchAgents/local.sarono.monitor.plist`. Disable it before
moving the executable. You can then remove the binary and the state file.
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
