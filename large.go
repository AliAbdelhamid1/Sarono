package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
)

const (
	largeMinimum = 512 << 20
	largeLimit   = 15
)

// These rows are measurements only. They never enter a cleanup plan.
type diskItem struct {
	Path  string
	Bytes int64
}

type largeReport struct {
	Folders, Nested, Files []diskItem
	Skipped                int
}

type largeScanner struct {
	largeReport
	minimum  int64
	limit    int
	standard bool
	seen     map[uint64]bool
}

func (s *largeScanner) rank(rows *[]diskItem, rel string, size int64) {
	if size < s.minimum {
		return
	}
	item := diskItem{rel, size}
	i, _ := slices.BinarySearchFunc(*rows, item, func(a, b diskItem) int {
		if a.Bytes > b.Bytes {
			return -1
		}
		if a.Bytes < b.Bytes {
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	if i < s.limit {
		*rows = slices.Insert(*rows, i, item)
		if len(*rows) > s.limit {
			*rows = (*rows)[:s.limit]
		}
	}
}

// Split common storage locations into their immediate children, so that
// e.g. a browser profile and a simulator directory have separate totals.
func splitFolder(rel string) bool {
	switch rel {
	case ".cache", ".local", ".local/share", "Library", "Library/Caches", "Library/Logs", "Library/Developer", "Library/Application Support":
		return true
	}
	return false
}

// Avoid asking for additional macOS privacy grants during scheduled checks.
// A user can explicitly inspect a different tree with large --path.
func skipStandard(parent, name string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	switch parent {
	case ".":
		switch name {
		case "Desktop", "Documents", "Downloads", "Pictures", "Music", "Movies", ".Trash", "iCloud Drive":
			return true
		}
	case "Library":
		switch name {
		case "Caches", "Logs", "Developer", "Application Support", "Android", "Java", "Python", "pnpm":
			return false
		}
		return true
	case "Library/Application Support":
		if strings.HasPrefix(name, "com.apple.") {
			return true
		}
		switch name {
		case "AddressBook", "CallHistoryDB", "CallHistoryTransactions", "CloudDocs", "FileProvider", "Knowledge", "MobileSync", "TCC", "FaceTime", "Calendar":
			return true
		}
	}
	return false
}

// Surface large build and dependency directories even when they are buried
// inside a larger project or worktree. Recognition never grants deletion.
func buildFolder(name string) bool {
	switch name {
	case "node_modules", "target", ".next", ".nuxt", ".turbo", ".build", ".venv", "DerivedData", "build", "dist":
		return true
	}
	return false
}

func (s *largeScanner) walk(dir *os.Root, rel string, depth int, group bool) int64 {
	if depth > 64 {
		s.Skipped++
		return 0
	}
	root, err := dir.Stat(".")
	if err != nil {
		s.Skipped++
		return 0
	}
	names, err := entries(dir)
	if err != nil {
		s.Skipped++
		return 0
	}
	var total int64
	for _, name := range names {
		if s.standard && skipStandard(rel, name) {
			continue
		}
		info, err := dir.Lstat(name)
		if err != nil {
			s.Skipped++
			continue
		}
		st := metadata(info)
		if st.Dev != metadata(root).Dev || st.Uid != uint32(os.Geteuid()) {
			s.Skipped++
			continue
		}
		switch {
		case info.IsDir():
			sub, err := child(dir, name, info)
			if err != nil {
				s.Skipped++
				continue
			}
			childPath := path.Join(rel, name)
			split := group && s.standard && splitFolder(childPath)
			size := s.walk(sub, childPath, depth+1, split)
			sub.Close()
			total += size
			if group && !split {
				s.rank(&s.Folders, childPath, size)
			} else if !group && buildFolder(name) {
				s.rank(&s.Nested, childPath, size)
			}
		case info.Mode().IsRegular():
			// The walk never crosses the root device, so the inode identifies
			// hard-linked data. Attribute it only to the first path in sorted order.
			if st.Nlink > 1 {
				if s.seen[st.Ino] {
					continue
				}
				s.seen[st.Ino] = true
			}
			size := allocated(info)
			total += size
			if size >= s.minimum {
				s.rank(&s.Files, path.Join(rel, name), size)
			}
		}
	}
	return total
}

func measureLarge(root *os.Root, rel string, minimum int64, limit int) largeReport {
	s := largeScanner{minimum: minimum, limit: limit, standard: rel == "", seen: make(map[uint64]bool)}
	if rel == "" {
		rel = "."
	}
	s.walk(root, rel, 0, true)
	return s.largeReport
}

func (r largeReport) show(out io.Writer, minimum int64) {
	fmt.Fprintf(out, "\nLarge items · at least %s on disk · read-only\n", sizeOf(minimum))
	for _, set := range []struct {
		kind string
		rows []diskItem
	}{{"folder", r.Folders}, {"nested", r.Nested}, {"file", r.Files}} {
		for _, item := range set.rows {
			fmt.Fprintf(out, "  %-6s %11s  %q\n", set.kind, sizeOf(item.Bytes), "~/"+item.Path)
		}
	}
	if len(r.Files)+len(r.Nested)+len(r.Folders) == 0 {
		fmt.Fprintln(out, "No matching items in the scanned locations.")
	} else {
		fmt.Fprintln(out, "Folder sizes include nested items and files listed separately. Use sarono large --path DIR to look inside.")
	}
	if r.Skipped > 0 {
		fmt.Fprintf(out, "%d entries skipped (unreadable, other owner or volume, or depth limit).\n", r.Skipped)
	}
}

func large(home *os.Root, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("large", flag.ContinueOnError)
	minMiB := fs.Int64("min-mib", largeMinimum>>20, "minimum size on disk in MiB")
	limit := fs.Int("limit", largeLimit, "maximum results per list")
	rel := fs.String("path", "", "inspect a specific directory relative to home")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *minMiB < 1 || *minMiB > 1<<40 || *limit < 1 || *limit > 100 {
		return errors.New("use sarono large [--min-mib N] [--limit 1..100] [--path DIR]")
	}
	dir := home
	if *rel != "" && *rel != "." {
		var err error
		dir, err = openDir(home, *rel)
		if err != nil {
			return fmt.Errorf("use a directory relative to home: %w", err)
		}
		defer dir.Close()
	}
	if *rel == "" && runtime.GOOS == "darwin" {
		fmt.Fprintln(out, "Default scan skips protected locations. Use --path Downloads or --path . to include them.")
	}
	measureLarge(dir, *rel, *minMiB<<20, *limit).show(out, *minMiB<<20)
	return nil
}

// Keep file names out of notifications. Only report arrivals and significant
// growth, so small changes to a large database do not cause daily alerts.
func (r largeReport) changed(previous largeReport) bool {
	for _, pair := range [][2][]diskItem{{r.Folders, previous.Folders}, {r.Nested, previous.Nested}, {r.Files, previous.Files}} {
		for _, item := range pair[0] {
			i := slices.IndexFunc(pair[1], func(old diskItem) bool { return old.Path == item.Path })
			if i < 0 || item.Bytes-pair[1][i].Bytes >= largeMinimum {
				return true
			}
		}
	}
	return false
}
