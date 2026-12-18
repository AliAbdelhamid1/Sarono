package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	gib        = 1 << 30
	batchLimit = 5 * gib
)

type policy struct {
	Minimum int64
	Days    int
	Auto    []string
	Deep    bool
	// Optional shorter retention for the temp category only. Zero uses Days.
	TempHours int `json:",omitempty"`
}

func (p policy) tempCutoff(cutoff time.Time) time.Time {
	if p.TempHours > 0 && p.TempHours < p.Days*24 {
		return cutoff.Add(time.Duration(p.Days*24-p.TempHours) * time.Hour)
	}
	return cutoff
}

func (p policy) retention() string {
	if p.TempHours > 0 {
		return fmt.Sprintf("keep %d days · temporary caches %d hours", p.Days, p.TempHours)
	}
	return fmt.Sprintf("keep %d days", p.Days)
}

func (p policy) allows(category string) bool {
	return slices.Contains(p.Auto, category)
}

func (p policy) mode() string {
	if len(p.Auto) == 0 {
		return "alerts only"
	}
	return "auto-trim " + strings.Join(p.Auto, ",")
}

type sample struct {
	At   time.Time
	Free int64
}

type state struct {
	Policy                        policy
	Recent                        []sample
	LastScan, LastAlert, LastTrim time.Time
	Sizes                         map[string]int64
	Skipped                       int
	Eligible                      int64
	WasLow                        bool
	Events                        []string
	LastReview                    time.Time
	ReviewSummary                 string
	Large                         largeReport
	Rust                          *rustSummary
	Temp                          *tempReport
	OtherCaches                   int64
}

func (s *state) record(now time.Time, message string) {
	s.Events = append(s.Events, now.Format("2006-01-02 15:04")+"  "+message)
	if len(s.Events) > 20 {
		s.Events = s.Events[len(s.Events)-20:]
	}
}

func readState(dir *os.Root) (state, error) {
	var s state
	info, err := dir.Lstat("state.json")
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return s, errors.New("invalid monitor state")
	}
	data, err := dir.ReadFile("state.json")
	if err != nil {
		return s, err
	}
	if err = json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if len(s.Recent) == 0 || s.LastScan.IsZero() || s.Sizes == nil {
		return s, errors.New("incomplete monitor state")
	}
	return s, nil
}

func saveState(dir *os.Root, s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("state-%d.tmp", os.Getpid())
	file, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return dir.Rename(tmp, "state.json")
}

