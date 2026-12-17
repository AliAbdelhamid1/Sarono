package main

import (
	"io"
	"os"
	"path"
	"runtime"
	"strings"
	"testing"
	"time"
)

const entryName = "0123456789abcdef_0"

func addEntry(t *testing.T, h *os.Root, dir string) string {
	t.Helper()
	put(t, h, dir+"/index-dir/the-real-index")
	put(t, h, dir+"/"+entryName)
	return dir + "/" + entryName
}

func TestAppSelection(t *testing.T) {
	h, _ := fixture(t)
	base := configRoot(runtime.GOOS) + "Code/"
	vsix := base + "CachedExtensionVSIXs/example.linter-1.2.3"
	put(t, h, vsix)
	web := addEntry(t, h, base+"Cache/Cache_Data")
	js := addEntry(t, h, base+"Code Cache/js")
	wasm := addEntry(t, h, base+"CachedData/"+strings.Repeat("a", 40)+"/chrome/wasm")
	protected := []string{
		base + "CachedExtensionVSIXs/notes.txt",
		base + "CachedExtensionVSIXs/example.linter-1.2.3.backup",
		base + "Cache/Cache_Data/index",
		base + "Cache/Cache_Data/old.db",
		base + "Cache/Cache_Data/index-dir/the-real-index",
		base + "Service Worker/CacheStorage/" + entryName,
		base + "Local Storage/" + entryName,
		base + "Cookies",
		".vscode/extensions/example.linter-1.2.3/package.json",
	}
	for _, file := range protected {
		put(t, h, file)
	}
	cutoff := now.Add(-7 * 24 * time.Hour)
	r := scan(h, cutoff)
	if len(r.Files) != 4 {
		t.Fatalf("%+v", r.Files)
	}
	done, err := trim(h, r, policy{Minimum: gib, Auto: []string{"vsix", "code"}}, cutoff, func() (int64, error) { return 0, nil }, batchLimit, io.Discard)
	must(t, err)
	if done.count != 3 || done.skipped != 0 {
		t.Fatal(done)
	}
	for _, file := range []string{vsix, js, wasm} {
		exists(t, h, file, false)
	}
	for _, file := range append(protected, web) {
		exists(t, h, file, true)
	}
}

func TestBrowserGuardsBeforeAndAfterScan(t *testing.T) {
	for _, change := range []string{"locked", "socket", "index changed", "no index", "second stream", "sparse"} {
		t.Run(change, func(t *testing.T) {
			h, _ := fixture(t)
			app, root := "google-chrome", ".cache/"
			if runtime.GOOS == "darwin" {
				app, root = "Google/Chrome", "Library/Caches/"
			}
			profile := configRoot(runtime.GOOS) + app
			dir := root + app + "/Profile 1/Cache/Cache_Data"
			entry := addEntry(t, h, dir)
			cutoff := now.Add(-7 * 24 * time.Hour)
			if len(scan(h, cutoff).Files) != 0 {
				t.Fatal("missing profile treated as idle")
			}
			must(t, h.MkdirAll(profile, 0700))
			r := scan(h, cutoff)
			if len(r.Files) != 1 || r.Files[0].category != "browser" {
				t.Fatal(r.Files)
			}
			index := dir + "/index-dir/the-real-index"
			switch change {
			case "locked":
				must(t, h.Symlink("missing", profile+"/SingletonLock"))
			case "socket":
				put(t, h, profile+"/SingletonSocket")
			case "index changed":
				must(t, h.Chtimes(index, old, now))
			case "no index":
				must(t, h.Remove(index))
			case "second stream":
				put(t, h, strings.TrimSuffix(entry, "_0")+"_1")
			case "sparse":
				put(t, h, strings.TrimSuffix(entry, "_0")+"_s")
			}
			if remove(h, r.Files[0], cutoff) == nil || len(scan(h, cutoff).Files) != 0 {
				t.Fatal("accepted busy or incomplete cache")
			}
			exists(t, h, entry, true)
		})
	}
}

func TestAppLayouts(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		root := configRoot(platform)
		base := ".cache/chromium/"
		if platform == "darwin" {
			base = "Library/Caches/Chromium/"
		}
		match := func(file string) string {
			for _, r := range appRules(platform) {
				if r.match.MatchString(file) {
					if r.match.SubexpIndex("app") < 0 {
						t.Fatal("missing app guard", file)
					}
					return r.name
				}
			}
			return ""
		}
		for file, want := range map[string]string{
			root + "Code/CachedExtensionVSIXs/a.b-1.0.0-darwin-arm64":   "vsix",
			root + "t3code-v2/Code Cache/js/" + entryName:               "code",
			root + "Claude/Cache/Cache_Data/" + entryName:               "web",
			base + "Default/Cache/Cache_Data/" + entryName:              "browser",
			base + "Default/Service Worker/CacheStorage/" + entryName:   "",
			base + "Unknown/Cache/Cache_Data/" + entryName:              "",
			root + "Other/Cache/Cache_Data/" + entryName:                "",
			root + "Code/Code Cache/js/" + entryName + ".bak":           "",
			root + "Slack/CachedExtensionVSIXs/a.b-1.0.0":               "",
			path.Join(root, "Code/Cache/Cache_Data/0123456789abcdef_1"): "",
		} {
			if got := match(file); got != want {
				t.Errorf("%s: got %s want %s", file, got, want)
			}
		}
	}
}

func TestRetentionOptions(t *testing.T) {
	for _, cmd := range []string{"scan", "check", "enable"} {
		for _, days := range []string{"", "3", "30"} {
			var args []string
			want := days
			if days != "" {
				args = []string{"--days", days}
			} else {
				want = "7"
			}
			p, _, _, err := options(cmd, args)
			must(t, err)
			if len(p.Auto) > 0 || !strings.Contains(string(agentXML("/bin/sarono", p)), "<string>"+want+"</string>") {
				t.Fatal(p)
			}
		}
	}
}
