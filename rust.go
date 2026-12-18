package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Never run Cargo or a project's build scripts in the background. Restrict
// automatic deletion to rustc's hashed intermediates, away from final outputs.
var rustOutput = regexp.MustCompile(`^(debug|release)/(` +
	`deps/lib[a-zA-Z0-9_]+-[a-f0-9]{16}\.(rlib|rmeta)|` +
	`deps/[a-zA-Z0-9_]+-[a-f0-9]{16}\.[a-z0-9]{25}\.[a-z0-9]{7}\.rcgu\.o|` +
	`incremental/[a-zA-Z0-9_]+-[a-z0-9]{13}/s-[a-z0-9]{10}-[a-z0-9]{7}-[a-z0-9]{25}/` +
	`(dep-graph\.bin|query-cache\.bin|work-products\.bin|[a-z0-9]{25}\.o))$`)

type rustTarget struct {
	repo, rel, digest string
	row               *rustRow
}

func gitRead(dir string, args ...string) ([]byte, error) {
	return runTool("git", append([]string{"-C", dir, "-c", "core.fsmonitor=false", "--no-optional-locks"}, args...)...)
}

// Discover nested Cargo workspaces from the Git index instead of crawling
// every folder in every checkout on each monitoring pass.
func (v *inventory) rustTargets() []rustTarget {
	var targets []rustTarget
	var visit func(string, int)
	visit = func(repo string, depth int) {
		if depth > 0 {
			for _, name := range v.list(repo) {
				if !strings.HasPrefix(name, ".") {
					visit(path.Join(repo, name), depth-1)
				}
			}
			return
		}
		dir, err := v.sub(repo)
		if err != nil {
			return
		}
		defer dir.Close()
		if !regular(dir, ".git") {
			if info, err := dir.Lstat(".git"); err == nil && info.IsDir() {
				v.note("Standalone checkout excluded %q", repo)
			}
			return
		}
		data, err := gitRead(path.Join(v.home.Name(), repo), "ls-files", "-z", "--cached", "--", ":(glob)**/Cargo.lock")
		if err != nil {
			if v.orphan(dir) {
				v.note("Broken Git worktree pointer %q", repo)
			} else {
				v.note("Cannot read Git index for %q", repo)
			}
			return
		}
		seen := map[string]bool{}
		for _, lock := range strings.Split(string(data), "\x00") {
			if path.Base(lock) != "Cargo.lock" {
				continue
			}
			rel := path.Join(repo, path.Dir(lock), "target")
			if seen[rel] {
				continue
			}
			seen[rel] = true
			target, err := v.sub(rel)
			if err == nil {
				target.Close()
				targets = append(targets, rustTarget{repo: repo, rel: rel})
			} else if !errors.Is(err, os.ErrNotExist) {
				v.note("Cannot inspect %q", rel)
			}
		}
	}
	visit(".t3/worktrees", 2)
	visit(".codex/worktrees", 2)
	visit(".claude/worktrees", 1)
	return targets
}

func (t rustTarget) projectBlocker(v *inventory) string {
	project := path.Dir(t.rel)
	dir, err := v.sub(project)
	if err != nil {
		return "cannot inspect project"
	}
	defer dir.Close()
	if !regular(dir, "Cargo.toml") || !regular(dir, "Cargo.lock") {
		return "missing Cargo manifest or lockfile"
	}
	if !v.quiet(dir, 0) {
		return "recent source changes or unreadable project"
	}
	cwd := path.Join(v.home.Name(), project)
	if _, err = gitRead(cwd, "ls-files", "--error-unmatch", "--", "Cargo.toml", "Cargo.lock"); err != nil {
		return "cannot verify tracked manifest and lockfile"
	}
	if _, err = gitRead(cwd, "check-ignore", "-q", "--", "target/"); err != nil {
		return "cannot verify ignored target"
	}
	data, err := gitRead(cwd, "ls-files", "--cached", "--", "target")
	if err != nil || len(data) != 0 {
		return "tracked files or unreadable Git index"
	}
	target, err := openDir(dir, "target")
	if err != nil {
		return "cannot open target"
	}
	defer target.Close()
	marker, err := target.Lstat("CACHEDIR.TAG")
	if err != nil || !marker.Mode().IsRegular() || marker.Size() > 4096 || !regular(target, ".rustc_info.json") {
		return "missing Cargo cache markers"
	}
	tag, err := target.ReadFile("CACHEDIR.TAG")
	if err != nil || !bytes.HasPrefix(tag, []byte("Signature: 8a477f597d28d172789f06886806bc55")) {
		return "invalid Cargo cache marker"
	}
	return ""
}

