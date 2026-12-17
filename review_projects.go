package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

func regular(dir *os.Root, name string) bool {
	info, err := dir.Lstat(name)
	return err == nil && info.Mode().IsRegular()
}

func (v *inventory) localProjects() {
	seen := make(map[string]bool)
	var search func(string, int, bool)
	search = func(rel string, depth int, ai bool) {
		if seen[rel] {
			return
		}
		seen[rel] = true
		dir, err := v.sub(rel)
		if err != nil {
			return
		}
		defer dir.Close()
		if rel != "." {
			v.project(dir, rel, ai)
			if regular(dir, "package.json") && regular(dir, "src-tauri/Cargo.toml") {
				search(path.Join(rel, "src-tauri"), 0, ai)
			}
		}
		if depth == 0 {
			return
		}
		names, err := entries(dir)
		if err != nil {
			v.note("Cannot list %q", rel)
			return
		}
		for _, n := range names {
			if strings.HasPrefix(n, ".") || slices.Contains([]string{"node_modules", "target", "dist", "out", "build", "vendor", "Library", "Applications", "Downloads", "Pictures", "Movies", "Music", "Public", "Desktop", "Documents"}, n) {
				continue
			}
			info, err := dir.Lstat(n)
			if err != nil || !info.IsDir() {
				continue
			}
			next := depth - 1
			if rel == "." && slices.Contains([]string{"projects", "src", "code", "repos", "developer", "workspace", "github"}, strings.ToLower(n)) {
				next = 3
			}
			search(path.Join(rel, n), next, ai)
		}
	}
	if v.projects != "" {
		search(v.projects, 3, false)
	}
	search(".", 1, false)
	for _, root := range []string{".codex/worktrees", ".claude/worktrees"} {
		search(root, 3, true)
	}
	if runtime.GOOS == "darwin" {
		const derived = "Library/Developer/Xcode/DerivedData"
		for _, n := range v.list(derived) {
			if !derivedName.MatchString(n) {
				continue
			}
			v.addFile("build", path.Join(derived, n, "Build/Intermediates.noindex"), "Xcode intermediates · rebuild required", true)
		}
	}
}

// Broken Git pointers are evidence of an orphan. Never remove the checkout
// itself, even when the original repository no longer exists.
func (v *inventory) orphan(dir *os.Root) bool {
	info, err := dir.Lstat(".git")
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return false
	}
	b, err := dir.ReadFile(".git")
	if err != nil {
		return false
	}
	dest, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok || !path.IsAbs(dest) || !strings.Contains(dest, "/.git/worktrees/") {
		return false
	}
	rel, err := filepath.Rel(v.home.Name(), dest)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	target, err := openDir(v.home, rel)
	if err == nil {
		target.Close()
	}
	return errors.Is(err, os.ErrNotExist)
}

func (v *inventory) project(dir *os.Root, rel string, ai bool) {
	node, rust, swift := regular(dir, "package.json"), regular(dir, "Cargo.toml"), regular(dir, "Package.swift")
	orphan := ai && v.orphan(dir)
	if !node && !rust && !swift && !orphan {
		return
	}
	if orphan {
		v.note("Orphaned AI worktree %q · checkout and source protected", rel)
	}
	// Look at source changes as well as cache activity. Avoid counting
	// directory reads made by the scanner as recent project work.
	quiet := v.quiet(dir, 0)
	offer := func(kind, name string, valid bool) {
		info, err := dir.Lstat(name)
		if err != nil || !info.IsDir() {
			return
		}
		safe := quiet && valid
		why := "rebuild or reinstall required"
		if !quiet {
			why = "active or unreadable project"
		} else if !valid {
			why = "missing rebuild markers"
		}
		if safe && kind == "ai" {
			why = "orphaned virtual environment · verify local packages are reproducible"
		}
		if safe && kind != "ai" {
			// git ls-files checks the index without running project scripts.
			data, err := v.tool("git", "-C", path.Join(v.home.Name(), rel), "-c", "core.fsmonitor=false", "ls-files", "--cached", "--", name)
			if err != nil || len(data) > 0 {
				safe = false
				why = "tracked files or Git status unknown"
			}
		}
		v.addFile(kind, path.Join(rel, name), why, safe)
	}
	if node {
		locked := regular(dir, "package-lock.json") || regular(dir, "pnpm-lock.yaml") || regular(dir, "yarn.lock") || regular(dir, "bun.lock")
		offer("modules", "node_modules", locked)
		offer("build", ".next", regular(dir, ".next/BUILD_ID") || regular(dir, ".next/build-manifest.json"))
		offer("build", ".nuxt", regular(dir, ".nuxt/nuxt.json"))
		offer("build", ".turbo", regular(dir, "turbo.json"))
	}
	if rust {
		offer("build", "target", regular(dir, "target/.rustc_info.json") || regular(dir, "target/CACHEDIR.TAG"))
	}
	if swift {
		offer("build", ".build", regular(dir, ".build/workspace-state.json"))
	}
	if orphan {
		offer("ai", ".venv", virtualenv(dir))
	}
}

