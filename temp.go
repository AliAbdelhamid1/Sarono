package main

import (
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
)

// Discovery includes unique binaries. Only planTemp can select compiler files.
type tempGroup struct {
	Kind, Dir string
	Count     int
	Reason    string
	Eligible  int64
	Bytes     int64
}

type tempReport struct {
	Baseline int64
	Omitted  int
	Groups   []tempGroup
	Total    int64
	Skipped  int
	// Idle period required by --auto temp. Zero when temp is not approved.
	Hours int `json:",omitempty"`
}

func tempRoot() string {
	if runtime.GOOS == "darwin" {
		return "/private/tmp"
	}
	return "/tmp"
}

var nextCacheFile = regexp.MustCompile(`^(.+/\.next/cache)/(webpack/[^/]+/(index|[0-9]+)\.pack(\.old)?|eslint/\.cache_[a-zA-Z0-9_-]+|\.tsbuildinfo)$`)

type tempScan struct {
	files   io.Writer
	groups  map[[2]string]tempGroup
	skipped int
}

func (s *tempScan) add(kind, dir, name string, size int64) {
	if size <= 0 {
		return
	}
	if s.files != nil {
		fmt.Fprintf(s.files, "  %-17s %11s  %q\n", kind, sizeOf(size), name)
	}
	if s.groups == nil {
		s.groups = make(map[[2]string]tempGroup)
	}
	key := [2]string{kind, dir}
	row := s.groups[key]
	row.Kind, row.Dir = kind, dir
	row.Count++
	row.Bytes += size
	s.groups[key] = row
}

// The home cache walk already visits Next.js verification caches.
func (s *tempScan) next(name string, size int64) {
	if strings.Contains(name, "/.next/cache/") {
		if m := nextCacheFile.FindStringSubmatch(name); m != nil {
			s.add("Next.js cache", m[1], name, size)
		}
	}
}

func (s *tempScan) measure(root string) tempReport {
	if root != "" {
		dir, err := openTempRoot(root)
		if err != nil {
			s.skipped++
		} else {
			s.walk(dir, root, 0, "", "")
			dir.Close()
		}
	}
	r := tempReport{Skipped: s.skipped}
	for _, g := range s.groups {
		r.Groups = append(r.Groups, g)
		r.Total += g.Bytes
	}
	r.sortGroups()
	return r
}

func (r *tempReport) sortGroups() {
	sort.Slice(r.Groups, func(i, j int) bool {
		a, b := r.Groups[i], r.Groups[j]
		if a.Bytes != b.Bytes {
			return a.Bytes > b.Bytes
		}
		if a.Dir != b.Dir {
			return a.Dir < b.Dir
		}
		return a.Kind < b.Kind
	})
}

func openTempRoot(root string) (*os.Root, error) {
	before, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, os.ErrInvalid
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	after, err := dir.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		dir.Close()
		return nil, os.ErrInvalid
	}
	return dir, nil
}

func (s *tempScan) walk(dir *os.Root, base string, depth int, cargo, swift string) {
	root, err := dir.Stat(".")
	if err != nil {
		s.skipped++
		return
	}
	names, err := entries(dir)
	if err != nil {
		s.skipped++
		return
	}
	if regular(dir, ".rustc_info.json") {
		cargo = base
	}
	switch path.Base(base) {
	case "swift-cache", "ModuleCache", "ModuleCache.noindex":
		swift = base
	}
	for _, name := range names {
		info, err := dir.Lstat(name)
		if err != nil {
			s.skipped++
			continue
		}
		st := metadata(info)
		if st.Uid != uint32(os.Geteuid()) || st.Dev != metadata(root).Dev {
			continue
		}
		if info.IsDir() {
			if name == ".git" || name == "node_modules" || name == ".venv" {
				continue
			}
			// Limit discovery in shared scratch space. Only descend further
			// for recognized build layouts, never arbitrary project trees.
			if depth >= 3 && swift == "" && cargo == "" && !strings.Contains(base, "/.next/") && path.Base(base) != ".next" && name != ".next" {
				continue
			}
			if depth >= 10 {
				s.skipped++
				continue
			}
			sub, err := child(dir, name, info)
			if err != nil {
				s.skipped++
				continue
			}
			s.walk(sub, path.Join(base, name), depth+1, cargo, swift)
			sub.Close()
			continue
		}
		if !info.Mode().IsRegular() || st.Nlink != 1 || allocated(info) == 0 {
			continue
		}
		full := path.Join(base, name)
		switch {
		case cargo != "" && rustOutput.MatchString(strings.TrimPrefix(full, cargo+"/")):
			s.add("Rust cache", cargo, full, allocated(info))
		case swift != "" && (path.Ext(name) == ".pcm" || path.Ext(name) == ".swiftmodule"):
			s.add("Swift cache", swift, full, allocated(info))
		case strings.Contains(full, "/.next/cache/"):
			s.next(full, allocated(info))
		case depth <= 2 && cargo == "" && (info.Mode().Perm()&0111 != 0 || path.Ext(name) == ".gz"):
			if kind := binaryKind(dir, name, info); kind != "" {
				s.add(kind, base, full, allocated(info))
			}
		}
	}
}

