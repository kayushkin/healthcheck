package buildoutput

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type Outcome string

const (
	Deleted Outcome = "deleted"
	Kept    Outcome = "kept"
	Failed  Outcome = "failed"
)

type Removal struct {
	Path       string  `json:"path"`
	Outcome    Outcome `json:"outcome"`
	Reason     string  `json:"reason"`
	FreedBytes int64   `json:"freed_bytes"`
}

// Delete takes entries of a listing. Each is found and judged again right
// before it goes, so a path that is no build output, or that something began to
// use since, is kept whatever the entry says. What is unsure goes only if
// alsoUnsure says that somebody decided it.
func (c *Cleaner) Delete(entries []Entry, alsoUnsure bool) []Removal {
	removals := []Removal{}
	for _, entry := range entries {
		removal := c.deleteOne(entry, alsoUnsure)
		removal.Path = entry.Path
		removals = append(removals, removal)
	}
	return removals
}

func (c *Cleaner) deleteOne(asked Entry, alsoUnsure bool) Removal {
	kept := func(reason string) Removal { return Removal{Outcome: Kept, Reason: reason} }
	if asked.Machine != c.Machine {
		return kept(fmt.Sprintf("the entry is of %q, and this is %q", asked.Machine, c.Machine))
	}
	var problems []error
	problem := func(err error) { problems = append(problems, err) }
	var one *found
	for _, candidate := range c.findAround(asked, problem) {
		if candidate.path == asked.Path && candidate.kind == asked.Kind {
			one = &candidate
			break
		}
	}
	if one == nil {
		return kept(fmt.Sprintf("no %s is found there any more", asked.Kind))
	}
	letOthersBeHandedOut := func() {}
	if one.kind == SharedBuildFolder {
		// While this is held, no build is handed the folder.
		handingOut, free, err := tryLock(filepath.Join(filepath.Dir(one.path), ".lock"))
		if err != nil && !os.IsNotExist(err) {
			return Removal{Outcome: Failed, Reason: err.Error()}
		}
		if err == nil && !free {
			return kept("a folder beside it is being handed out")
		}
		defer handingOut.Close()
		letOthersBeHandedOut = func() { handingOut.Close() }
	}
	users := c.lookAtUsers([]found{*one}, problem)
	if len(problems) > 0 {
		return Removal{Outcome: Failed, Reason: "cannot tell who uses it: " + errors.Join(problems...).Error()}
	}
	now := c.judge(*one, users)
	if now.Verdict == Keep || now.Verdict == Unsure && !alsoUnsure {
		return kept(now.Reason)
	}
	// From here on no build can start in it: each would need one of these.
	for _, path := range locksOf(*one) {
		lock, free, err := tryLock(path)
		if err != nil {
			return Removal{Outcome: Failed, Reason: err.Error()}
		}
		if !free {
			return kept("a build holds the lock " + path)
		}
		defer lock.Close()
	}
	// A renamed folder is gone for everybody at once; deleting takes minutes.
	// It waits where the next run finds it if this one is stopped.
	waitsIn := one.path
	if one.kind == SharedBuildFolder || one.kind == PackagedBuild {
		waitsIn = filepath.Dir(one.path)
	}
	var aside []string
	for i, part := range one.parts {
		to := part
		if one.kind != InterruptedRemoval {
			to = filepath.Join(waitsIn, fmt.Sprintf("%s%s-%d-%d", removalPrefix, filepath.Base(part), c.Now().UnixNano(), i))
			if err := os.Rename(part, to); err != nil {
				return Removal{Outcome: Failed, Reason: err.Error()}
			}
		}
		aside = append(aside, to)
	}
	letOthersBeHandedOut()
	for _, folder := range aside {
		if err := os.RemoveAll(folder); err != nil {
			return Removal{Outcome: Failed, Reason: err.Error()}
		}
	}
	return Removal{Outcome: Deleted, Reason: now.Reason, FreedBytes: now.FreedBytes}
}

// findAround looks for an entry again, only where it was, and only if the
// settings still cover the place.
func (c *Cleaner) findAround(asked Entry, problem func(error)) []found {
	group := filepath.Dir(asked.Path)
	for _, pattern := range c.Settings.Shared {
		if matches, err := filepath.Match(pattern, group); err == nil && matches {
			return findShared(group, problem)
		}
	}
	folder := asked.Path
	if asked.Kind == PackagedBuild || asked.Kind == InterruptedRemoval {
		folder = group
	}
	for _, root := range c.Settings.Search {
		if real, err := filepath.EvalSymlinks(folder); err == nil && real == folder && (folder == root || isInside(folder, root)) {
			return append(cargoOutput(folder, root), cargoOutput(filepath.Dir(folder), root)...)
		}
	}
	return nil
}
