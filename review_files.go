package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// A tree is indivisible for eligibility. Links are never followed. A recent,
// foreign or protected entry blocks the entire tree, not just that entry.
type member struct {
	rel  string
	info os.FileInfo
}
type tree struct {
	plan   []member
	digest hash.Hash
	size   int64
	recent time.Time
	unsafe bool
}

func (t *tree) visit(dir *os.Root, name string, info os.FileInfo, depth int, rel string) error {
	if depth > 64 {
		return errors.New("too many nested directories")
	}
	if metadata(info).Uid != uint32(os.Geteuid()) {
		return errors.New("foreign owner")
	}
	lower := strings.ToLower(name)
	switch lower {
	case ".git", ".hg", ".svn", ".env", "id_rsa", "id_ed25519", "wallet.dat":
		t.unsafe = true
	}
	if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasPrefix(lower, ".env.") {
		t.unsafe = true
	}
	if info.ModTime().After(t.recent) {
		t.recent = info.ModTime()
	}
	fmt.Fprintf(t.digest, "%q:%d:%d:%d:%d:%d;", rel, metadata(info).Ino, info.Mode(), info.Size(), info.ModTime().UnixNano(), metadata(info).Nlink)
	switch {
	case info.IsDir():
		sub, err := child(dir, name, info)
		if err != nil {
			return err
		}
		defer sub.Close()
		names, err := entries(sub)
		if err != nil {
			return err
		}
		for _, n := range names {
			item, err := sub.Lstat(n)
			if err != nil {
				return err
			}
			if metadata(item).Dev != metadata(info).Dev {
				return errors.New("mount boundary")
			}
			if err = t.visit(sub, n, item, depth+1, path.Join(rel, n)); err != nil {
				return err
			}
		}
	case info.Mode().IsRegular():
		if metadata(info).Nlink != 1 {
			t.unsafe = true
		}
		if accessed(info).After(t.recent) {
			t.recent = accessed(info)
		}
		t.size += allocated(info)
	case info.Mode()&os.ModeSymlink != 0:
		// npm commonly creates .bin links. Never visit the target.
	default:
		return errors.New("special file")
	}
	if t.plan != nil {
		t.plan = append(t.plan, member{rel, info})
	}
	return nil
}

func entries(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

func (v *inventory) sub(rel string) (*os.Root, error) {
	if rel == "." {
		return v.home.OpenRoot(".")
	}
	return openDir(v.home, rel)
}

func (v *inventory) list(rel string) []string {
	dir, err := v.sub(rel)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			v.note("Cannot inspect %q", rel)
		}
		return nil
	}
	defer dir.Close()
	names, err := entries(dir)
	if err != nil {
		v.note("Cannot list %q", rel)
		return nil
	}
	return names
}

func (v *inventory) measure(rel string, plan bool) (tree, error) {
	var t tree
	if plan {
		t.plan = []member{}
	}
	dir, err := v.sub(path.Dir(rel))
	if err != nil {
		return t, err
	}
	defer dir.Close()
	info, err := dir.Lstat(path.Base(rel))
	if err != nil {
		return t, err
	}
	parent, err := dir.Stat(".")
	if err != nil {
		return t, err
	}
	if metadata(info).Dev != metadata(parent).Dev || info.Mode()&os.ModeSymlink != 0 {
		return t, errors.New("link or mount")
	}
	t.digest = sha256.New()
	err = t.visit(dir, path.Base(rel), info, 0, rel)
	return t, err
}

func (v *inventory) addFile(kind, rel, reason string, canRemove bool) {
	t, err := v.measure(rel, false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			v.note("Skipped %q (%v)", rel, err)
		}
		return
	}
	if t.size == 0 {
		return
	}
	f := finding{kind: kind, name: rel, bytes: t.size, detail: reason, fingerprint: fmt.Sprintf("%x", t.digest.Sum(nil))}
	switch {
	case t.unsafe:
		f.detail = "protected · sensitive entry or hard link"
	case !canRemove:
		f.detail = "protected · " + reason
	case !t.recent.Before(v.cutoff):
		f.detail = "recent activity · protected"
	default:
		f.action = "file"
	}
	v.items = append(v.items, f)
}

func (v *inventory) erase(f finding) error {
	t, err := v.measure(f.name, true)
	if err != nil {
		return err
	}
	if t.unsafe || !t.recent.Before(v.cutoff) || fmt.Sprintf("%x", t.digest.Sum(nil)) != f.fingerprint {
		return errors.New("item changed")
	}
	// Only remove the exact entries in the preview, children first. A new
	// file will cause removal of its parent directory to fail safely.
	for _, m := range t.plan {
		dir, err := v.sub(path.Dir(m.rel))
		if err != nil {
			return err
		}
		name := path.Base(m.rel)
		curr, err := dir.Lstat(name)
		if err == nil && !v.unchanged(m.info, curr) {
			err = errors.New("entry changed")
		}
		if err == nil {
			err = dir.Remove(name)
		}
		dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (v *inventory) unchanged(before, after os.FileInfo) bool {
	if !os.SameFile(before, after) || before.Mode() != after.Mode() || metadata(after).Uid != uint32(os.Geteuid()) {
		return false
	}
	// Removing children changes the directory's size and timestamps.
	if after.IsDir() {
		return true
	}
	return after.ModTime().Equal(before.ModTime()) && after.Size() == before.Size() && metadata(after).Nlink == metadata(before).Nlink && (!after.Mode().IsRegular() || accessed(after).Before(v.cutoff))
}