func openFileBlocker(repo string) string {
	// Ignore Sarono's pinned directory handles, but include shells and binaries.
	data, err := runTool("lsof", "-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-p", "^"+strconv.Itoa(os.Getpid()), "-F0pn")
	if err != nil || !bytes.Contains(data, []byte("\x00n/")) {
		return "cannot verify open files with lsof"
	}
	prefix := []byte("\x00n" + repo)
	if bytes.Contains(data, append(prefix, '/')) || bytes.Contains(data, append(prefix, 0)) {
		return "open file or working directory"
	}
	return ""
}

type cargoLocks []*os.File

func (locks cargoLocks) close() {
	for _, f := range locks {
		f.Close()
	}
}

// Hold Cargo's existing lock files across the final checks and removal.
// Never create, replace, truncate or unlink a lock.
func (locks *cargoLocks) acquire(dir *os.Root, name string) bool {
	info, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) && name != ".cargo-lock" {
		return true
	}
	if err != nil || !info.Mode().IsRegular() || metadata(info).Uid != uint32(os.Geteuid()) || metadata(info).Nlink != 1 {
		return false
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	*locks = append(*locks, f)
	got, err := f.Stat()
	return err == nil && os.SameFile(info, got) && syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

func (t rustTarget) lock(v *inventory, locks *cargoLocks) bool {
	for _, profile := range []string{"debug", "release"} {
		dir, err := v.sub(t.rel + "/" + profile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		defer dir.Close()
		for _, name := range []string{".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock"} {
			if !locks.acquire(dir, name) {
				return false
			}
		}
	}
	return len(*locks) > 0
}

type rustRow struct {
	Path                     string
	Bytes, Matched, Eligible int64
	LastUse                  time.Time
	Growth                   int64
	removed                  int64
	removedCount             int
	Reason                   string
}

type rustSummary struct {
	Targets []*rustRow
	Notes   []string
}

// Measure active builds as well. Matched bytes describe the compiler cache
// layout alone and never grant permission to remove a file.
func (t rustTarget) inspect(v *inventory) ([]candidate, string) {
	row := t.row
	tree, err := v.measure(t.rel, true)
	if err != nil {
		row.Reason = "cannot safely inspect target"
		return nil, ""
	}
	links := map[uint64]bool{}
	var files []candidate
	for _, m := range tree.plan {
		name := strings.TrimPrefix(m.rel, t.rel+"/")
		if path.Base(name) == ".git" {
			row.Reason = "nested Git checkout"
		}
		// measure uses Lstat and includes link identity in the digest.
		// Never follow a link or select it for deletion.
		if m.info.IsDir() || m.info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !m.info.Mode().IsRegular() {
			if row.Reason == "" {
				row.Reason = fmt.Sprintf("special file %q", name)
			}
			continue
		}
		used := m.info.ModTime()
		// Our own marker read updates its access time. Directory times also
		// change when Sarono trims a previous batch.
		if name != "CACHEDIR.TAG" && accessed(m.info).After(used) {
			used = accessed(m.info)
		}
		if used.After(row.LastUse) {
			row.LastUse = used
		}
		st := metadata(m.info)
		if st.Nlink > 1 {
			if !links[st.Ino] {
				row.Bytes += allocated(m.info)
				links[st.Ino] = true
			}
			continue
		}
		size := allocated(m.info)
		row.Bytes += size
		if size > 0 && size <= batchLimit && m.info.Mode().Perm()&0111 == 0 && rustOutput.MatchString(name) {
			row.Matched += size
			if eligible(m.info, v.cutoff) {
				files = append(files, candidate{name: m.rel, group: t.rel, category: "rust", info: m.info})
			}
		}
	}
	switch {
	case row.Reason != "":
		return nil, ""
	case !row.LastUse.Before(v.cutoff):
		row.Reason = "recent target activity"
	case len(files) == 0:
		row.Reason = "no removable compiler files"
	default:
		row.Reason = t.projectBlocker(v)
		if row.Reason == "" {
			row.Reason = openFileBlocker(path.Join(v.home.Name(), t.repo))
		}
	}
	if row.Reason != "" {
		return nil, ""
	}
	return files, fmt.Sprintf("%x", tree.digest.Sum(nil))
}

const lockBlocker = "Cargo lock busy, missing or unreadable"

// A preview probes the locks briefly. Deletion takes them before rechecking
// the entire target and keeps them until that target's batch is finished.
func (t rustTarget) guard(home *os.Root, cutoff time.Time) cargoLocks {
	if t.digest == "" {
		return nil
	}
	v := inventory{home: home, cutoff: cutoff}
	var locks cargoLocks
	if !t.lock(&v, &locks) {
		t.row.Reason = lockBlocker
	} else {
		check := t
		check.row = &rustRow{}
		_, digest := check.inspect(&v)
		if digest == t.digest {
			return locks
		}
		t.row.Reason = check.row.Reason
		if t.row.Reason == "" {
			t.row.Reason = "target changed during scan"
		}
	}
	t.row.Eligible = 0
	locks.close()
	return nil
}

func (r *report) scanRust(home *os.Root, cutoff time.Time) {
	for _, tool := range []string{"git", "lsof"} {
		if _, err := exec.LookPath(tool); err != nil {
			r.Skipped++
			r.Rust.Notes = append(r.Rust.Notes, tool+" unavailable, Rust cleanup skipped")
			return
		}
	}
	v := inventory{home: home, cutoff: cutoff}
	r.rust = map[string]rustTarget{}
	for _, target := range v.rustTargets() {
		target.row = &rustRow{Path: target.rel}
		r.Rust.Targets = append(r.Rust.Targets, target.row)
		files, digest := target.inspect(&v)
		if len(files) == 0 {
			continue
		}
		var locks cargoLocks
		ok := target.lock(&v, &locks)
		locks.close()
		if !ok {
			target.row.Reason = lockBlocker
			continue
		}
		target.digest = digest
		target.row.Eligible = target.row.Matched
		r.rust[target.rel] = target
		r.Files = append(r.Files, files...)
	}
	r.Rust.Notes = v.notes
	sort.Slice(r.Rust.Targets, func(i, j int) bool { return r.Rust.Targets[i].Bytes > r.Rust.Targets[j].Bytes })
}

func scanPolicy(home *os.Root, cutoff time.Time, p policy) report {
	return scanPolicyAt(home, cutoff, p, tempRoot())
}

func scanPolicyAt(home *os.Root, cutoff time.Time, p policy, tempDir string) report {
	r := scan(home, cutoff)
	if p.Deep || p.allows("temp") {
		current := r.temp.measure(tempDir)
		r.Temp = &current
		if p.allows("temp") {
			r.Temp.Hours = p.Days * 24
			if p.TempHours > 0 {
				r.Temp.Hours = p.TempHours
			}
			r.planTemp(home, tempDir, p.tempCutoff(cutoff))
		}
	}
	if p.allows("rust") {
		r.scanRust(home, cutoff)
	}
	if !p.allows("rust") && !p.allows("temp") {
		return r
	}
	// Group each target at its oldest candidate. Prefer incremental output
	// over library files that can force a wider dependency rebuild.
	oldest := map[string]time.Time{}
	for _, c := range r.Files {
		if c.compilerCache() && (oldest[c.group].IsZero() || c.info.ModTime().Before(oldest[c.group])) {
			oldest[c.group] = c.info.ModTime()
		}
	}
	priority := func(c candidate) int {
		if strings.HasSuffix(c.name, ".rlib") || strings.HasSuffix(c.name, ".rmeta") {
			return 1
		}
		return 0
	}
	order := func(c candidate) time.Time {
		if c.compilerCache() {
			return oldest[c.group]
		}
		return c.info.ModTime()
	}
	sort.Slice(r.Files, func(i, j int) bool {
		a, b := r.Files[i], r.Files[j]
		if x, y := order(a), order(b); !x.Equal(y) {
			return x.Before(y)
		}
		if a.group != b.group {
			return a.group < b.group
		}
		if a.compilerCache() && priority(a) != priority(b) {
			return priority(a) < priority(b)
		}
		return a.info.ModTime().Before(b.info.ModTime())
	})
	return r
}

// Compare total bytes, independent of whether a target just became idle.
// Never include the worktree name in a desktop growth alert.
func (s rustSummary) growth(previous *rustSummary) int64 {
	if previous == nil || len(previous.Notes) > 0 && len(previous.Targets) == 0 {
		return 0
	}
	before := map[string]int64{}
	for _, row := range previous.Targets {
		if row != nil {
			before[row.Path] = row.Bytes
		}
	}
	var largest int64
	for _, row := range s.Targets {
		row.Growth = row.Bytes - before[row.Path]
		largest = max(largest, row.Growth)
	}
	return largest
}

func (s rustSummary) show(out io.Writer, days int) {
	fmt.Fprintf(out, "\nRust worktrees · %d days of inactivity required\n", days)
	if len(s.Targets) == 0 {
		fmt.Fprintln(out, "  No supported targets found.")
	}
	for _, row := range s.Targets {
		if row == nil {
			continue
		}
		fmt.Fprintf(out, "  %s on disk · %s compiler cache · %s eligible\n    %q\n", sizeOf(row.Bytes), sizeOf(row.Matched), sizeOf(row.Eligible), "~/"+row.Path)
		if row.Growth >= 100<<20 {
			fmt.Fprintf(out, "    Grew %s since the previous scan\n", sizeOf(row.Growth))
		}
		if row.Reason != "" {
			fmt.Fprintf(out, "    Protected · %s", row.Reason)
			if row.Reason == "recent target activity" {
				fmt.Fprintf(out, " · age threshold %s", row.LastUse.Add(time.Duration(days)*24*time.Hour).Truncate(time.Minute).Add(time.Minute).Local().Format("02 Jan 15:04 MST"))
			}
			fmt.Fprintln(out)
		}
	}
	for _, note := range s.Notes {
		fmt.Fprintln(out, "  ·", note)
	}
}
