package main

import (
	"bytes"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLargeRanksAndProtects(t *testing.T) {
	h, _ := fixture(t)
	for _, name := range []string{"Library/Developer/CoreSimulator/sample", "other/data", "other/extra", "other/nested/archive"} {
		put(t, h, name)
	}
	must(t, h.Link("other/data", "other/hardlink"))
	must(t, h.Symlink("other", "shortcut"))
	must(t, h.Symlink("..", "other/loop"))
	file, err := h.OpenFile("other/sparse", os.O_CREATE|os.O_WRONLY, 0600)
	must(t, err)
	must(t, file.Truncate(1<<30))
	must(t, file.Close())
	info, err := h.Stat("other/data")
	must(t, err)
	block := allocated(info)
	report := measureLarge(h, "", block, 10)
	if len(report.Folders) != 2 || len(report.Files) != 4 || report.Folders[0] != (diskItem{"other", 3 * block}) || report.Folders[1].Path != "Library/Developer/CoreSimulator" {
		t.Fatalf("%+v", report)
	}
	report = measureLarge(h, "", block*2, 1)
	if len(report.Folders) != 1 || report.Folders[0].Path != "other" || len(report.Files) != 0 {
		t.Fatal(report)
	}
	if r := measureLarge(h, "", block, 1); len(r.Files) != 1 || r.Files[0].Path != "Library/Developer/CoreSimulator/sample" {
		t.Fatal(r)
	}
	for _, args := range [][]string{{"--path", "../outside"}, {"--path", "shortcut"}, {"--path", "/tmp"}, {"--clean"}, {"--limit", "0"}, {"--min-mib", "-1"}} {
		if large(h, args, io.Discard) == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	exists(t, h, "other/data", true)
	exists(t, h, "other/hardlink", true)
	exists(t, h, "other/sparse", true)
}

func TestLargeExplicitDirectory(t *testing.T) {
	h, _ := fixture(t)
	const name = "Downloads/sub/test.img"
	put(t, h, name)
	must(t, h.WriteFile(name, bytes.Repeat([]byte("a"), 2<<20), 0600))
	put(t, h, "elsewhere/other")
	if runtime.GOOS == "darwin" {
		if r := measureLarge(h, "", 1<<20, 15); len(r.Files) != 0 {
			t.Fatal(r)
		}
		v := sampleInventory(h)
		put(t, h, "Downloads/app.dmg")
		v.background = true
		v.collect()
		if len(v.items) != 0 {
			t.Fatal(v.items)
		}
	}
	var out bytes.Buffer
	must(t, large(h, []string{"--path", "Downloads", "--min-mib", "1", "--limit", "1"}, &out))
	if !strings.Contains(out.String(), name) || !strings.Contains(out.String(), "folder") || strings.Contains(out.String(), "elsewhere") {
		t.Fatal(out.String())
	}
	exists(t, h, name, true)
}

func TestLargeAlertsAndState(t *testing.T) {
	h, d := fixture(t)
	p := policy{Minimum: gib, Days: 7, Deep: true}
	report := largeReport{Files: []diskItem{{"private.data", largeMinimum}}}
	var alerts []string
	notify := func(message string) error { alerts = append(alerts, message); return nil }
	// Seed a previous day's ranking to verify state round trips and expiry.
	tick := func(at time.Time) {
		must(t, checkWithReview(h, d, p, at, func() (int64, error) { return 10 * gib, nil }, notify, io.Discard, nil, ""))
	}
	tick(now)
	s, err := readState(d)
	must(t, err)
	if !report.changed(s.Large) || report.changed(report) {
		t.Fatal("initial or repeated alert")
	}
	s.Large = report
	must(t, saveState(d, s))
	tick(now.Add(time.Hour))
	saved, err := readState(d)
	must(t, err)
	if len(saved.Large.Files) != 1 || saved.Large.Files[0] != report.Files[0] {
		t.Fatal(saved.Large)
	}
	report.Files[0].Bytes += largeMinimum
	if !report.changed(saved.Large) {
		t.Fatal("missed growth")
	}
	tick(now.Add(24 * time.Hour))
	s, err = readState(d)
	must(t, err)
	if len(s.Large.Files) != 0 || len(alerts) != 0 {
		t.Fatal(s.Large, alerts)
	}
}

func TestLargeNestedOutput(t *testing.T) {
	h, _ := fixture(t)
	const dir = ".tool/worktrees/project/src-tauri/target"
	put(t, h, dir+"/debug/a")
	put(t, h, dir+"/debug/b")
	info, err := h.Stat(dir + "/debug/a")
	must(t, err)
	size := allocated(info) * 2
	report := measureLarge(h, "", size, largeLimit)
	if len(report.Folders) != 1 || report.Folders[0] != (diskItem{".tool", size}) || len(report.Nested) != 1 || report.Nested[0] != (diskItem{dir, size}) || len(report.Files) != 0 {
		t.Fatal(report)
	}
	if !(largeReport{Nested: report.Nested}).changed(largeReport{}) {
		t.Fatal("missed nested folder")
	}
	if len(scan(h, now).Files) != 0 {
		t.Fatal("large output eligible for automatic cleanup")
	}
}
