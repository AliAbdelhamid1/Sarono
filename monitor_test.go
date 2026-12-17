package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
var old = now.Add(-45 * 24 * time.Hour)

const cargoDir = ".cargo/registry/cache/index.crates.io-1949cf8c6b5b557f/"
const cargoFile = cargoDir + "example-1.0.0.crate"

var npmFile = ".npm/_cacache/content-v2/sha512/aa/bb/" + strings.Repeat("c", 124)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*os.Root, *os.Root) {
	t.Helper()
	home, err := os.OpenRoot(t.TempDir())
	must(t, err)
	t.Cleanup(func() { home.Close() })
	must(t, home.Mkdir(".sarono", 0700))
	state, err := home.OpenRoot(".sarono")
	must(t, err)
	t.Cleanup(func() { state.Close() })
	return home, state
}

func put(t *testing.T, home *os.Root, rel string) {
	t.Helper()
	must(t, home.MkdirAll(filepath.Dir(rel), 0700))
	must(t, home.WriteFile(rel, bytes.Repeat([]byte("data"), 2048), 0600))
	must(t, home.Chtimes(rel, old, old))
}

func exists(t *testing.T, home *os.Root, rel string, want bool) {
	t.Helper()
	_, err := home.Lstat(rel)
	if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("%q want present=%v, got %v", rel, want, err)
	}
}

func TestPressureAndDailyLimit(t *testing.T) {
	h, d := fixture(t)
	for _, name := range []string{cargoFile, npmFile, ".cache/unrecognized/archive", "Downloads/example-1.0.0.crate", cargoDir + "notes.txt"} {
		put(t, h, name)
	}
	p := policy{Minimum: 15 * gib, Days: 30, Auto: []string{"cargo"}}
	var alerts []string
	notify := func(message string) error { alerts = append(alerts, message); return nil }
	tick := func(after time.Duration, gb int64) {
		t.Helper()
		must(t, check(h, d, p, now.Add(after), func() (int64, error) { return gb * gib, nil }, notify, io.Discard))
	}
	tick(0, 25)
	tick(5*time.Minute, 22)
	if len(alerts) != 1 || !strings.Contains(alerts[0], "down 2 GiB") {
		t.Fatal(alerts)
	}
	exists(t, h, cargoFile, true)
	tick(10*time.Minute, 12)
	if len(alerts) != 2 || !strings.Contains(alerts[1], "files removed: 1") {
		t.Fatal(alerts)
	}
	exists(t, h, cargoFile, false)
	for _, name := range []string{npmFile, ".cache/unrecognized/archive", "Downloads/example-1.0.0.crate", cargoDir + "notes.txt"} {
		exists(t, h, name, true)
	}
	put(t, h, cargoFile)
	tick(15*time.Minute, 12)
	tick(2*time.Hour, 12)
	if len(alerts) != 2 {
		t.Fatal("duplicate low-space alert", alerts)
	}
	exists(t, h, cargoFile, true)
	tick(25*time.Hour, 12)
	exists(t, h, cargoFile, false)
}

func TestDefaultOnlyAlertsAndPolicyChange(t *testing.T) {
	h, d := fixture(t)
	put(t, h, cargoFile)
	free := func() (int64, error) { return gib, nil }
	p := policy{Minimum: 15 * gib, Days: 30}
	must(t, check(h, d, p, now, free, nil, io.Discard))
	exists(t, h, cargoFile, true)
	p.Auto = []string{"cargo"}
	must(t, check(h, d, p, now.Add(time.Minute), free, nil, io.Discard))
	exists(t, h, cargoFile, false)
}

func TestRejectUnsafeOrRecentFiles(t *testing.T) {
	h, _ := fixture(t)
	for _, name := range []string{"recent", "used", "exec", "hard", "boundary", "normal"} {
		put(t, h, cargoDir+name+"-1.crate")
	}
	cutoff := now.Add(-30 * 24 * time.Hour)
	must(t, h.Chtimes(cargoDir+"recent-1.crate", old, now))
	must(t, h.Chtimes(cargoDir+"used-1.crate", now, old))
	must(t, h.Chtimes(cargoDir+"boundary-1.crate", old, cutoff))
	must(t, h.Chmod(cargoDir+"exec-1.crate", 0700))
	must(t, h.Link(cargoDir+"hard-1.crate", "alias"))
	must(t, h.Symlink("normal-1.crate", cargoDir+"sym-1.crate"))
	put(t, h, "Documents/"+strings.TrimPrefix(npmFile, ".npm/"))
	must(t, h.Symlink("Documents", ".npm"))
	r := scan(h, cutoff)
	if len(r.Files) != 1 || r.Files[0].name != cargoDir+"normal-1.crate" {
		t.Fatalf("unexpected candidates %+v", r.Files)
	}
	// A new file at the same path and with the same timestamps is not the scanned file.
	must(t, h.Rename(r.Files[0].name, "original"))
	put(t, h, r.Files[0].name)
	if remove(h, r.Files[0], cutoff) == nil {
		t.Fatal("removed replacement")
	}
	must(t, h.Rename(".cargo", "moved"))
	must(t, h.Symlink("moved", ".cargo"))
	if _, err := openDir(h, filepath.Dir(cargoFile)); err == nil {
		t.Fatal("followed swapped directory")
	}
}

