package main

import (
	"bytes"
	"errors"
	"fmt"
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
			return
		}
		data, err := gitRead(path.Join(v.home.Name(), repo), "ls-files", "-z", "--cached", "--", ":(glob)**/Cargo.lock")
		if err != nil {
			v.note("Cannot read Git index for %q", repo)
			return
		}
		for _, lock := range strings.Split(string(data), "\x00") {
			if path.Base(lock) != "Cargo.lock" {
				continue
			}
			rel := path.Join(repo, path.Dir(lock), "target")
			target, err := v.sub(rel)
			if err == nil {
				target.Close()
				targets = append(targets, rustTarget{repo: repo, rel: rel})
			}
		}
	}
	visit(".t3/worktrees", 2)
	visit(".codex/worktrees", 2)
	visit(".claude/worktrees", 1)
	return targets
}

func (t rustTarget) idle(v *inventory) bool {
	project := path.Dir(t.rel)
	dir, err := v.sub(project)
	if err != nil {
		return false
	}
	defer dir.Close()
	if !regular(dir, "Cargo.toml") || !regular(dir, "Cargo.lock") || !v.quiet(dir, 0) {
		return false
	}
	cwd := path.Join(v.home.Name(), project)
	if _, err = gitRead(cwd, "ls-files", "--error-unmatch", "--", "Cargo.toml", "Cargo.lock"); err != nil {
		return false
	}
	if _, err = gitRead(cwd, "check-ignore", "-q", "--", "target/"); err != nil {
		return false
	}
	data, err := gitRead(cwd, "ls-files", "--cached", "--", "target")
	if err != nil || len(data) != 0 {
		return false
	}
	target, err := openDir(dir, "target")
	if err != nil {
		return false
	}
	defer target.Close()
	marker, err := target.Lstat("CACHEDIR.TAG")
	if err != nil || !marker.Mode().IsRegular() || marker.Size() > 4096 || !regular(target, ".rustc_info.json") {
		return false
	}
	tag, err := target.ReadFile("CACHEDIR.TAG")
	return err == nil && bytes.HasPrefix(tag, []byte("Signature: 8a477f597d28d172789f06886806bc55"))
}

func worktreeIdle(repo string) bool {
	// Ignore our own pinned directory handles. A shell in the worktree, an
	// open binary, or a compiler using it is enough to defer the whole target.
	data, err := runTool("lsof", "-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-p", "^"+strconv.Itoa(os.Getpid()), "-F0pn")
	if err != nil || !bytes.Contains(data, []byte("\x00n/")) {
		return false
	}
	prefix := []byte("\x00n" + repo)
	return !bytes.Contains(data, append(prefix, '/')) && !bytes.Contains(data, append(prefix, 0))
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

func (t rustTarget) inspect(v *inventory, locks *cargoLocks) ([]candidate, string) {
	if !t.idle(v) {
		return nil, ""
	}
	for _, profile := range []string{"debug", "release"} {
		dir, err := v.sub(t.rel + "/" + profile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, ""
		}
		defer dir.Close()
		for _, name := range []string{".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock"} {
			if !locks.acquire(dir, name) {
				return nil, ""
			}
		}
	}
	tree, err := v.measure(t.rel, true)
	if err != nil {
		return nil, ""
	}
	var files []candidate
	for _, m := range tree.plan {
		name := strings.TrimPrefix(m.rel, t.rel+"/")
		if path.Base(name) == ".git" {
			return nil, ""
		}
		if m.info.IsDir() {
			continue
		}
		// The tag was read above. Directory timestamps also change as Sarono
		// trims a previous batch, so check the files themselves for recent use.
		if !m.info.Mode().IsRegular() || !m.info.ModTime().Before(v.cutoff) || (name != "CACHEDIR.TAG" && !accessed(m.info).Before(v.cutoff)) {
			return nil, ""
		}
		if rustOutput.MatchString(name) && eligible(m.info, v.cutoff) && allocated(m.info) <= batchLimit {
			files = append(files, candidate{name: m.rel, group: t.rel, category: "rust", info: m.info})
		}
	}
	if len(files) == 0 || !worktreeIdle(path.Join(v.home.Name(), t.repo)) {
		return nil, ""
	}
	return files, fmt.Sprintf("%x", tree.digest.Sum(nil))
}

// Recheck the full target once per batch. Keep the locks until the last
// file is processed, even if the time-sorted list interleaves projects.
func (t rustTarget) guard(home *os.Root, cutoff time.Time) cargoLocks {
	if t.digest == "" {
		return nil
	}
	var locks cargoLocks
	_, digest := t.inspect(&inventory{home: home, cutoff: cutoff}, &locks)
	if digest != t.digest {
		locks.close()
		return nil
	}
	return locks
}

func scanPolicy(home *os.Root, cutoff time.Time, p policy) report {
	r := scan(home, cutoff)
	if !p.allows("rust") {
		return r
	}
	for _, tool := range []string{"git", "lsof"} {
		if _, err := exec.LookPath(tool); err != nil {
			r.Skipped++
			return r
		}
	}
	v := inventory{home: home, cutoff: cutoff}
	r.rust = map[string]rustTarget{}
	for _, target := range v.rustTargets() {
		var locks cargoLocks
		files, digest := target.inspect(&v, &locks)
		locks.close()
		if len(files) == 0 {
			continue
		}
		target.digest = digest
		r.rust[target.rel] = target
		// Only idle targets are measured. Adding their eligible bytes to
		// folder sizes would trigger false growth alerts as targets age.
		r.Files = append(r.Files, files...)
	}
	r.Skipped += len(v.notes)
	sort.Slice(r.Files, func(i, j int) bool { return r.Files[i].info.ModTime().Before(r.Files[j].info.ModTime()) })
	return r
}
