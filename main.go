package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const usage = `Sarono · Disk pressure monitor

  sarono scan      Preview cache sizes and eligible files (default)
  sarono temp      Find temporary build files and executables (read-only)
  sarono rust      Explain Rust cache sizes and protection reasons (read-only)
  sarono large     Rank large folders and files by space used (read-only)
  sarono review    Inspect projects, AI tools, installers, Docker and simulators
  sarono enable    Enable five-minute checks at login on macOS
  sarono status    Show the latest readings and recent alerts
  sarono disable   Stop checks and remove the macOS login agent
  sarono check     Take one scheduled reading, updating local history

Options for scan, enable and check
  --min-free GiB      Low-space threshold (default 25)
  --days N            Keep files used in the last N days (default 7, minimum 3)
                      Also applies to sarono rust.
  --temp-hours N      Use a shorter idle period for the temp category only
                      (24 to 24 × --days hours). Requires --auto temp.
                      Other categories keep --days.
  --auto LIST         Allow permanent cleanup only below the threshold
                      Comma-separated categories. Omit for alerts only.
                      Include rust for idle worktree compiler caches.
                      Include temp for idle temporary Rust and Swift caches.
  --deep              Check temporary builds and include daily manual review
  --files             Show matching paths (scan, rust and temp)
  --notify            Send macOS notifications (check only, implicit for enable)

Automatic cleanup is limited to 5 GiB per 24 hours.
Use sarono review --help for separate, interactive cleanup.
`

func categories() []string {
	names := []string{"rust", "temp"}
	for _, r := range rules {
		names = append(names, r.name)
	}
	return names
}

func options(command string, args []string) (policy, bool, bool, error) {
	var p policy
	var auto string
	minimum := int64(25)
	var files, notify bool
	fs := flag.NewFlagSet("sarono", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if command == "scan" || command == "enable" || command == "check" {
		fs.BoolVar(&p.Deep, "deep", false, "")
		fs.Int64Var(&minimum, "min-free", minimum, "")
		fs.StringVar(&auto, "auto", "", "")
		fs.IntVar(&p.TempHours, "temp-hours", 0, "")
	}
	if command == "scan" || command == "enable" || command == "check" || command == "rust" {
		fs.IntVar(&p.Days, "days", 7, "")
	}
	if command == "scan" || command == "rust" || command == "temp" {
		fs.BoolVar(&files, "files", false, "")
	}
	if command == "check" {
		fs.BoolVar(&notify, "notify", false, "")
	}
	if err := fs.Parse(args); err != nil {
		return p, false, false, err
	}
	if fs.NArg() != 0 {
		return p, false, false, errors.New("unexpected argument, see sarono --help")
	}
	if command == "temp" {
		return p, files, false, nil
	}
	if command == "disable" || command == "status" {
		return p, false, false, nil
	}
	if minimum < 1 || minimum > 1024 || p.Days < 3 || p.Days > 3650 {
		return p, false, false, errors.New("use --min-free 1..1024 GiB and --days 3..3650")
	}
	p.Minimum = minimum * gib
	if auto != "" {
		for _, name := range strings.Split(auto, ",") {
			if !slices.Contains(categories(), name) || p.allows(name) {
				return p, false, false, fmt.Errorf("invalid or repeated category %q, choose from %s", name, strings.Join(categories(), ","))
			}
			p.Auto = append(p.Auto, name)
		}
	}
	var tempHoursSet bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "temp-hours" {
			tempHoursSet = true
		}
	})
	if tempHoursSet {
		if p.TempHours < 24 || p.TempHours > p.Days*24 {
			return p, false, false, errors.New("use --temp-hours 24 up to the --days period")
		}
		if !p.allows("temp") {
			return p, false, false, errors.New("--temp-hours requires --auto with temp")
		}
	}
	return p, files, notify, nil
}