func diskFree(home *os.Root) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(home.Name(), &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// Compare with the high-water mark in the preceding hour. A rapid drop
// warrants an alert even if there is still plenty of space.
func (s *state) sample(now time.Time, free int64) (low, rapid, deep bool) {
	peak := free
	kept := s.Recent[:0]
	for _, v := range s.Recent {
		if age := now.Sub(v.At); age >= 0 && age <= time.Hour {
			peak = max(peak, v.Free)
			kept = append(kept, v)
		}
	}
	low = free < s.Policy.Minimum
	rapid = peak-free >= 2*gib
	crossed := len(kept) == 0 || kept[len(kept)-1].Free >= s.Policy.Minimum
	deep = s.LastScan.IsZero() || now.Sub(s.LastScan) >= time.Hour || (low && crossed) ||
		(rapid && now.Sub(s.LastScan) >= 15*time.Minute)
	s.Recent = append(kept, sample{now, free})
	return
}

func growth(previous, current map[string]int64) (string, int64) {
	var name string
	var delta int64
	if previous != nil {
		for k, n := range current {
			if d := n - previous[k]; d > delta {
				name, delta = k, d
			}
		}
	}
	return name, delta
}

const cleanupLog = "last-cleanup.log"

type result struct {
	categories              []string
	count, skipped, blocked int
	invalidated             int64
	bytes                   int64
}

func trim(home *os.Root, r report, p policy, cutoff time.Time, free func() (int64, error), budget int64, log io.Writer) (result, error) {
	var done result
	var headroom int64
	// scanPolicy keeps each target contiguous, so a build can resume
	// as soon as we move on to the next target.
	var group string
	var locks cargoLocks
	var scratch *os.Root
	release := func() {
		locks.close()
		locks = nil
		if scratch != nil {
			scratch.Close()
			scratch = nil
		}
		group = ""
	}
	defer release()
	for _, c := range r.Files {
		if group != "" && group != c.group {
			release()
		}
		size := allocated(c.info)
		if !p.allows(c.category) || size > budget-done.bytes {
			continue
		}
		// Recheck actual free space at least every 64 MiB and near the target.
		if headroom <= 0 {
			available, err := free()
			if err != nil {
				return done, err
			}
			if available >= p.Minimum {
				break
			}
			headroom = min(64<<20, p.Minimum-available)
		}
		if c.category == "rust" {
			if group != c.group {
				group = c.group
				target := r.rust[group]
				locks = target.guard(home, cutoff)
				if len(locks) == 0 {
					done.blocked++
					if target.row != nil {
						done.invalidated += target.row.Matched
					}
				}
			}
			if len(locks) == 0 {
				done.skipped++
				continue
			}
		}
		root := home
		item := c
		limit := cutoff
		if c.category == "temp" {
			plan := r.tempPlans[c.group]
			// The plan keeps the cutoff it was scanned with, which may be
			// shorter than the main retention period.
			limit = plan.cutoff
			if group != c.group {
				group = c.group
				scratch, locks = plan.guard(home)
			}
			if scratch == nil {
				done.skipped++
				done.invalidated += size
				continue
			}
			root = scratch
			item.name = strings.TrimPrefix(c.name, plan.root+"/")
			plan.row.Eligible -= size
		}
		if err := remove(root, item, limit); err != nil {
			done.skipped++
			done.invalidated += size
			if c.category == "rust" {
				r.rust[c.group].row.Eligible -= size
			}
			continue
		}
		if c.category == "rust" {
			row := r.rust[c.group].row
			row.Eligible -= size
			row.removed += size
			row.removedCount++
			row.Bytes -= size
			row.Matched -= size
		}
		if c.category == "temp" {
			row := r.tempPlans[c.group].row
			row.Count--
			row.Bytes -= size
			r.Temp.Total -= size
		}
		// Rust targets are excluded from the folder growth baseline.
		if _, tracked := r.Sizes[c.group]; tracked {
			r.Sizes[c.group] -= size
		}
		if !slices.Contains(done.categories, c.category) {
			done.categories = append(done.categories, c.category)
		}
		done.count++
		done.bytes += size
		headroom -= size
		if _, err := fmt.Fprintf(log, "%s\t%d\t%q\n", c.category, size, c.displayName()); err != nil {
			return done, fmt.Errorf("could not log removed file %q (%d bytes): %w", c.name, size, err)
		}
	}
	return done, nil
}

// Keep file paths out of notifications and the frequently rewritten state.
// Only replace the previous report if this batch actually deleted files.
func trimAndReport(home, dir *os.Root, r report, p policy, now, cutoff time.Time, free func() (int64, error)) (result, error) {
	tmp := fmt.Sprintf("cleanup-%d-%d.tmp", now.UnixNano(), os.Getpid())
	log, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return result{}, err
	}
	if _, err = fmt.Fprintf(log, "Automatic cleanup at %s\nCategory\tAllocated bytes\tRemoved file\n", now.Format(time.RFC3339)); err != nil {
		return result{}, errors.Join(err, log.Close(), dir.Remove(tmp))
	}
	done, trimErr := trim(home, r, p, cutoff, free, batchLimit, log)
	return done, finishReport(dir, tmp, log, done.count, trimErr)
}

type reportFile interface {
	Sync() error
	Close() error
}

// A failed write, sync or rename must not destroy either the previous
// complete report or the recoverable rows from this attempt.
func finishReport(dir *os.Root, tmp string, log reportFile, count int, trimErr error) error {
	err := errors.Join(trimErr, log.Sync(), log.Close())
	if count == 0 {
		return errors.Join(err, dir.Remove(tmp))
	}
	if err == nil {
		err = dir.Rename(tmp, cleanupLog)
	}
	if err != nil {
		return fmt.Errorf("incomplete cleanup report retained at ~/.sarono/%s: %w", tmp, err)
	}
	return nil
}

func check(home, dir *os.Root, p policy, now time.Time, free func() (int64, error), notify func(string) error, out io.Writer) error {
	return checkWithReview(home, dir, p, now, free, notify, out, (*inventory).external, tempRoot())
}

