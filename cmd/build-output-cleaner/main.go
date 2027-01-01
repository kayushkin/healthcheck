// Command build-output-cleaner deletes what compilers left on this machine and
// nothing uses any more.
//
//	build-output-cleaner list                          what there is, as JSON
//	build-output-cleaner delete [-also-unsure] < JSON  entries of that list
//	build-output-cleaner clean                         all that can go, for a schedule
//
// Listing deletes nothing. Deleting looks again at who uses each folder.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kayushkin/healthcheck/internal/buildoutput"
)

const usage = "usage: build-output-cleaner [-settings FILE] list | delete [-also-unsure] < entries.json | clean"

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "build-output-cleaner:", err)
		os.Exit(1)
	}
}

func run(arguments []string, in io.Reader, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("build-output-cleaner", flag.ContinueOnError)
	settingsPath := flags.String("settings", filepath.Join(home, ".config/build-output-cleaner/settings.json"), "the settings file")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	settings, err := buildoutput.LoadSettings(*settingsPath, home)
	if err != nil {
		return err
	}
	machine, err := os.Hostname()
	if err != nil {
		return err
	}
	cleaner := &buildoutput.Cleaner{Settings: settings, Machine: machine, Now: time.Now, ProcessesFolder: "/proc"}

	command, rest := flags.Arg(0), []string{}
	if flags.NArg() > 1 {
		rest = flags.Args()[1:]
	}
	deleteFlags := flag.NewFlagSet("delete", flag.ContinueOnError)
	alsoUnsure := deleteFlags.Bool("also-unsure", false, "delete entries the cleaner is unsure about: somebody decided they can go")
	switch {
	case command == "list" && len(rest) == 0:
		return writeJSON(out, cleaner.List())
	case command == "delete":
		if err := deleteFlags.Parse(rest); err != nil {
			return err
		}
		if deleteFlags.NArg() > 0 {
			return fmt.Errorf("%s", usage)
		}
		entries, err := readEntries(in)
		if err != nil {
			return err
		}
		unlock, err := onlyOne(*settingsPath)
		if err != nil {
			return err
		}
		defer unlock()
		removals := cleaner.Delete(entries, *alsoUnsure)
		if err := writeJSON(out, removals); err != nil {
			return err
		}
		return failures(removals)
	case command == "clean" && len(rest) == 0:
		unlock, err := onlyOne(*settingsPath)
		if err != nil {
			return err
		}
		defer unlock()
		return clean(cleaner, out)
	}
	return fmt.Errorf("%s", usage)
}

func clean(cleaner *buildoutput.Cleaner, out io.Writer) error {
	listing := cleaner.List()
	var going []buildoutput.Entry
	for _, entry := range listing.Entries {
		if entry.Verdict == buildoutput.CanGo {
			going = append(going, entry)
		}
	}
	disks, err := disksOf(append(append([]string{}, cleaner.Settings.Search...), cleaner.Settings.Shared...))
	if err != nil {
		return err
	}
	removals := cleaner.Delete(going, false)
	deleted := 0
	for _, removal := range removals {
		if removal.Outcome == buildoutput.Deleted {
			deleted++
		}
		fmt.Fprintf(out, "%-7s %7s  %s: %s\n", removal.Outcome, gigabytes(removal.FreedBytes), removal.Path, removal.Reason)
	}
	for _, entry := range listing.Entries {
		if entry.Verdict != buildoutput.CanGo {
			fmt.Fprintf(out, "%-7s %7s  %s: %s\n", entry.Verdict, gigabytes(entry.FreedBytes), entry.Path, entry.Reason)
		}
	}
	for _, problem := range listing.Problems {
		fmt.Fprintln(out, "problem:", problem)
	}
	fmt.Fprintf(out, "%s: deleted %d folders\n", listing.Machine, deleted)
	for _, disk := range disks {
		now, err := freeBytes(disk.folder)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "the disk of %s: %s free, %s before\n", disk.folder, gigabytes(now), gigabytes(disk.free))
	}
	if err := failures(removals); err != nil {
		return err
	}
	if len(listing.Problems) > 0 {
		return fmt.Errorf("%d problems while looking, listed above", len(listing.Problems))
	}
	return nil
}

func failures(removals []buildoutput.Removal) error {
	failed := 0
	for _, removal := range removals {
		if removal.Outcome == buildoutput.Failed {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d folders could not be deleted", failed)
	}
	return nil
}

// readEntries takes a whole listing, or only a list of entries out of one.
func readEntries(in io.Reader) ([]buildoutput.Entry, error) {
	text, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	var entries []buildoutput.Entry
	if err := json.Unmarshal(text, &entries); err == nil {
		return entries, nil
	}
	var listing buildoutput.Listing
	if err := json.Unmarshal(text, &listing); err != nil {
		return nil, fmt.Errorf("the input is neither a list of entries nor a listing: %w", err)
	}
	return listing.Entries, nil
}

// onlyOne keeps two runs from deleting at once.
func onlyOne(settingsPath string) (func(), error) {
	file, err := os.Open(settingsPath)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("another run is deleting")
	}
	return func() { file.Close() }, nil
}

type disk struct {
	folder string // the first of the folders that lie on it
	free   int64
}

// disksOf gives each disk once that holds one of these folders. A machine may
// build on another disk than its home folder's.
func disksOf(folders []string) ([]disk, error) {
	var disks []disk
	seen := map[uint64]bool{}
	for _, pattern := range folders {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, folder := range matches {
			var about syscall.Stat_t
			if err := syscall.Stat(folder, &about); err != nil {
				return nil, err
			}
			if seen[about.Dev] {
				continue
			}
			seen[about.Dev] = true
			free, err := freeBytes(folder)
			if err != nil {
				return nil, err
			}
			disks = append(disks, disk{folder, free})
		}
	}
	return disks, nil
}

func freeBytes(path string) (int64, error) {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(path, &disk); err != nil {
		return 0, err
	}
	return int64(disk.Bavail) * disk.Bsize, nil
}

func gigabytes(bytes int64) string { return fmt.Sprintf("%.1f GB", float64(bytes)/(1<<30)) }

func writeJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