// A broken worktree pointer alone says nothing about the contents of .venv.
func virtualenv(project *os.Root) bool {
	dir, err := openDir(project, ".venv")
	if err != nil {
		return false
	}
	defer dir.Close()
	if !regular(dir, "pyvenv.cfg") || !regular(dir, "bin/activate") {
		return false
	}
	names, err := entries(dir)
	if err != nil {
		return false
	}
	for _, name := range names {
		switch name {
		case "bin", "include", "lib", "lib64", "share", "pyvenv.cfg", "CACHEDIR.TAG", ".gitignore", ".lock":
		default:
			return false
		}
	}
	return true
}

func (v *inventory) quiet(dir *os.Root, depth int) bool {
	if depth > 16 {
		return false
	}
	root, err := dir.Stat(".")
	if err != nil || !root.ModTime().Before(v.cutoff) {
		return false
	}
	names, err := entries(dir)
	if err != nil {
		return false
	}
	for _, name := range names {
		if slices.Contains([]string{".git", "node_modules", ".next", "target", ".build", ".turbo", ".nuxt", ".venv"}, name) {
			continue
		}
		info, err := dir.Lstat(name)
		if err != nil || !info.ModTime().Before(v.cutoff) || metadata(info).Dev != metadata(root).Dev {
			return false
		}
		if info.IsDir() {
			sub, err := child(dir, name, info)
			if err != nil {
				return false
			}
			ok := v.quiet(sub, depth+1)
			sub.Close()
			if !ok {
				return false
			}
		}
	}
	return true
}

var derivedName = regexp.MustCompile("^[^/]+-[a-z]{28}$")
var versionName = regexp.MustCompile("^[0-9]{1,8}[.][0-9]{1,8}[.][0-9]{1,8}$")
var bottle = regexp.MustCompile("^[0-9a-f]{64}--.+[.](dmg|pkg|zip)$")

func (v *inventory) appFiles() {
	for _, root := range []string{"Downloads", "Library/Caches/Homebrew/downloads"} {
		// A macOS privacy prompt here can block the monitor lock indefinitely.
		if v.background && runtime.GOOS == "darwin" && root == "Downloads" {
			continue
		}
		if runtime.GOOS != "darwin" && root != "Downloads" {
			continue
		}
		dir, err := openDir(v.home, root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				v.note("Cannot inspect %q", root)
			}
			continue
		}
		for _, name := range v.list(root) {
			if !regular(dir, name) || strings.HasPrefix(name, ".") {
				continue
			}
			if root == "Downloads" && !slices.Contains([]string{".dmg", ".pkg", ".deb", ".rpm", ".appimage"}, strings.ToLower(path.Ext(name))) {
				continue
			}
			if root != "Downloads" && !bottle.MatchString(name) {
				continue
			}
			v.addFile("installer", root+"/"+name, "installer or disk image · verify another copy is available", true)
		}
		dir.Close()
	}
	for _, app := range []string{"claude", "cursor-agent"} {
		root := ".local/share/" + app + "/versions"
		var versions []string
		for _, name := range v.list(root) {
			if versionName.MatchString(name) {
				versions = append(versions, name)
			}
		}
		slices.SortFunc(versions, func(a, b string) int {
			var x, y [3]int
			fmt.Sscanf(a, "%d.%d.%d", &x[0], &x[1], &x[2])
			fmt.Sscanf(b, "%d.%d.%d", &y[0], &y[1], &y[2])
			return slices.Compare(y[:], x[:])
		})
		active, err := v.home.Readlink(".local/bin/" + app)
		if err != nil {
			continue
		}
		if !path.IsAbs(active) {
			active = path.Join(v.home.Name(), ".local/bin", active)
		}
		if path.Dir(active) != path.Join(v.home.Name(), root) || !slices.Contains(versions, path.Base(active)) {
			continue
		}
		activeInfo, err := os.Stat(active)
		if err != nil || !activeInfo.Mode().IsRegular() {
			continue
		}
		for i, name := range versions {
			if i < 2 || name == path.Base(active) {
				continue
			}
			rel := root + "/" + name
			if info, err := v.home.Lstat(rel); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 && !os.SameFile(info, activeInfo) {
				v.addFile("version", rel, "older "+app+" executable · check for pinned uses", true)
			}
		}
	}
}