func checkWithReview(home, dir *os.Root, p policy, now time.Time, free func() (int64, error), notify func(string) error, out io.Writer, inspect func(*inventory), tempDir string) error {
	lock, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("monitor lock: %w", err)
	}
	s, err := readState(dir)
	if err != nil {
		return err
	}
	available, err := free()
	if err != nil {
		return err
	}
	changed := s.Policy.Days != p.Days || s.Policy.TempHours != p.TempHours || s.Policy.Minimum != p.Minimum || !slices.Equal(s.Policy.Auto, p.Auto)
	s.Policy = p
	critical := available < 2*gib
	enteredCritical := critical && (len(s.Recent) == 0 || s.Recent[len(s.Recent)-1].Free >= 2*gib)
	low, rapid, deep := s.sample(now, available)
	deep = deep || changed || enteredCritical || (p.allows("rust") && s.Rust == nil) || ((p.Deep || p.allows("temp")) && s.Temp == nil)
	var tempAlert bool
	if !p.Deep && !p.allows("temp") {
		s.Temp = nil
	}
	enteredLow := low && !s.WasLow
	var done result
	var grew int64
	var name string
	if deep {
		cutoff := now.Add(-time.Duration(p.Days) * 24 * time.Hour)
		r := scanPolicyAt(home, cutoff, p, tempDir)
		name, grew = growth(s.Sizes, r.Sizes)
		if p.allows("rust") {
			if delta := r.Rust.growth(s.Rust); delta > grew {
				name, grew = "Rust build target", delta
			}
			s.Rust = &r.Rust
		} else {
			s.Rust = nil
		}
		s.LastScan, s.Sizes, s.Skipped = now, r.Sizes, r.Skipped
		s.Eligible, s.OtherCaches = 0, 0
		for _, c := range r.Files {
			if p.allows(c.category) {
				s.Eligible += allocated(c.info)
			} else {
				s.OtherCaches += allocated(c.info)
			}
		}
		if low && s.Eligible > 0 && now.Sub(s.LastTrim) >= 24*time.Hour {
			// Reserve today's batch before deleting anything, even if interrupted.
			previousTrim := s.LastTrim
			s.LastTrim = now
			s.record(now, "Starting cleanup for "+strings.Join(p.Auto, ","))
			if err = saveState(dir, s); err != nil {
				return err
			}
			done, err = trimAndReport(home, dir, r, p, now, cutoff, free)
			s.Eligible -= done.bytes + done.invalidated
			for _, row := range r.Rust.Targets {
				if row.removedCount > 0 {
					s.record(now, fmt.Sprintf("Rust cleanup · %d files (%s) from %q", row.removedCount, sizeOf(row.removed), "~/"+row.Path))
				}
			}
			if done.count == 0 {
				// We know nothing was removed. An unexpected exit leaves the
				// on-disk reservation intact until the next day.
				s.LastTrim = previousTrim
				s.record(now, "No files removed. Daily allowance unchanged.")
			}
			if err == nil {
				available, err = free()
			}
			if err != nil {
				s.record(now, fmt.Sprintf("Cleanup interrupted after %d files: %v", done.count, err))
				saveErr := saveState(dir, s)
				var notifyErr error
				if notify != nil {
					notifyErr = notify(fmt.Sprintf("Cleanup interrupted · %d files removed (%s) · see sarono status", done.count, sizeOf(done.bytes)))
				}
				return errors.Join(err, saveErr, notifyErr)
			}
			if done.count > 0 {
				s.record(now, fmt.Sprintf("Free space before and after cleanup · %s → %s", sizeOf(s.Recent[len(s.Recent)-1].Free), sizeOf(available)))
			}
			s.Recent[len(s.Recent)-1].Free = available
		}
		if r.Temp != nil {
			tempAlert = r.Temp.update(s.Temp)
			s.Temp = r.Temp
		}
	}
	reviewAlert, largeAlert := false, false
	if p.Deep && now.Sub(s.LastReview) >= 24*time.Hour {
		report := measureLarge(home, "", largeMinimum, largeLimit)
		largeAlert = report.changed(s.Large)
		s.Large = report
		report.show(out, largeMinimum)
		v := newInventory(home, now, reviewDays)
		v.inspectTools = inspect
		v.background = notify != nil
		v.collect()
		s.LastReview = now
		previous := s.ReviewSummary
		s.ReviewSummary, reviewAlert = v.summary()
		reviewAlert = reviewAlert && s.ReviewSummary != previous
		if !reviewAlert {
			fmt.Fprintln(out, s.ReviewSummary)
		}
	}
	s.WasLow = available < p.Minimum
	message := sizeOf(available) + " free"
	if available < 2*gib {
		message = "Critical disk space · " + message
	}
	if low {
		if s.WasLow {
			message += " · below " + sizeOf(p.Minimum)
			if len(p.Auto) == 0 {
				message += " · alerts only"
			} else if s.Eligible == 0 && done.count == 0 {
				message += " · no approved files eligible"
				if s.Temp != nil && s.Temp.Total >= 100<<20 {
					if !tempAlert {
						message += " · inspect with sarono temp"
					}
				} else if s.Rust != nil {
					message += " · run sarono rust to see why"
				} else {
					message += " · inspect with sarono large"
				}
			} else if done.count == 0 && now.Sub(s.LastTrim) < 24*time.Hour {
				message += " · daily limit in effect until " + s.LastTrim.Add(24*time.Hour).Local().Format("02 Jan 15:04 MST")
			}
		} else {
			message += " · target restored"
		}
	}
	if rapid && !low {
		message += " · down 2 GiB or more in an hour"
	}
	if grew >= 100<<20 {
		message += fmt.Sprintf(" · %q grew %s", name, sizeOf(grew))
	}
	if done.count > 0 {
		message = fmt.Sprintf("%s files removed: %d (%s) · %s", strings.Join(done.categories, ", "), done.count, sizeOf(done.bytes), message)
	}
	if done.blocked > 0 {
		message += fmt.Sprintf(" · %d Rust targets protected during recheck", done.blocked)
	} else if done.skipped > 0 {
		message += fmt.Sprintf(" · skipped: %d", done.skipped)
	}
	if tempAlert {
		message += fmt.Sprintf(" · %s in temporary builds and caches · run sarono temp", sizeOf(s.Temp.Total))
	}
	if largeAlert {
		message += fmt.Sprintf(" · new or growing large items · %d folders, %d files listed in sarono status", len(s.Large.Folders)+len(s.Large.Nested), len(s.Large.Files))
	}
	if reviewAlert {
		message += " · " + s.ReviewSummary
	}
	fmt.Fprintln(out, message)
	alert := tempAlert || largeAlert || reviewAlert || critical || low || rapid || grew >= gib
	if deep && s.Skipped > 0 {
		fmt.Fprintf(out, "Incomplete scan, %d entries skipped.\n", s.Skipped)
	}
	send := alert && (tempAlert || largeAlert || reviewAlert || enteredCritical || enteredLow || now.Sub(s.LastAlert) >= 6*time.Hour || done.count > 0 || grew >= gib)
	if send || grew >= 100<<20 {
		s.record(now, message)
	}
	if send && notify == nil {
		s.LastAlert = now
	}
	if err = saveState(dir, s); err != nil {
		if send && notify != nil {
			return errors.Join(err, notify(message+" · unable to save history"))
		}
		return err
	}
	if send && notify != nil {
		if err = notify(message); err != nil {
			s.record(now, "Notification failed: "+err.Error())
			return errors.Join(err, saveState(dir, s))
		}
		s.LastAlert = now
		return saveState(dir, s)
	}
	return nil
}

func sizeOf(n int64) string {
	x := float64(n)
	for _, unit := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		if x < 1024 || unit == "TiB" {
			return fmt.Sprintf("%.1f %s", x, unit)
		}
		x /= 1024
	}
	return ""
}

func showSizes(out io.Writer, sizes map[string]int64, skipped int) {
	keys := make([]string, 0, len(sizes))
	for k, v := range sizes {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return sizes[keys[i]] > sizes[keys[j]] })
	if len(keys) > 0 {
		fmt.Fprintln(out, "\nLargest monitored folders (size alone never authorizes deletion)")
	}
	for _, k := range keys[:min(len(keys), 8)] {
		fmt.Fprintf(out, "%11s  %q\n", sizeOf(sizes[k]), "~/"+k)
	}
	if skipped > 0 {
		fmt.Fprintf(out, "Incomplete scan, %d entries skipped.\n", skipped)
	}
}
