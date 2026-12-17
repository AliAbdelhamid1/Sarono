package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

const reviewDays = 30

type finding struct {
	kind, name, detail string
	bytes              int64
	fingerprint        string
	action             string // Empty for information-only findings.
}

type inventory struct {
	home         *os.Root
	cutoff       time.Time
	days         int
	projects     string
	items        []finding
	notes        []string
	tool         toolRunner
	inspectTools func(*inventory)
	background   bool
}

func (v *inventory) note(format string, args ...any) {
	v.notes = append(v.notes, fmt.Sprintf(format, args...))
}

func (v *inventory) collect() {
	v.items = nil
	v.notes = nil
	v.localProjects()
	v.appFiles()
	if v.inspectTools != nil {
		v.inspectTools(v)
	}
	sort.Slice(v.items, func(i, j int) bool {
		a, b := v.items[i], v.items[j]
		if (a.action == "") != (b.action == "") {
			return a.action != ""
		}
		if a.bytes != b.bytes {
			return a.bytes > b.bytes
		}
		return a.name < b.name
	})
}

func (v *inventory) show(out io.Writer) {
	fmt.Fprintf(out, "\nSarono review · %d days · manual cleanup only\n", v.days)
	for i, f := range v.items {
		id := "  -"
		if f.action != "" {
			id = fmt.Sprintf("%3d", i+1)
		}
		size := sizeOf(f.bytes)
		if f.bytes < 0 {
			size = "varies"
		}
		fmt.Fprintf(out, "%s  %-10s %10s  %q  %s\n", id, f.kind, size, f.name, f.detail)
	}
	for _, note := range v.notes {
		fmt.Fprintln(out, "  •", note)
	}
	summary, _ := v.summary()
	fmt.Fprintln(out, summary)
}

// Selecting a row never accepts a path, daemon argument, or device ID from stdin.
func (v *inventory) choose(in io.Reader, out io.Writer) error {
	reader := bufio.NewScanner(in)
	fmt.Fprint(out, "Choose one numbered item or press Return to cancel: ")
	if !reader.Scan() || reader.Text() == "" {
		return reader.Err()
	}
	id, err := strconv.Atoi(reader.Text())
	if err != nil || id < 1 || id > len(v.items) || v.items[id-1].action == "" {
		return errors.New("invalid selection")
	}
	picked := v.items[id-1]
	fmt.Fprintf(out, "Permanently remove %q? %s\nType DELETE to confirm: ", picked.name, picked.detail)
	if !reader.Scan() || reader.Text() != "DELETE" {
		fmt.Fprintln(out, "Cancelled.")
		return reader.Err()
	}
	// Repeat discovery, including active-version and project checks.
	v.collect()
	for _, f := range v.items {
		if f != picked {
			continue
		}
		if f.action == "file" {
			if err := v.erase(f); err != nil {
				return fmt.Errorf("cleanup interrupted, some files may remain: %w", err)
			}
			fmt.Fprintf(out, "Removed %q.\n", f.name)
			return nil
		}
		return v.cleanExternal(f, out)
	}
	return errors.New("item changed or is no longer eligible, run review again")
}

func review(home *os.Root, args []string) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	clean := fs.Bool("clean", false, "select one item and confirm permanent cleanup")
	days := fs.Int("days", reviewDays, "minimum age in days (at least 7)")
	projects := fs.String("projects", "", "additional project directory relative to home")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *days < 7 || *days > 3650 {
		return errors.New("use sarono review [--days 7..3650] [--projects DIR] [--clean]")
	}
	if *projects != "" {
		if path.Clean(*projects) != *projects || strings.HasPrefix(*projects, "/") {
			return errors.New("use a directory relative to home")
		}
		dir, err := openDir(home, *projects)
		if err != nil {
			return err
		}
		dir.Close()
	}
	v := newInventory(home, time.Now(), *days)
	v.projects = *projects
	v.collect()
	v.show(os.Stdout)
	if *clean {
		for _, item := range v.items {
			if item.action != "" {
				return v.choose(os.Stdin, os.Stdout)
			}
		}
		fmt.Println("Nothing selectable.")
		return nil
	}
	fmt.Println("Preview only. Use sarono review --clean for interactive cleanup.")
	return nil
}

func newInventory(home *os.Root, now time.Time, days int) inventory {
	return inventory{home: home, days: days, cutoff: now.Add(-time.Duration(days) * 24 * time.Hour), tool: runTool, inspectTools: (*inventory).external}
}

func (v *inventory) summary() (string, bool) {
	var count int
	var total int64
	for _, f := range v.items {
		if f.action != "" {
			count++
			total += max(f.bytes, 0)
		}
	}
	return fmt.Sprintf("sarono review · %d selectable · %s known size excluding Docker", count, sizeOf(total)), count > 0
}
