package main

import (
	"errors"
	"os"
	"path"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var editors = []string{"Code", "Code - Insiders", "Cursor", "Antigravity"}
var desktopApps = []string{"Slack", "Discord", "Claude", "Codex", "t3code", "t3code-v2"}

func configRoot(platform string) string {
	if platform == "darwin" {
		return "Library/Application Support/"
	}
	return ".config/"
}

func appRoots(platform string) []string {
	var roots []string
	for _, app := range append(editors, desktopApps...) {
		base := configRoot(platform) + app + "/"
		roots = append(roots, base+"Cache", base+"Code Cache")
	}
	for _, app := range editors {
		base := configRoot(platform) + app + "/"
		roots = append(roots, base+"CachedExtensionVSIXs", base+"CachedData")
	}
	return roots
}

func appRules(platform string) []rule {
	config := regexp.QuoteMeta(configRoot(platform))
	cache, browsers := "[.]cache/", "google-chrome|chromium|BraveSoftware/Brave-Browser|microsoft-edge"
	if platform == "darwin" {
		cache, browsers = "Library/Caches/", "Google/Chrome|Chromium|BraveSoftware/Brave-Browser|Microsoft Edge"
	}
	apps := strings.Join(append(editors, desktopApps...), "|")
	entry := "/[0-9a-f]{16}_0$"
	return []rule{
		{"vsix", regexp.MustCompile("^" + config + "(?P<app>" + strings.Join(editors, "|") + ")/CachedExtensionVSIXs/[a-zA-Z0-9_-]+[.][a-zA-Z0-9_-]+-[0-9]+[.][0-9]+[.][0-9]+(?:-(?:darwin|linux)-(?:arm64|x64))?$")},
		{"web", regexp.MustCompile("^" + config + "(?P<app>" + apps + ")/Cache/Cache_Data" + entry)},
		{"code", regexp.MustCompile("^" + config + "(?P<app>" + apps + ")/(?:Code Cache|CachedData/[a-f0-9]{40}/chrome)/(?:js|wasm)" + entry)},
		{"browser", regexp.MustCompile("^" + cache + "(?P<app>" + browsers + ")/(?:Default|Profile [0-9]+)/Cache/Cache_Data" + entry)},
	}
}

// A lock, even a dangling symlink, or a missing/unreadable profile keeps
// this app out of cleanup. Cache indexes are activity signals, never targets.
func appIdle(home, dir *os.Root, c candidate, cutoff time.Time) bool {
	profile, err := openDir(home, configRoot(runtime.GOOS)+c.app)
	if err != nil {
		return false
	}
	defer profile.Close()
	for _, name := range []string{"SingletonLock", "SingletonSocket"} {
		if _, err := profile.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	if c.category == "vsix" {
		return true
	}
	index, err := openDir(dir, "index-dir")
	if err != nil {
		return false
	}
	defer index.Close()
	info, err := index.Lstat("the-real-index")
	return err == nil && info.Mode().IsRegular() && metadata(info).Uid == uint32(os.Geteuid()) && info.ModTime().Before(cutoff)
}

// A Chromium cache entry may also have a second stream or sparse data.
// Skip these rather than leave half of an entry behind.
func singlePart(dir *os.Root, c candidate) bool {
	if c.category == "vsix" {
		return true
	}
	stem := strings.TrimSuffix(path.Base(c.name), "_0")
	for _, part := range []string{"_1", "_s"} {
		if _, err := dir.Lstat(stem + part); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}
