package main

import (
	"errors"
	"os"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Each expression matches a complete home-relative path. Unknown layouts are
// report-only, including everything else in the same cache directory.
type rule struct {
	name  string
	match *regexp.Regexp
}

func rulesFor(platform string) []rule {
	base := ".cache"
	if platform == "darwin" {
		base = "Library/Caches"
	}
	base = regexp.QuoteMeta(base)
	rules := []rule{
		{"go", regexp.MustCompile("^" + base + "/go-build/[0-9a-f]{2}/[0-9a-f]{64}-[ad]$")},
		{"pip", regexp.MustCompile("^" + base + "/pip/http-v2/([0-9a-f]/){5}[0-9a-f]{56}([.]body)?$")},
		{"npm", regexp.MustCompile("^[.]npm/_cacache/content-v2/sha512/[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{124}$")},
		{"cargo", regexp.MustCompile("^[.]cargo/registry/cache/index[.]crates[.]io-[0-9a-f]{16}/[a-zA-Z0-9_+-]+-[0-9][a-zA-Z0-9_.+-]*[.]crate$")},
	}
	if platform == "darwin" {
		rules = append(rules, rule{"brew", regexp.MustCompile("^Library/Caches/Homebrew/downloads/[0-9a-f]{64}--[^/]+[.]bottle[.]tar[.]gz$")})
	} else {
		rules = append(rules, rule{"thumb", regexp.MustCompile("^[.]cache/thumbnails/(normal|large|x-large|xx-large)/[0-9a-f]{32}[.]png$")})
	}
	return append(rules, appRules(platform)...)
}

var rules = rulesFor(runtime.GOOS)

type candidate struct {
	name, group, category, app string
	info                       os.FileInfo
}

func (c candidate) compilerCache() bool {
	return c.category == "rust" || c.category == "temp"
}

func (c candidate) displayName() string {
	if c.category == "temp" {
		return c.name
	}
	return "~/" + c.name
}

type report struct {
	Temp      *tempReport
	tempPlans map[string]*tempPlan
	temp      tempScan
	Rust      rustSummary
	rust      map[string]rustTarget
	Sizes     map[string]int64
	Skipped   int
	Files     []candidate
}

func metadata(info os.FileInfo) *syscall.Stat_t {
	return info.Sys().(*syscall.Stat_t)
}

func allocated(info os.FileInfo) int64 {
	return metadata(info).Blocks * 512
}

func eligible(info os.FileInfo, cutoff time.Time) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0111 == 0 &&
		metadata(info).Nlink == 1 && allocated(info) > 0 &&
		info.ModTime().Before(cutoff) && accessed(info).Before(cutoff)
}

// Open one component at a time, pinning each directory. Verify its identity
// after opening so a swapped path cannot redirect a walk or cleanup.
func child(parent *os.Root, name string, info os.FileInfo) (*os.Root, error) {
	if !info.IsDir() || metadata(info).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("untrusted directory")
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, got) {
		dir.Close()
		return nil, errors.New("directory changed")
	}
	return dir, nil
}

func openDir(home *os.Root, rel string) (*os.Root, error) {
	root, err := home.Stat(".")
	if err != nil {
		return nil, err
	}
	parent := home
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			err = errors.New("invalid directory")
			break
		}
		info, e := parent.Lstat(part)
		if e != nil {
			err = e
			break
		}
		if metadata(info).Dev != metadata(root).Dev {
			err = errors.New("other filesystem")
			break
		}
		next, e := child(parent, part, info)
		if e != nil {
			err = e
			break
		}
		if parent != home {
			parent.Close()
		}
		parent = next
	}
	if err != nil {
		if parent != home {
			parent.Close()
		}
		return nil, err
	}
	return parent, nil
}

func cacheRoots() []string {
	if runtime.GOOS == "darwin" {
		return []string{".cache", "Library/Caches"}
	}
	return []string{".cache"}
}

func scan(home *os.Root, cutoff time.Time) report {
	roots := append(cacheRoots(), ".npm/_cacache", ".cargo/registry/cache")
	if runtime.GOOS == "darwin" {
		roots = append(roots, "Library/Logs", "Library/Developer/Xcode/DerivedData")
	}
	roots = append(roots, appRoots(runtime.GOOS)...)
	var r report
	r.scanRoots(home, roots, cutoff)
	sort.Slice(r.Files, func(i, j int) bool { return r.Files[i].info.ModTime().Before(r.Files[j].info.ModTime()) })
	return r
}

func (r *report) scanRoots(home *os.Root, roots []string, cutoff time.Time) {
	r.Sizes = make(map[string]int64)
	for _, rel := range roots {
		dir, err := openDir(home, rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			r.Skipped++
			continue
		}
		group := rel
		if rel == ".cache" || rel == "Library/Caches" || rel == "Library/Logs" {
			group = ""
		}
		r.walk(home, dir, rel, group, cutoff, 0)
		dir.Close()
	}
}

func (r *report) walk(home, dir *os.Root, rel, group string, cutoff time.Time, depth int) {
	if depth > 48 {
		r.Skipped++
		return
	}
	f, err := dir.Open(".")
	if err != nil {
		r.Skipped++
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		r.Skipped++
		return
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		r.Skipped++
		return
	}
	var checked, idle bool
	for _, name := range names {
		item, err := dir.Lstat(name)
		if err != nil {
			r.Skipped++
			continue
		}
		if metadata(item).Dev != metadata(info).Dev || metadata(item).Uid != uint32(os.Geteuid()) {
			continue
		}
		relPath := rel + "/" + name
		key := group
		if key == "" {
			key = relPath
		}
		if item.IsDir() {
			sub, err := child(dir, name, item)
			if err != nil {
				r.Skipped++
				continue
			}
			r.walk(home, sub, relPath, key, cutoff, depth+1)
			sub.Close()
		} else if item.Mode().IsRegular() && metadata(item).Nlink == 1 {
			r.Sizes[key] += allocated(item)
			if strings.HasPrefix(relPath, "Library/Caches/") || strings.HasPrefix(relPath, ".cache/") {
				r.temp.next("~/"+relPath, allocated(item))
			}
			if allocated(item) > batchLimit || !eligible(item, cutoff) {
				continue
			}
			for _, rule := range rules {
				match := rule.match.FindStringSubmatch(relPath)
				if match == nil {
					continue
				}
				c := candidate{name: relPath, group: key, category: rule.name, info: item}
				// Check the owning app once per directory, then again before each removal.
				if i := rule.match.SubexpIndex("app"); i >= 0 {
					c.app = match[i]
					if !checked {
						idle = appIdle(home, dir, c, cutoff)
						checked = true
					}
					if !idle || !singlePart(dir, c) {
						break
					}
				}
				r.Files = append(r.Files, c)
				break
			}
		}
	}
}

func remove(home *os.Root, c candidate, cutoff time.Time) error {
	dir, err := openDir(home, path.Dir(c.name))
	if err != nil {
		return err
	}
	defer dir.Close()
	if c.app != "" && (!appIdle(home, dir, c, cutoff) || !singlePart(dir, c)) {
		return errors.New("app cache is no longer idle")
	}
	name := path.Base(c.name)
	now, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(now, c.info) || !eligible(now, cutoff) ||
		metadata(now).Uid != uint32(os.Geteuid()) || now.Size() != c.info.Size() ||
		!now.ModTime().Equal(c.info.ModTime()) || allocated(now) != allocated(c.info) {
		return errors.New("file changed")
	}
	return dir.Remove(name)
}
