package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	rustRepo    = ".t3/worktrees/demo/linked"
	rustProject = rustRepo + "/scripts/test/pdf-benchmark/liteparse"
	rustDir     = rustProject + "/target/"
	rustLib     = rustDir + "release/deps/libexample-3456789abcdef012.rlib"
	rustBin     = rustDir + "debug/incremental/example-14vvk3iqoplf8/s-hp5h40qqh3-0ncj8fw-2trv83hh8jvfkld60ursop6nf/dep-graph.bin"
)

func rustFixture(t *testing.T) (*os.Root, *os.Root) {
	t.Helper()
	h, d := fixture(t)
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "initial")
	work := filepath.Join(h.Name(), rustRepo)
	git("worktree", "add", "-q", "--detach", work, "HEAD")
	must(t, h.WriteFile(rustRepo+"/.gitignore", []byte("target/\n"), 0600))
	for _, n := range []string{rustProject + "/Cargo.toml", rustProject + "/Cargo.lock", rustProject + "/src/main.rs", rustDir + ".rustc_info.json", rustDir + "release/.cargo-lock", rustDir + "debug/.cargo-lock", rustDir + "debug/.cargo-build-lock", rustDir + "debug/.cargo-artifact-lock", rustLib, rustBin, rustDir + "release/keep", rustDir + "debug/deps/notes.rlib"} {
		put(t, h, n)
	}
	git("-C", work, "add", "-f", "scripts/test/pdf-benchmark/liteparse/Cargo.lock", "scripts/test/pdf-benchmark/liteparse/Cargo.toml")
	must(t, h.WriteFile(rustDir+"CACHEDIR.TAG", []byte("Signature: 8a477f597d28d172789f06886806bc55\n"), 0600))
	must(t, h.Chtimes(rustDir+"CACHEDIR.TAG", old, old))
	ageDirs(t, h)
	// Control process visibility without depending on the CI host's lsof.
	tools := t.TempDir()
	must(t, os.WriteFile(filepath.Join(tools, "lsof"), []byte("#!/bin/sh\n[ \"$BUSY\" = fail ] && exit 1\nprintf 'p123\\000\\nf1\\000n/%s\\000\\n' \"$BUSY\"\n"), 0700))
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BUSY", "other")
	return h, d
}

func TestRustOptInAndBudget(t *testing.T) {
	h, d := rustFixture(t)
	p, _, _, err := options("enable", []string{"--auto=rust", "--deep"})
	must(t, err)
	if !bytes.Contains(agentXML("sarono", p), []byte("--auto=rust")) {
		t.Fatal("lost rust policy")
	}
	p.Deep = false
	cutoff := now.Add(-7 * 24 * time.Hour)
	if len(scanPolicy(h, cutoff, policy{Auto: []string{"cargo"}}).Files) != 0 {
		t.Fatal("cargo included Rust output")
	}
	r := scanPolicy(h, cutoff, p)
	if len(r.Files) != 2 || len(r.Sizes) != 0 {
		t.Fatalf("unexpected Rust preview %+v", r.Files)
	}
	var output bytes.Buffer
	preview(&output, r, p, gib, true)
	if !strings.Contains(output.String(), rustLib) || !strings.Contains(output.String(), rustBin) {
		t.Fatal(output.String())
	}
	high := func() (int64, error) { return 30 * gib, nil }
	low := func() (int64, error) { return gib, nil }
	must(t, check(h, d, p, now, high, nil, io.Discard))
	exists(t, h, rustLib, true)
	exists(t, h, rustBin, true)
	done, err := trim(h, r, p, cutoff, low, allocated(r.Files[0].info))
	must(t, err)
	if done.count != 1 {
		t.Fatal(done)
	}
	must(t, check(h, d, p, now.Add(time.Hour), low, nil, io.Discard))
	exists(t, h, rustLib, false)
	exists(t, h, rustBin, false)
	for _, n := range []string{"release/keep", "debug/deps/notes.rlib", "debug/.cargo-lock", "CACHEDIR.TAG"} {
		exists(t, h, rustDir+n, true)
	}
	exists(t, h, rustProject+"/Cargo.lock", true)
	exists(t, h, rustProject+"/src/main.rs", true)
}

func TestRustRevalidation(t *testing.T) {
	h, _ := rustFixture(t)
	cutoff := now.Add(-7 * 24 * time.Hour)
	p := policy{Minimum: 15 * gib, Days: 7, Auto: []string{"rust"}}
	r := scanPolicy(h, cutoff, p)
	if len(r.Files) != 2 {
		t.Fatal(r.Files)
	}
	verifyBlocked := func() {
		t.Helper()
		done, err := trim(h, r, p, cutoff, func() (int64, error) { return gib, nil }, batchLimit)
		must(t, err)
		if done.count != 0 || done.skipped != 2 {
			t.Fatal(done)
		}
		exists(t, h, rustBin, true)
		exists(t, h, rustLib, true)
	}
	for _, name := range []string{".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock"} {
		f, err := h.Open(rustDir + "debug/" + name)
		must(t, err)
		must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
		verifyBlocked()
		must(t, f.Close())
	}
	t.Setenv("BUSY", strings.TrimPrefix(h.Name(), "/")+"/"+rustRepo+"/src")
	verifyBlocked()
	t.Setenv("BUSY", "fail")
	verifyBlocked()
	t.Setenv("BUSY", "other")
	for _, name := range []string{rustLib, rustProject + "/src/main.rs", rustDir + "release/keep"} {
		must(t, h.Chtimes(name, now, now))
		verifyBlocked()
		must(t, h.Chtimes(name, old, old))
	}
	put(t, h, rustDir+"release/new")
	verifyBlocked()
}

func TestRustRejectsUntrustedOutput(t *testing.T) {
	h, _ := rustFixture(t)
	cutoff := now.Add(-7 * 24 * time.Hour)
	p := policy{Auto: []string{"rust"}}
	verify := func(n int) {
		t.Helper()
		if r := scanPolicy(h, cutoff, p); len(r.Files) != n {
			t.Fatalf("expected %d candidates: %+v", n, r.Files)
		}
	}
	must(t, h.Link(rustLib, "outside"))
	verify(1)
	must(t, h.Symlink("outside", rustDir+"debug/alias"))
	verify(0)
	must(t, h.Remove(rustDir+"debug/alias"))
	must(t, h.Rename(rustDir+"CACHEDIR.TAG", "backup"))
	verify(0)
	must(t, h.Rename("backup", rustDir+"CACHEDIR.TAG"))
	verify(1)
	cmd := exec.Command("git", "-C", filepath.Join(h.Name(), rustProject), "add", "-f", "target/release/keep")
	must(t, cmd.Run())
	verify(0)
	t.Setenv("PATH", t.TempDir())
	if r := scanPolicy(h, cutoff, p); r.Skipped == 0 || len(r.Files) != 0 {
		t.Fatal("missing prerequisite not reported")
	}
}