// Inspect only the header. Never execute a file or expand an entire archive.
func binaryKind(dir *os.Root, name string, info os.FileInfo) string {
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil || !os.SameFile(info, got) || !got.Mode().IsRegular() {
		return ""
	}
	var reader io.Reader = io.LimitReader(f, 64<<10)
	kind := "Executables"
	if path.Ext(name) == ".gz" {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return ""
		}
		defer gz.Close()
		gz.Multistream(false)
		reader = gz
		kind = "Gzip executables"
	}
	var h [20]byte
	if _, err := io.ReadFull(reader, h[:]); err != nil {
		return ""
	}
	// Mach-O MH_EXECUTE, or a little-endian ELF executable / PIE.
	magic := binary.LittleEndian.Uint32(h[:4])
	if (magic == 0xfeedfacf || magic == 0xfeedface) && binary.LittleEndian.Uint32(h[12:16]) == 2 {
		return kind
	}
	if string(h[:4]) == "\x7fELF" && h[5] == 1 {
		typ := binary.LittleEndian.Uint16(h[16:18])
		if typ == 2 || typ == 3 && !strings.Contains(name, ".so") {
			return kind
		}
	}
	return ""
}

// Compare against the last alert or a lower reading so gradual increases
// also trigger a notification. Bound the saved paths in the monitor state.
func (r *tempReport) update(previous *tempReport) bool {
	// A batch can empty a group or change which groups are largest.
	kept := r.Groups[:0]
	for _, g := range r.Groups {
		if g.Count > 0 {
			kept = append(kept, g)
		}
	}
	r.Groups = kept
	r.sortGroups()
	if previous != nil {
		r.Baseline = min(previous.Baseline, r.Total)
	}
	alert := r.Total-r.Baseline >= largeMinimum
	if alert {
		r.Baseline = r.Total
	}
	if len(r.Groups) > largeLimit {
		r.Omitted = len(r.Groups) - largeLimit
		r.Groups = r.Groups[:largeLimit]
	}
	return alert
}

func (r tempReport) show(out io.Writer) {
	fmt.Fprintf(out, "\nTemporary builds and caches · %s · inventory\n", sizeOf(r.Total))
	for _, g := range r.Groups {
		label := "files"
		if g.Count == 1 {
			label = "file"
		}
		fmt.Fprintf(out, "  %-17s %11s  %6d %-5s  %q\n", g.Kind, sizeOf(g.Bytes), g.Count, label, g.Dir)
		if g.Reason != "" {
			fmt.Fprintf(out, "    Protected · %s\n", g.Reason)
		} else if g.Eligible > 0 {
			fmt.Fprintf(out, "    %s eligible for automatic cleanup\n", sizeOf(g.Eligible))
		}
	}
	if r.Omitted > 0 {
		fmt.Fprintf(out, "  %d more groups · run sarono temp to see all.\n", r.Omitted)
	}
	if r.Skipped > 0 {
		fmt.Fprintf(out, "  %d temporary entries skipped.\n", r.Skipped)
	}
	if r.Hours > 0 {
		fmt.Fprintf(out, "Compiler caches qualify after %d hours with no access or modification anywhere in the cache.\n", r.Hours)
	}
	if r.Total > 0 {
		fmt.Fprintln(out, "Only idle compiler files can qualify with --auto temp. Executables, archives and Next.js caches are review only.")
	}
}
