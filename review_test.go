package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ageDirs(t *testing.T, h *os.Root) {
	t.Helper()
	must(t, filepath.WalkDir(h.Name(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chtimes(p, old, old)
		}
		return nil
	}))
}

func sampleInventory(h *os.Root) inventory {
	v := newInventory(h, now, 30)
	v.inspectTools = nil
	return v
}

func itemID(t *testing.T, v inventory, name string, selectable bool) int {
	t.Helper()
	for i, f := range v.items {
		if f.name == name {
			if (f.action != "") != selectable {
				t.Fatalf("unexpected eligibility for %+v", f)
			}
			return i + 1
		}
	}
	t.Fatalf("missing %s in %+v, notes %v", name, v.items, v.notes)
	return 0
}

func TestReviewProjects(t *testing.T) {
	h, _ := fixture(t)
	for _, name := range []string{"package.json", "package-lock.json", "node_modules/example/mod.js", ".next/BUILD_ID", ".nuxt/nuxt.json", "turbo.json", ".turbo/cache/task", "src-tauri/Cargo.toml", "src-tauri/target/.rustc_info.json", "Package.swift", ".build/workspace-state.json", "notes.txt"} {
		put(t, h, "Projects/app/"+name)
	}
	must(t, h.Symlink("../../notes.txt", "Projects/app/node_modules/example/link"))
	must(t, exec.Command("touch", "-h", "-t", "202501010000", filepath.Join(h.Name(), "Projects/app/node_modules/example/link")).Run())
	ageDirs(t, h)
	v := sampleInventory(h)
	v.tool = func(name string, args ...string) ([]byte, error) {
		if name != "git" || !strings.Contains(strings.Join(args, " "), "ls-files --cached -- ") {
			t.Fatal(args)
		}
		if args[len(args)-1] == ".nuxt" {
			return []byte(".nuxt/nuxt.json"), nil
		}
		return nil, nil
	}
	v.collect()
	for _, name := range []string{"node_modules", ".next", ".turbo", "src-tauri/target", ".build", ".nuxt"} {
		itemID(t, v, "Projects/app/"+name, name != ".nuxt")
	}
	if len(v.items) != 6 {
		t.Fatal(v.items)
	}
	id := itemID(t, v, "Projects/app/node_modules", true)
	input := fmt.Sprintf("%d\nDELETE\n", id)
	must(t, v.choose(strings.NewReader(fmt.Sprintf("%d\nno\n", id)), io.Discard))
	exists(t, h, "Projects/app/node_modules", true)
	must(t, h.Chtimes("Projects/app/notes.txt", now, now))
	if err := v.choose(strings.NewReader(input), io.Discard); err == nil {
		t.Fatal("project became active")
	}
	exists(t, h, "Projects/app/node_modules", true)
	must(t, h.Chtimes("Projects/app/notes.txt", old, old))
	v.collect()
	must(t, v.choose(strings.NewReader(input), io.Discard))
	exists(t, h, "Projects/app/node_modules", false)
	exists(t, h, "Projects/app/notes.txt", true)
	exists(t, h, "Projects/app/.next/BUILD_ID", true)
}
func TestReviewProtection(t *testing.T) {
	h, _ := fixture(t)
	for _, file := range []string{"app/package.json", "app/node_modules/mod.js", "app/.next/BUILD_ID", "app/.next/.env.local", "app/.nuxt/nuxt.json", "app/.nuxt/.git/config", "Downloads/personal.zip", "Downloads/keep.dmg", "Downloads/old.pkg"} {
		put(t, h, file)
	}
	must(t, h.Link("Downloads/keep.dmg", "other"))
	must(t, h.Symlink("old.pkg", "Downloads/link.pkg"))
	ageDirs(t, h)
	v := sampleInventory(h)
	v.tool = func(string, ...string) ([]byte, error) { return nil, nil }
	v.collect()
	if len(v.items) != 5 {
		t.Fatal(v.items)
	}
	for _, name := range []string{"app/node_modules", "app/.next", "app/.nuxt", "Downloads/keep.dmg"} {
		itemID(t, v, name, false)
	}
	id := itemID(t, v, "Downloads/old.pkg", true)
	must(t, h.Rename("Downloads/old.pkg", "original"))
	put(t, h, "Downloads/old.pkg")
	if err := v.choose(strings.NewReader(fmt.Sprintf("%d\nDELETE\n", id)), io.Discard); err == nil {
		t.Fatal("removed replacement")
	}
	exists(t, h, "Downloads/old.pkg", true)
	for _, args := range [][]string{{"--projects", ".."}, {"--projects", "/tmp"}, {"--days", "6"}} {
		if review(h, args) == nil {
			t.Fatal(args)
		}
	}
}
func TestReviewVersionsAndOrphans(t *testing.T) {
	h, _ := fixture(t)
	root := ".local/share/claude/versions/"
	for _, n := range []string{"1.2.1", "1.2.2", "1.2.9", "1.2.10"} {
		put(t, h, root+n)
		must(t, h.Chmod(root+n, 0755))
	}
	must(t, h.MkdirAll(".local/bin", 0700))
	must(t, h.Symlink("../share/claude/versions/1.2.1", ".local/bin/claude"))
	const base = ".codex/worktrees/1234/proj/"
	for _, name := range []string{".venv/pyvenv.cfg", ".venv/bin/activate", "source.py"} {
		put(t, h, base+name)
	}
	gitdir := "gone/.git/worktrees/proj"
	must(t, h.WriteFile(base+".git", []byte("gitdir: "+filepath.Join(h.Name(), gitdir)), 0600))
	ageDirs(t, h)
	v := sampleInventory(h)
	v.collect()
	itemID(t, v, root+"1.2.2", true)
	id := itemID(t, v, base+".venv", true)
	if len(v.items) != 2 || len(v.notes) != 1 {
		t.Fatal(v.items, v.notes)
	}
	must(t, v.choose(strings.NewReader(fmt.Sprintf("%d\nDELETE\n", id)), io.Discard))
	exists(t, h, base+"source.py", true)
	exists(t, h, base+".git", true)
	exists(t, h, base+".venv", false)
	must(t, h.MkdirAll(gitdir, 0700))
	v.collect()
	if len(v.notes) != 0 {
		t.Fatal(v.notes)
	}
}
func TestReviewExternal(t *testing.T) {
	h, _ := fixture(t)
	const id = "12345678-1234-1234-1234-123456789ABC"
	const rel = "Library/Developer/CoreSimulator/Devices/" + id
	put(t, h, rel+"/device.plist")
	put(t, h, rel+"/data/app")
	ageDirs(t, h)
	v := sampleInventory(h)
	var calls []string
	const host = "unix:///test.sock"
	available := false
	v.inspectTools = func(v *inventory) { v.docker(host); v.simulators() }
	v.tool = func(name string, args ...string) ([]byte, error) {
		cmd := name + " " + strings.Join(args, " ")
		switch cmd {
		case "docker --host " + host + " system df --format {{json .}}":
			return []byte(`{"Type":"Images","Reclaimable":"1GB"}
{"Type":"Build Cache","Reclaimable":"2GB"}
{"Type":"Local Volumes","Reclaimable":"3GB"}
{"Type":"Containers","Reclaimable":"4GB"}`), nil
		case "/usr/bin/xcrun simctl list devices --json":
			return []byte(fmt.Sprintf(`{"devices":{"ios":[{"name":"Phone","isAvailable":%t,"state":"Shutdown","udid":%q,"dataPath":%q,"dataPathSize":1234},{"state":"Booted","isAvailable":false,"udid":%q,"dataPath":%q}]}}`, available, id, filepath.Join(h.Name(), rel, "data"), id, filepath.Join(h.Name(), rel, "data"))), nil
		}
		calls = append(calls, cmd)
		return nil, nil
	}
	v.collect()
	if len(v.items) != 3 || len(calls) > 0 {
		t.Fatal(v.items, calls)
	}
	for i := range v.items {
		must(t, v.choose(strings.NewReader(fmt.Sprintf("%d\nDELETE\n", i+1)), io.Discard))
	}
	want := "/usr/bin/xcrun simctl delete " + id + "\ndocker --host " + host + " image prune --force --filter until=720h\ndocker --host " + host + " builder prune --force --filter until=720h --all"
	if strings.Join(calls, "\n") != want {
		t.Fatal(calls)
	}
	available = true
	if v.choose(strings.NewReader("1\nDELETE\n"), io.Discard) == nil || len(calls) != 3 {
		t.Fatal("deleted available simulator")
	}
}
func TestDailyReview(t *testing.T) {
	h, d := fixture(t)
	put(t, h, "Downloads/old.dmg")
	p, _, _, err := options("enable", []string{"--deep", "--auto=go"})
	must(t, err)
	if !bytes.Contains(agentXML("sarono", p), []byte("<string>--deep</string>")) {
		t.Fatal("missing flag")
	}
	scans := 0
	for _, delta := range []time.Duration{0, 5 * time.Minute, 23 * time.Hour, 24 * time.Hour} {
		must(t, checkWithReview(h, d, p, now.Add(delta), func() (int64, error) { return gib, nil }, nil, io.Discard, func(*inventory) { scans++ }, ""))
		exists(t, h, "Downloads/old.dmg", true)
	}
	s, err := readState(d)
	must(t, err)
	if scans != 2 || !strings.Contains(s.ReviewSummary, "1 selectable") {
		t.Fatal(scans, s.ReviewSummary)
	}
	for _, category := range []string{"modules", "build", "installer", "ai", "docker", "simulator", "version"} {
		if _, _, _, err := options("enable", []string{"--auto=" + category}); err == nil {
			t.Fatal(category)
		}
	}
}

func TestReviewUnknownVenvAndBrokenService(t *testing.T) {
	h, _ := fixture(t)
	const base = ".claude/worktrees/repo/"
	for _, name := range []string{".venv/pyvenv.cfg", ".venv/bin/activate", ".venv/work.py"} {
		put(t, h, base+name)
	}
	must(t, h.WriteFile(base+".git", []byte("gitdir: "+filepath.Join(h.Name(), "lost/.git/worktrees/repo")), 0600))
	ageDirs(t, h)
	v := sampleInventory(h)
	v.tool = func(string, ...string) ([]byte, error) { return nil, os.ErrNotExist }
	v.inspectTools = func(v *inventory) { v.docker("unix:///test.sock"); v.simulators() }
	v.collect()
	itemID(t, v, base+".venv", false)
	if len(v.notes) != 3 {
		t.Fatal(v.notes)
	}
	if err := v.choose(strings.NewReader("1\nDELETE\n"), io.Discard); err == nil {
		t.Fatal("selected protected item")
	}
	exists(t, h, base+".venv/work.py", true)
}
