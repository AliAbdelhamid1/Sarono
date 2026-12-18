package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"time"
)

func TestTempBuildsAndBinaries(t *testing.T) {
	h, _ := fixture(t)
	tmp, _ := fixture(t)
	const next = ".cache/demo-verify/train/.next/cache/"
	put(t, h, next+"webpack/client-production/0.pack")
	put(t, h, next+"eslint/.cache_abc")
	put(t, h, next+".tsbuildinfo")
	put(t, h, next+"backup.pack")
	const lib = "debug/deps/libdemo-0123456789abcdef.rlib"
	for _, name := range []string{"bench/unit/.rustc_info.json", "bench/unit/" + lib, "bench/" + lib, "bench/unit/results.csv", "bench/swift-cache/Sub/test.pcm", "bench/other.pcm", "bench/.git/ModuleCache/ignored.pcm", "bench/swift-cache/main.swift", "bench/swift-cache/linked.pcm"} {
		put(t, tmp, name)
	}
	must(t, tmp.Link("bench/swift-cache/linked.pcm", "bench/copy"))
	must(t, tmp.Symlink("swift-cache", "bench/ModuleCache"))
	mach := make([]byte, 32)
	binary.LittleEndian.PutUint32(mach, 0xfeedfacf)
	binary.LittleEndian.PutUint32(mach[12:], 2)
	must(t, tmp.WriteFile("bench/round", mach, 0700))
	must(t, tmp.Symlink("round", "bench/alias"))
	must(t, tmp.WriteFile("bench/short", mach[:4], 0700))
	must(t, tmp.WriteFile("bench/script", []byte("#!/bin/sh\nexit 1\n"), 0700))
	for name, data := range map[string][]byte{"round.gz": mach, "results.gz": bytes.Repeat([]byte("text"), 8)} {
		var b bytes.Buffer
		g := gzip.NewWriter(&b)
		_, err := g.Write(data)
		must(t, err)
		must(t, g.Close())
		must(t, tmp.WriteFile("bench/"+name, b.Bytes(), 0600))
	}
	r := scan(h, now.Add(-7*24*time.Hour))
	var list bytes.Buffer
	r.temp.files = &list
	report := r.temp.measure(tmp.Name())
	want := map[string]int{"Next.js cache": 3, "Rust cache": 1, "Swift cache": 1, "Executables": 1, "Gzip executables": 1}
	if len(r.Files) != 0 || len(report.Groups) != len(want) || report.Skipped != 0 {
		t.Fatal(r.Files, report)
	}
	var total int64
	for _, g := range report.Groups {
		if want[g.Kind] != g.Count || g.Bytes <= 0 {
			t.Fatal(g)
		}
		delete(want, g.Kind)
		total += g.Bytes
	}
	if report.Total != total || !strings.Contains(list.String(), "/bench/round.gz") || strings.Contains(list.String(), "results") {
		t.Fatal(report, list.String())
	}
	if _, files, _, err := options("temp", []string{"--files"}); err != nil || !files {
		t.Fatal(files, err)
	}
	if _, _, _, err := options("temp", []string{"--auto=temp"}); err == nil {
		t.Fatal("unexpected auto cleanup category")
	}
}

func TestTempMonitorReadOnly(t *testing.T) {
	h, d := fixture(t)
	tmp, _ := fixture(t)
	const swift = "private/ModuleCache.noindex/one.swiftmodule"
	put(t, tmp, swift)
	put(t, h, cargoFile)
	p := policy{Minimum: 15 * gib, Days: 7, Deep: true, Auto: []string{"rust"}}
	run := func(after time.Duration) state {
		t.Helper()
		err := checkWithReview(h, d, p, now.Add(after), func() (int64, error) { return 3 * gib, nil }, func(msg string) error {
			if strings.Contains(msg, "private/") {
				t.Fatal(msg)
			}
			return nil
		}, io.Discard, nil, tmp.Name())
		must(t, err)
		s, err := readState(d)
		must(t, err)
		if !s.LastTrim.IsZero() || s.Eligible != 0 || s.OtherCaches == 0 {
			t.Fatal(s)
		}
		return s
	}
	s := run(0)
	if s.Temp == nil || s.Temp.Total == 0 {
		t.Fatal(s.Temp)
	}
	put(t, tmp, "private/ModuleCache.noindex/two.pcm")
	if run(5*time.Minute).Temp.Total != s.Temp.Total || run(time.Hour).Temp.Total <= s.Temp.Total {
		t.Fatal("unexpected scan cadence")
	}
	p.Deep = false
	if run(2*time.Hour).Temp != nil {
		t.Fatal("disabled report retained")
	}
	exists(t, tmp, swift, true)
	exists(t, h, cargoFile, true)
}

func TestTempGrowth(t *testing.T) {
	var prev *tempReport
	for _, tc := range []struct {
		mib   int64
		alert bool
	}{{100, false}, {450, false}, {512, true}, {512, false}, {600, false}, {20, false}, {532, true}} {
		r := tempReport{Total: tc.mib << 20, Groups: make([]tempGroup, largeLimit+2)}
		for i := range r.Groups {
			r.Groups[i].Count = 1
		}
		if r.update(prev) != tc.alert || r.Omitted != 2 || len(r.Groups) != largeLimit {
			t.Fatal(tc, r)
		}
		prev = &r
	}
}