func TestStopWhenSpaceReturns(t *testing.T) {
	h, _ := fixture(t)
	put(t, h, cargoFile)
	put(t, h, npmFile)
	p := policy{Minimum: 15 * gib, Days: 30, Auto: []string{"npm", "cargo"}}
	cutoff := now.Add(-30 * 24 * time.Hour)
	r := scan(h, cutoff)
	readings := []int64{p.Minimum - 1, p.Minimum}
	result, err := trim(h, r, p, cutoff, func() (int64, error) { v := readings[0]; readings = readings[1:]; return v, nil }, batchLimit, io.Discard)
	must(t, err)
	if result.count != 1 || len(scan(h, cutoff).Files) != 1 {
		t.Fatal(result)
	}
}

func TestInvalidStatePreventsDeletion(t *testing.T) {
	h, d := fixture(t)
	put(t, h, cargoFile)
	must(t, d.WriteFile("state.json", []byte("bad state"), 0600))
	err := check(h, d, policy{Minimum: gib, Days: 30, Auto: []string{"cargo"}}, now, func() (int64, error) { return 0, nil }, nil, io.Discard)
	if err == nil {
		t.Fatal("accepted corrupt state")
	}
	exists(t, h, cargoFile, true)
}

func TestDriftAndCadence(t *testing.T) {
	s := state{Policy: policy{Minimum: 10 * gib}}
	_, _, deep := s.sample(now, 25*gib)
	if !deep {
		t.Fatal("first scan")
	}
	s.LastScan = now
	_, rapid, deep := s.sample(now.Add(5*time.Minute), 25*gib)
	if rapid || deep {
		t.Fatal("unnecessary scan")
	}
	_, rapid, deep = s.sample(now.Add(70*time.Minute), 20*gib)
	if rapid || !deep {
		t.Fatal("expired reading used or hourly scan missed")
	}
	name, n := growth(map[string]int64{"a": 5 * gib}, map[string]int64{"a": 4 * gib, "b": 2 * gib})
	if name != "b" || n != 2*gib {
		t.Fatal(name, n)
	}
	if _, n = growth(nil, map[string]int64{"b": 2 * gib}); n != 0 {
		t.Fatal("first scan treated as growth")
	}
}

func TestRules(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		base := ".cache/"
		special := base + "thumbnails/large/" + strings.Repeat("e", 32) + ".png"
		if platform == "darwin" {
			base = "Library/Caches/"
			special = base + "Homebrew/downloads/" + strings.Repeat("3", 64) + "--cmake--1.arm64.bottle.tar.gz"
		}
		for _, name := range []string{cargoFile, npmFile, special, base + "go-build/aa/" + strings.Repeat("a", 64) + "-d", base + "pip/http-v2/0/1/2/3/4/" + strings.Repeat("a", 56) + ".body"} {
			hits := 0
			for _, r := range rulesFor(platform) {
				if r.match.MatchString(name) {
					hits++
				}
				if r.match.MatchString(name+".backup") || r.match.MatchString("other/"+name) {
					t.Fatal("overbroad rule", r.name)
				}
			}
			if hits != 1 {
				t.Fatal(platform, name, hits)
			}
		}
	}
}

