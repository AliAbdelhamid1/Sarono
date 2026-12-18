package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

// Only compiler-generated, hashed module names in a marked cache qualify.
// A file extension alone is insufficient, even under a temporary directory.
var swiftOutput = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*-[A-Z0-9]{8,16}\.swiftmodule|[A-Z0-9]{8,16}/[A-Za-z_][A-Za-z0-9_]*-[A-Z0-9]{8,16}\.pcm)$`)

type tempPlan struct {
	root, rel, digest string
	cutoff            time.Time
	row               *tempGroup
}

func (r *report) planTemp(home *os.Root, root string, cutoff time.Time) {
	r.tempPlans = make(map[string]*tempPlan)
	for i := range r.Temp.Groups {
		g := &r.Temp.Groups[i]
		if g.Kind != "Rust cache" && g.Kind != "Swift cache" {
			continue
		}
		rel, ok := strings.CutPrefix(g.Dir, root+"/")
		if !ok || rel == "" {
			continue
		}
		p := &tempPlan{root: root, rel: rel, cutoff: cutoff, row: g}
		var locks cargoLocks
		dir, files, digest, reason := p.inspect(home, &locks)
		locks.close()
		if dir != nil {
			dir.Close()
		}
		g.Reason = reason
		if reason != "" {
			continue
		}
		p.digest = digest
		r.tempPlans[g.Dir] = p
		for _, c := range files {
			g.Eligible += allocated(c.info)
		}
		r.Files = append(r.Files, files...)
	}
}

// Reopen the fixed scratch root, pin it for the batch, and check the entire
// cache again under Cargo locks. No directory or lock file is ever removed.
func (p *tempPlan) guard(home *os.Root) (*os.Root, cargoLocks) {
	var locks cargoLocks
	dir, _, digest, reason := p.inspect(home, &locks)
	if reason == "" && digest != "" && digest == p.digest {
		return dir, locks
	}
	locks.close()
	if dir != nil {
		dir.Close()
	}
	if reason == "" {
		reason = "cache changed during scan"
	}
	p.row.Reason = reason
	p.row.Eligible = 0
	return nil, nil
}

func (p *tempPlan) inspect(home *os.Root, locks *cargoLocks) (*os.Root, []candidate, string, string) {
	cutoff := p.cutoff
	root, err := openTempRoot(p.root)
	if err != nil {
		return nil, nil, "", "cannot open temporary root"
	}
	a, err := home.Stat(".")
	b, otherErr := root.Stat(".")
	if err != nil || otherErr != nil || metadata(a).Dev != metadata(b).Dev {
		return root, nil, "", "outside home volume"
	}
	v := inventory{home: root, cutoff: cutoff}
	// A temporary checkout can contain tracked build outputs. Leave it to
	// worktree cleanup, which verifies the Git index and ignore rules.
	for parent := path.Dir(p.rel); parent != "."; parent = path.Dir(parent) {
		d, err := v.sub(parent)
		if err != nil {
			return root, nil, "", "cannot inspect cache parent"
		}
		_, err = d.Lstat(".git")
		d.Close()
		if !errors.Is(err, os.ErrNotExist) {
			return root, nil, "", "possible Git checkout"
		}
	}
	dir, err := v.sub(p.rel)
	if err != nil {
		return root, nil, "", "cannot open cache"
	}
	defer dir.Close()
	if regular(dir, "modules.timestamp") && regular(dir, ".rustc_info.json") {
		return root, nil, "", "ambiguous compiler cache"
	}
	pattern := swiftOutput
	if p.row.Kind == "Rust cache" {
		pattern = rustOutput
		if !regular(dir, ".rustc_info.json") {
			return root, nil, "", "missing Rust cache marker"
		}
		if !(rustTarget{rel: p.rel}).lock(&v, locks) {
			return root, nil, "", lockBlocker
		}
	} else if !regular(dir, "modules.timestamp") {
		return root, nil, "", "missing Swift module cache marker"
	}
	tree, err := v.measure(p.rel, true)
	if err != nil {
		return root, nil, "", "cannot safely inspect cache"
	}
	var files []candidate
	var latest time.Time
	for _, m := range tree.plan {
		if path.Base(m.rel) == ".git" {
			return root, nil, "", "nested Git checkout"
		}
		if !m.info.Mode().IsRegular() {
			continue
		}
		for _, used := range []time.Time{m.info.ModTime(), accessed(m.info)} {
			if used.After(latest) {
				latest = used
			}
		}
	}
	// Any recently used regular file protects the whole cache. Report the
	// latest use so the remaining wait is visible.
	if !latest.Before(cutoff) {
		return root, nil, "", "recent cache activity · last used " + latest.Local().Format("02 Jan 15:04 MST")
	}
	for _, m := range tree.plan {
		if !m.info.Mode().IsRegular() {
			continue
		}
		name := strings.TrimPrefix(m.rel, p.rel+"/")
		if !pattern.MatchString(name) || !eligible(m.info, cutoff) || allocated(m.info) > batchLimit {
			continue
		}
		files = append(files, candidate{name: path.Join(p.root, m.rel), group: p.row.Dir, category: "temp", info: m.info})
	}
	if len(files) == 0 {
		return root, nil, "", "no removable compiler files"
	}
	// Include sibling build processes in the same scratch workspace.
	workspace, _, _ := strings.Cut(p.rel, "/")
	if reason := openFileBlocker(path.Join(p.root, workspace)); reason != "" {
		return root, nil, "", reason
	}
	return root, files, fmt.Sprintf("%x", tree.digest.Sum(nil)), ""
}