func preview(out io.Writer, r report, p policy, available int64, files bool) {
	fmt.Fprintf(out, "Sarono  ·  %s free  ·  target %s  ·  %s\n", sizeOf(available), sizeOf(p.Minimum), p.mode())
	if available < p.Minimum {
		fmt.Fprintln(out, "Low disk space. Run sarono large to find what uses the most space.")
	}
	showSizes(out, r.Sizes, r.Skipped)
	if p.allows("rust") {
		r.Rust.show(out, p.Days)
	}
	fmt.Fprintf(out, "\nEligible caches · %s\n", p.retention())
	var total, selected int64
	for _, category := range categories() {
		if (category == "rust" || category == "temp") && !p.allows(category) {
			continue
		}
		var count int
		var size int64
		for _, c := range r.Files {
			if c.category != category {
				continue
			}
			count++
			size += allocated(c.info)
			if files {
				fmt.Fprintf(out, "  %s  %q\n", sizeOf(allocated(c.info)), c.displayName())
			}
		}
		total += size
		mode := "report only"
		if p.allows(category) {
			selected += size
			mode = "automatic"
			if category == "temp" && p.TempHours > 0 {
				mode = fmt.Sprintf("automatic · after %d hours", p.TempHours)
			}
		}
		fmt.Fprintf(out, "  %-8s %11s %7d files   %s\n", category, sizeOf(size), count, mode)
	}
	fmt.Fprintf(out, "\n%s eligible in total · %s in approved categories. Preview only.\n", sizeOf(total), sizeOf(selected))
}