func TestOptionsAndLaunchAgent(t *testing.T) {
	for _, flags := range [][]string{{"--days", "0"}, {"--days", "2"}, {"--min-free", "-1"}, {"--auto=all"}, {"--auto=go,"}, {"--auto=go,go"}, {"--auto=/tmp"}, {"--bogus"}} {
		if _, _, _, err := options("check", flags); err == nil {
			t.Fatal("accepted", flags)
		}
	}
	p, _, _, err := options("enable", []string{"--auto=go,pip"})
	must(t, err)
	data := agentXML("/Users/test/A & B/sarono", p)
	for _, part := range []string{"A &amp; B", "<integer>300</integer>", "--notify", "--auto=go,pip", "<string>7</string>"} {
		if !bytes.Contains(data, []byte(part)) {
			t.Fatal(part)
		}
	}
	if runtime.GOOS == "darwin" {
		cmd := exec.Command("/usr/bin/plutil", "-lint", "-")
		cmd.Stdin = bytes.NewReader(data)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
}

func TestBatchBoundAndStalePlan(t *testing.T) {
	h, _ := fixture(t)
	put(t, h, cargoFile)
	put(t, h, npmFile)
	p := policy{Minimum: 15 * gib, Days: 30, Auto: []string{"npm", "cargo"}}
	cutoff := now.Add(-30 * 24 * time.Hour)
	r := scan(h, cutoff)
	if len(r.Files) != 2 {
		t.Fatal(r.Files)
	}
	budget := allocated(r.Files[0].info)
	free := func() (int64, error) { return gib, nil }
	done, err := trim(h, r, p, cutoff, free, budget, io.Discard)
	must(t, err)
	if done.bytes > budget || done.count != 1 {
		t.Fatal(done)
	}
	r = scan(h, cutoff)
	must(t, h.Chtimes(r.Files[0].name, now, old))
	done, err = trim(h, r, p, cutoff, free, batchLimit, io.Discard)
	must(t, err)
	if done.count != 0 || done.skipped != 1 {
		t.Fatal("deleted after recent use", done)
	}
}

func TestNotificationFailureAndLock(t *testing.T) {
	h, d := fixture(t)
	p := policy{Minimum: 15 * gib, Days: 30}
	free := func() (int64, error) { return gib, nil }
	failed := errors.New("notification denied")
	err := check(h, d, p, now, free, func(_ string) error {
		if check(h, d, p, now, free, nil, io.Discard) == nil {
			t.Fatal("concurrent check allowed")
		}
		return failed
	}, io.Discard)
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	s, err := readState(d)
	must(t, err)
	if !s.LastAlert.IsZero() || len(s.Events) != 2 || !strings.Contains(s.Events[1], "notification denied") {
		t.Fatal(s)
	}
}

func TestPreviewNeverCleans(t *testing.T) {
	h, _ := fixture(t)
	put(t, h, cargoFile)
	p, files, _, err := options("scan", []string{"--files", "--auto=cargo"})
	must(t, err)
	var b bytes.Buffer
	preview(&b, scan(h, now.Add(-30*24*time.Hour)), p, gib, files)
	if !strings.Contains(b.String(), cargoFile) || !strings.Contains(b.String(), "Preview only") {
		t.Fatal(b.String())
	}
	exists(t, h, cargoFile, true)
}

func TestCriticalAlertBypassesCooldown(t *testing.T) {
	h, d := fixture(t)
	p := policy{Minimum: 15 * gib, Days: 30}
	var alerts []string
	for i, gb := range []int64{6, 5, 1, 1} {
		must(t, check(h, d, p, now.Add(time.Duration(i)*5*time.Minute), func() (int64, error) { return gb * gib, nil }, func(s string) error { alerts = append(alerts, s); return nil }, io.Discard))
	}
	if len(alerts) != 2 || !strings.Contains(alerts[1], "Critical") {
		t.Fatal(alerts)
	}
}

func TestEmptyBatchKeepsAllowance(t *testing.T) {
	for _, reason := range []string{"space recovered", "recent access"} {
		t.Run(reason, func(t *testing.T) {
			h, d := fixture(t)
			put(t, h, cargoFile)
			p := policy{Minimum: 15 * gib, Days: 7, Auto: []string{"cargo"}}
			calls := 0
			free := func() (int64, error) {
				calls++
				if calls >= 2 && reason == "space recovered" {
					return 20 * gib, nil
				}
				if calls == 2 {
					must(t, h.Chtimes(cargoFile, now, old))
				}
				return gib, nil
			}
			must(t, check(h, d, p, now, free, nil, io.Discard))
			s, err := readState(d)
			must(t, err)
			if !s.LastTrim.IsZero() {
				t.Fatal("empty batch consumed allowance")
			}
			exists(t, h, cargoFile, true)
			exists(t, d, cleanupLog, false)
			must(t, h.Chtimes(cargoFile, old, old))
			must(t, check(h, d, p, now.Add(time.Hour), func() (int64, error) { return gib, nil }, nil, io.Discard))
			exists(t, h, cargoFile, false)
		})
	}
}

type failingSync struct{ *os.File }

func (f failingSync) Sync() error { return errors.New("sync failed") }

func TestInterruptedReport(t *testing.T) {
	for _, reason := range []string{"write", "sync", "rename"} {
		t.Run(reason, func(t *testing.T) {
			_, d := fixture(t)
			if reason == "rename" {
				must(t, d.Mkdir(cleanupLog, 0700))
			} else {
				must(t, d.WriteFile(cleanupLog, []byte("previous"), 0600))
			}
			const tmp = "partial.tmp"
			must(t, d.WriteFile(tmp, []byte("recoverable"), 0600))
			f, err := d.OpenFile(tmp, os.O_RDWR, 0600)
			must(t, err)
			var log reportFile = f
			var trimErr error
			if reason == "sync" {
				log = failingSync{f}
			}
			if reason == "write" {
				trimErr = io.ErrShortWrite
			}
			err = finishReport(d, tmp, log, 1, trimErr)
			if err == nil || !strings.Contains(err.Error(), tmp) {
				t.Fatal(err)
			}
			data, err := d.ReadFile(tmp)
			must(t, err)
			if string(data) != "recoverable" {
				t.Fatal(string(data))
			}
			if reason != "rename" {
				data, err = d.ReadFile(cleanupLog)
				must(t, err)
				if string(data) != "previous" {
					t.Fatal("overwrote last report")
				}
			}
		})
	}
}
