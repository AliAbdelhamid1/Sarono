package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTempHoursOptions(t *testing.T) {
	for _, flags := range [][]string{
		{"--temp-hours", "24"},
		{"--auto=rust", "--temp-hours", "24"},
		{"--auto=temp", "--temp-hours", "0"},
		{"--auto=temp", "--temp-hours", "23"},
		{"--auto=temp", "--temp-hours", "-24"},
		{"--auto=temp", "--days", "3", "--temp-hours", "73"},
	} {
		if _, _, _, err := options("check", flags); err == nil {
			t.Fatal("accepted", flags)
		}
	}
	if _, _, _, err := options("rust", []string{"--temp-hours", "24"}); err == nil {
		t.Fatal("rust accepted --temp-hours")
	}
	p, _, _, err := options("enable", []string{"--auto=rust,temp", "--days", "3", "--deep", "--min-free", "25", "--temp-hours", "24"})
	must(t, err)
	if p.Days != 3 || p.TempHours != 24 || p.retention() != "keep 3 days · temporary caches 24 hours" {
		t.Fatal(p)
	}
	if !bytes.Contains(agentXML("sarono", p), []byte("<string>--temp-hours</string>\n<string>24</string>")) {
		t.Fatal(string(agentXML("sarono", p)))
	}
	cutoff := now.Add(-3 * 24 * time.Hour)
	if got := p.tempCutoff(cutoff); !got.Equal(now.Add(-24 * time.Hour)) {
		t.Fatal(got)
	}
	// Existing configurations keep one retention period and the same agent.
	plain, _, _, err := options("enable", []string{"--auto=rust,temp", "--days", "3", "--deep"})
	must(t, err)
	data, err := json.Marshal(plain)
	must(t, err)
	if plain.TempHours != 0 || !plain.tempCutoff(cutoff).Equal(cutoff) || plain.retention() != "keep 3 days" ||
		bytes.Contains(agentXML("sarono", plain), []byte("temp-hours")) || bytes.Contains(data, []byte("TempHours")) {
		t.Fatal(plain, string(data))
	}
}

func TestTempHoursCleanup(t *testing.T) {
	mockOpenFiles(t)
	h, d := fixture(t)
	tmp, _ := fixture(t)
	const fresh = "fresh/swift-cache/"
	freshModule := fresh + "AppKit-3VK1EFUDFSGIE.swiftmodule"
	put(t, h, cargoFile)
	for _, name := range []string{swiftCache + "modules.timestamp", swiftModule, swiftPCM, tmpRust + ".rustc_info.json", tmpRust + "debug/.cargo-lock", tmpLib, fresh + "modules.timestamp", freshModule} {
		put(t, tmp, name)
	}
	age := func(root *os.Root, name string, hours int) {
		t.Helper()
		at := now.Add(-time.Duration(hours) * time.Hour)
		must(t, root.Chtimes(name, at, at))
	}
	// Idle for 30 hours: past a 24-hour temp policy, inside three days.
	for _, name := range []string{swiftModule, swiftPCM, tmpLib} {
		age(tmp, name, 30)
	}
	age(h, cargoFile, 30)
	age(tmp, freshModule, 12)
	// Modified long ago but read recently still counts as use.
	must(t, tmp.Chtimes(fresh+"modules.timestamp", now.Add(-23*time.Hour), old))

	base := policy{Minimum: 25 * gib, Days: 3, Auto: []string{"temp", "cargo"}}
	short := base
	short.TempHours = 24
	cutoff := now.Add(-3 * 24 * time.Hour)
	reasons := func(r report) map[string]string {
		got := make(map[string]string)
		for _, g := range r.Temp.Groups {
			got[strings.TrimPrefix(g.Dir, tmp.Name()+"/")] = g.Reason
		}
		return got
	}

	r := scanPolicyAt(h, cutoff, base, tmp.Name())
	if len(r.Files) != 0 || r.Temp.Hours != 72 {
		t.Fatalf("three-day policy selected %+v, hours %d", r.Files, r.Temp.Hours)
	}
	for dir, reason := range reasons(r) {
		if !strings.HasPrefix(reason, "recent cache activity · last used ") {
			t.Fatal(dir, reason)
		}
	}

	r = scanPolicyAt(h, cutoff, short, tmp.Name())
	if len(r.Files) != 3 || r.Temp.Hours != 24 {
		t.Fatalf("24-hour policy selected %+v, hours %d", r.Files, r.Temp.Hours)
	}
	for _, c := range r.Files {
		if c.category != "temp" {
			t.Fatal("shorter period leaked into", c.category, c.name)
		}
	}
	got := reasons(r)
	if got["trial/swift-cache"] != "" || got["job/unit"] != "" || !strings.HasPrefix(got["fresh/swift-cache"], "recent cache activity · last used ") {
		t.Fatal(got)
	}
	var out bytes.Buffer
	preview(&out, r, short, 30*gib, false)
	r.Temp.show(&out)
	for _, part := range []string{"keep 3 days · temporary caches 24 hours", "automatic · after 24 hours", "Protected · recent cache activity · last used ", "qualify after 24 hours"} {
		if !strings.Contains(out.String(), part) {
			t.Fatal(part, out.String())
		}
	}

	// Use inside the shorter window after the scan blocks deletion.
	age(tmp, swiftPCM, 23)
	low := func() (int64, error) { return 20 * gib, nil }
	done, err := trim(h, r, short, cutoff, low, batchLimit, io.Discard)
	must(t, err)
	if done.count != 1 || done.skipped != 2 || done.categories[0] != "temp" {
		t.Fatal(done)
	}
	exists(t, tmp, tmpLib, false)
	exists(t, tmp, swiftModule, true)
	exists(t, tmp, swiftPCM, true)
	put(t, tmp, tmpLib)
	age(tmp, tmpLib, 30)
	age(tmp, swiftPCM, 30)

	run := func(p policy, offset time.Duration) state {
		t.Helper()
		must(t, checkWithReview(h, d, p, now.Add(offset), low, nil, io.Discard, nil, tmp.Name()))
		s, err := readState(d)
		must(t, err)
		return s
	}
	s := run(base, 0)
	if s.Eligible != 0 || !s.LastTrim.IsZero() || s.Policy.TempHours != 0 || s.Temp.Hours != 72 {
		t.Fatal(s)
	}
	exists(t, tmp, swiftModule, true)
	// Changing only the temp period forces a fresh scan before the next hour.
	s = run(short, 5*time.Minute)
	if s.LastTrim.IsZero() || s.Policy.TempHours != 24 || s.Temp.Hours != 24 || !s.LastScan.Equal(now.Add(5*time.Minute)) {
		t.Fatal(s)
	}
	for _, name := range []string{swiftModule, swiftPCM, tmpLib} {
		exists(t, tmp, name, false)
	}
	for _, name := range []string{freshModule, fresh + "modules.timestamp", swiftCache + "modules.timestamp", tmpRust + ".rustc_info.json", tmpRust + "debug/.cargo-lock"} {
		exists(t, tmp, name, true)
	}
	exists(t, h, cargoFile, true)
	log, err := d.ReadFile(cleanupLog)
	must(t, err)
	if bytes.Count(log, []byte("\ntemp\t")) != 3 || bytes.Contains(log, []byte("\ncargo\t")) {
		t.Fatal(string(log))
	}
}
