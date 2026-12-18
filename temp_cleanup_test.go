package main

import (
	"bytes"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	swiftCache  = "trial/swift-cache/"
	swiftModule = swiftCache + "AppKit-3VK1EFUDFSGIE.swiftmodule"
	swiftPCM    = swiftCache + "KD5RNVIEWGJ1/os_object-271RENYPWRDAU.pcm"
	tmpRust     = "job/unit/"
	tmpLib      = tmpRust + "debug/deps/libexample-3456789abcdef012.rlib"
)

func TestTempCleanupPolicy(t *testing.T) {
	mockOpenFiles(t)
	h, d := fixture(t)
	tmp, _ := fixture(t)
	p, _, _, err := options("enable", []string{"--auto=rust,temp", "--deep"})
	must(t, err)
	if p.Minimum != 25*gib || batchLimit != 5*gib || p.Days != 7 || !bytes.Contains(agentXML("sarono", p), []byte("--auto=rust,temp")) {
		t.Fatal(p, batchLimit)
	}
	keep := []string{swiftCache + "modules.timestamp", swiftCache + "keep.swiftmodule", swiftCache + "source.swift", swiftCache + "Exec-123456789.swiftmodule", swiftCache + "Hard-123456789.swiftmodule", tmpRust + ".rustc_info.json", tmpRust + "debug/.cargo-lock", tmpRust + "debug/deps/notes.rlib", "trial/.next/cache/webpack/client/0.pack", "trial/data.gz", "trial/benchmark"}
	for _, name := range append(keep, swiftModule, swiftPCM, tmpLib) {
		put(t, tmp, name)
	}
	must(t, tmp.Chmod(swiftCache+"Exec-123456789.swiftmodule", 0700))
	must(t, tmp.Link(swiftCache+"Hard-123456789.swiftmodule", "outside"))
	must(t, tmp.Symlink("source.swift", swiftCache+"Alias-123456789.swiftmodule"))
	put(t, h, swiftModule)
	run := func(offset time.Duration, free int64) state {
		t.Helper()
		must(t, checkWithReview(h, d, p, now.Add(offset), func() (int64, error) { return free, nil }, nil, io.Discard, nil, tmp.Name()))
		s, err := readState(d)
		must(t, err)
		return s
	}
	s := run(0, 25*gib)
	if s.Temp == nil || s.Eligible == 0 || !s.LastTrim.IsZero() {
		t.Fatal(s)
	}
	exists(t, tmp, swiftModule, true)
	s = run(5*time.Minute, 24*gib)
	if s.Eligible != 0 || s.LastTrim.IsZero() {
		t.Fatal(s)
	}
	log, err := d.ReadFile(cleanupLog)
	must(t, err)
	if bytes.Count(log, []byte("\ntemp\t")) != 3 || bytes.Contains(log, []byte("~//")) {
		t.Fatal(string(log))
	}
	for _, name := range []string{swiftModule, swiftPCM, tmpLib} {
		exists(t, tmp, name, false)
		if !bytes.Contains(log, []byte(tmp.Name()+"/"+name)) {
			t.Fatal(string(log))
		}
	}
	for _, name := range keep {
		exists(t, tmp, name, true)
	}
	exists(t, h, swiftModule, true)
	exists(t, tmp, swiftCache+"Alias-123456789.swiftmodule", true)
	put(t, tmp, swiftModule)
	run(2*time.Hour, 20*gib)
	exists(t, tmp, swiftModule, true)
	run(25*time.Hour, 20*gib)
	exists(t, tmp, swiftModule, false)
}

func TestTempBlockersAndRevalidation(t *testing.T) {
	mockOpenFiles(t)
	h, _ := fixture(t)
	tmp, _ := fixture(t)
	p := policy{Minimum: 25 * gib, Auto: []string{"temp"}}
	cutoff := now.Add(-7 * 24 * time.Hour)
	scan := func(n int) report {
		t.Helper()
		r := scanPolicyAt(h, cutoff, p, tmp.Name())
		if len(r.Files) != n {
			t.Fatalf("expected %d eligible, got %+v, report %+v", n, r.Files, r.Temp)
		}
		return r
	}
	put(t, tmp, swiftModule)
	scan(0)
	put(t, tmp, swiftCache+"modules.timestamp")
	put(t, tmp, "trial/.git")
	scan(0)
	must(t, tmp.Remove("trial/.git"))
	put(t, tmp, swiftCache+"other")
	must(t, tmp.Chtimes(swiftCache+"other", now, old))
	scan(0)
	must(t, tmp.Chtimes(swiftCache+"other", old, old))
	t.Setenv("BUSY", strings.TrimPrefix(tmp.Name(), "/")+"/trial/build")
	scan(0)
	t.Setenv("BUSY", "fail")
	scan(0)
	t.Setenv("BUSY", "other")
	blocked := func(r report) {
		t.Helper()
		done, err := trim(h, r, p, cutoff, func() (int64, error) { return gib, nil }, batchLimit, io.Discard)
		must(t, err)
		if done.count != 0 || done.skipped != 1 || done.invalidated == 0 {
			t.Fatal(done)
		}
	}
	r := scan(1)
	put(t, tmp, swiftCache+"changed")
	blocked(r)
	r = scan(1)
	must(t, tmp.Rename("trial", "moved"))
	must(t, tmp.Symlink("moved", "trial"))
	blocked(r)
	exists(t, tmp, "moved/swift-cache/AppKit-3VK1EFUDFSGIE.swiftmodule", true)
	tmp, _ = fixture(t)
	put(t, tmp, tmpLib)
	put(t, tmp, tmpRust+".rustc_info.json")
	scan(0)
	put(t, tmp, tmpRust+"debug/.cargo-lock")
	r = scan(1)
	lock, err := tmp.Open(tmpRust + "debug/.cargo-lock")
	must(t, err)
	defer lock.Close()
	must(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	scan(0)
	blocked(r)
	exists(t, tmp, tmpLib, true)
}

func TestTempSharedBudget(t *testing.T) {
	mockOpenFiles(t)
	h, _ := fixture(t)
	tmp, _ := fixture(t)
	put(t, h, cargoFile)
	put(t, tmp, swiftCache+"modules.timestamp")
	put(t, tmp, swiftModule)
	p := policy{Minimum: 25 * gib, Auto: []string{"temp", "cargo"}}
	cutoff := now.Add(-7 * 24 * time.Hour)
	r := scanPolicyAt(h, cutoff, p, tmp.Name())
	if len(r.Files) != 2 {
		t.Fatal(r.Files)
	}
	budget := allocated(r.Files[0].info)
	done, err := trim(h, r, p, cutoff, func() (int64, error) { return 24 * gib, nil }, budget, io.Discard)
	must(t, err)
	if done.count != 1 || done.bytes != budget {
		t.Fatal(done)
	}
}