func run(args []string) error {
	command := "scan"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	switch command {
	case "help":
		return flag.ErrHelp
	case "scan", "rust", "temp", "large", "review", "status", "enable", "disable", "check":
	default:
		return errors.New("unknown command, see sarono --help")
	}
	var p policy
	var files, notify bool
	var err error
	if command != "review" && command != "large" {
		p, files, notify, err = options(command, args)
	}
	if err != nil {
		return err
	}
	if runtime.GOOS != "darwin" && (command == "enable" || command == "disable" || notify) {
		return errors.New("login agents and notifications require macOS, use check with a user timer on Linux")
	}
	if os.Geteuid() == 0 || os.Getuid() != os.Geteuid() {
		return errors.New("run as a regular user without sudo")
	}
	base, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || base == "/" {
		return errors.New("invalid home directory")
	}
	home, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer home.Close()
	info, err := home.Stat(".")
	if err != nil {
		return err
	}
	if metadata(info).Uid != uint32(os.Geteuid()) {
		return errors.New("home directory belongs to another user")
	}
	now := time.Now()
	free := func() (int64, error) { return diskFree(home) }
	switch command {
	case "temp":
		var r report
		if files {
			r.temp.files = os.Stdout
		}
		r.scanRoots(home, cacheRoots(), time.Time{})
		r.temp.skipped += r.Skipped
		r.temp.measure(tempRoot()).show(os.Stdout)
		return nil
	case "rust":
		var r report
		r.scanRust(home, now.Add(-time.Duration(p.Days)*24*time.Hour))
		fmt.Println("Rust build cache preview · read-only")
		r.Rust.show(os.Stdout, p.Days)
		if files {
			for _, c := range r.Files {
				fmt.Printf("  %s  %q\n", sizeOf(allocated(c.info)), c.displayName())
			}
		}
		return nil
	case "large":
		return large(home, args, os.Stdout)
	case "review":
		return review(home, args)
	case "scan":
		n, err := free()
		if err != nil {
			return err
		}
		r := scanPolicy(home, now.Add(-time.Duration(p.Days)*24*time.Hour), p)
		preview(os.Stdout, r, p, n, files)
		if r.Temp != nil {
			r.Temp.show(os.Stdout)
		}
		if p.Deep {
			measureLarge(home, "", largeMinimum, largeLimit).show(os.Stdout, largeMinimum)
			v := newInventory(home, now, reviewDays)
			v.collect()
			v.show(os.Stdout)
		}
		return nil
	case "disable":
		if err := agent(home, p, false); err != nil {
			return err
		}
		fmt.Println("Monitor disabled. Local history retained.")
		return nil
	}
	const folder = ".sarono"
	if command != "status" {
		if err = home.Mkdir(folder, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	dir, err := openDir(home, folder)
	if command == "status" && errors.Is(err, os.ErrNotExist) {
		fmt.Println("No readings yet.")
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err = dir.Stat(".")
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("~/.sarono must be private (mode 0700)")
	}
	switch command {
	case "enable":
		if _, err = readState(dir); err != nil {
			return err
		}
		if err = agent(home, p, true); err != nil {
			return err
		}
		fmt.Printf("Enabled five-minute checks · %s below %s · %s\n", p.mode(), sizeOf(p.Minimum), p.retention())
	case "status":
		if runtime.GOOS == "darwin" {
			if launchctl("print", fmt.Sprintf("gui/%d/%s", os.Geteuid(), label)) == nil {
				fmt.Println("Login agent enabled")
			} else {
				fmt.Println("Login agent inactive")
			}
		}
		s, err := readState(dir)
		if err != nil {
			return err
		}
		if len(s.Recent) == 0 {
			fmt.Println("No readings yet.")
			return nil
		}
		last := s.Recent[len(s.Recent)-1]
		fmt.Printf("Last check %s · %s free · target %s · %s · %s\n", last.At.Format(time.RFC822), sizeOf(last.Free), sizeOf(s.Policy.Minimum), s.Policy.mode(), s.Policy.retention())
		fmt.Printf("Last scan %s · %s eligible for automatic cleanup\n", s.LastScan.Format(time.RFC822), sizeOf(s.Eligible))
		if last.Free < s.Policy.Minimum {
			fmt.Printf("Shortfall · %s to reach the target\n", sizeOf(s.Policy.Minimum-last.Free))
		}
		if len(s.Policy.Auto) > 0 {
			fmt.Printf("Automatic cleanup · up to %s per 24 hours", sizeOf(batchLimit))
			if next := s.LastTrim.Add(24 * time.Hour); now.Before(next) {
				fmt.Printf(" · next batch no earlier than %s", next.Local().Format(time.RFC822))
			}
			fmt.Println()
		}
		if s.Policy.allows("rust") {
			if s.Rust != nil {
				s.Rust.show(os.Stdout, s.Policy.Days)
			}
			fmt.Println("Run sarono rust for a fresh, read-only scan.")
		}
		if s.Temp != nil {
			s.Temp.show(os.Stdout)
			if s.OtherCaches > 0 {
				fmt.Printf("Other caches matching age and safety checks · %s · run sarono scan --days %d for details\n", sizeOf(s.OtherCaches), s.Policy.Days)
			}
		}
		if regular(dir, cleanupLog) {
			fmt.Printf("Last automatic cleanup report · ~/.sarono/%s\n", cleanupLog)
		}
		if names, err := entries(dir); err == nil {
			for _, name := range names {
				if strings.HasPrefix(name, "cleanup-") && strings.HasSuffix(name, ".tmp") {
					fmt.Printf("Possibly interrupted cleanup · inspect %q\n", "~/.sarono/"+name)
				}
			}
		}
		if len(s.Recent) > 1 {
			first := s.Recent[0]
			fmt.Printf("Free space over %s: %s → %s\n", last.At.Sub(first.At).Round(time.Second), sizeOf(first.Free), sizeOf(last.Free))
		}
		showSizes(os.Stdout, s.Sizes, s.Skipped)
		if s.Policy.Deep && !s.LastReview.IsZero() {
			fmt.Printf("Daily snapshot from %s · %s\n", s.LastReview.Format(time.RFC822), s.ReviewSummary)
			s.Large.show(os.Stdout, largeMinimum)
		}
		for _, event := range s.Events {
			fmt.Println(event)
		}
	case "check":
		var send func(string) error
		if notify {
			send = desktop
		}
		return check(home, dir, p, now, free, send, os.Stdout)
	}
	return nil
}

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(usage, "Categories on this system: ", strings.Join(categories(), ","), "\n")
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sarono:", err)
		os.Exit(1)
	}
}
