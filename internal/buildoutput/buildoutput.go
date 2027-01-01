// Package buildoutput finds what compilers leave behind on this machine, says
// for each folder whether something still uses it and how it knows, and deletes
// only what nothing uses. Nothing is deleted without checking again first.
package buildoutput

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Kind string

const (
	// CargoTarget is a folder Cargo marked as its own; only what Cargo made in
	// it is counted and deleted.
	CargoTarget Kind = "cargo_target"
	// SharedBuildFolder is one that builds of several trees take turns in. Its
	// file "used" says by its time when it was last used and by its lock
	// whether it is in use; the lock ".lock" beside it is held while one is
	// handed out. The newest of each group is kept, since new ones start from it.
	SharedBuildFolder Kind = "shared_build_folder"
	// InterruptedRemoval is what a run that was stopped had already set aside.
	InterruptedRemoval Kind = "interrupted_removal"
	// PackagedBuild is something else in a Cargo folder, such as a packaged
	// release: made by a build, but maybe kept on purpose.
	PackagedBuild Kind = "packaged_build"
	// UnmarkedBuildOutput looks like Cargo's but lacks its mark.
	UnmarkedBuildOutput Kind = "unmarked_build_output"
)

type Verdict string

const (
	CanGo Verdict = "can_go"
	Keep  Verdict = "keep"
	// Unsure is for a person or an agent to decide; Clean never deletes it.
	Unsure Verdict = "unsure"
)

type Entry struct {
	Machine string `json:"machine"`
	Path    string `json:"path"`
	Kind    Kind   `json:"kind"`
	// SizeBytes is what the files take; FreedBytes leaves out files that also
	// have a name elsewhere, which stay on the disk.
	SizeBytes     int64      `json:"size_bytes"`
	FreedBytes    int64      `json:"freed_bytes"`
	LastUsed      *time.Time `json:"last_used"`
	InUse         bool       `json:"in_use"`
	InUseEvidence []string   `json:"in_use_evidence"`
	Verdict       Verdict    `json:"verdict"`
	Reason        string     `json:"reason"`
}

type Listing struct {
	Machine string    `json:"machine"`
	MadeAt  time.Time `json:"made_at"`
	Entries []Entry   `json:"entries"`
	// UnreadableProcesses belong to other users: what they use is unknown.
	UnreadableProcesses int      `json:"unreadable_processes"`
	Problems            []string `json:"problems"`
}

type Settings struct {
	// Search are the folders to look for Cargo output in.
	Search []string `json:"search"`
	// Shared are the folders that hold shared build folders; * is allowed.
	Shared []string `json:"shared"`
	// AgentTranscripts are the folders where agents log what they do.
	AgentTranscripts []string `json:"agent_transcripts"`
	UnusedFor        Duration `json:"unused_for"`
	AgentQuietFor    Duration `json:"agent_quiet_for"`
}

type Duration time.Duration

func (d *Duration) UnmarshalJSON(text []byte) error {
	var written string
	if err := json.Unmarshal(text, &written); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(written)
	*d = Duration(parsed)
	return err
}

// A disk mounted relatime notes that a file was read at most once a day, so a
// shorter wait would take files in daily use for unused ones.
const shortestUnusedFor = 25 * time.Hour

func LoadSettings(path, home string) (Settings, error) {
	var settings Settings
	text, err := os.ReadFile(path)
	if err != nil {
		return settings, err
	}
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return settings, fmt.Errorf("%s: %w", path, err)
	}
	for _, list := range [][]string{settings.Search, settings.Shared, settings.AgentTranscripts} {
		for i, folder := range list {
			if rest, ok := strings.CutPrefix(folder, "~/"); ok {
				folder = filepath.Join(home, rest)
			}
			if !filepath.IsAbs(folder) || filepath.Clean(folder) == "/" {
				return settings, fmt.Errorf("%s: %q must be a folder below ~/ or /", path, list[i])
			}
			list[i] = filepath.Clean(folder)
		}
	}
	switch {
	case len(settings.Search) == 0:
		err = fmt.Errorf("%s: search names no folder", path)
	case len(settings.AgentTranscripts) == 0:
		err = fmt.Errorf("%s: agent_transcripts names no folder, so agents at work would go unseen", path)
	case time.Duration(settings.UnusedFor) < shortestUnusedFor:
		err = fmt.Errorf("%s: unused_for must be at least %s", path, shortestUnusedFor)
	case settings.AgentQuietFor <= 0:
		err = fmt.Errorf("%s: agent_quiet_for must be more than 0", path)
	}
	return settings, err
}

type Cleaner struct {
	Settings Settings
	Machine  string
	Now      func() time.Time
	// ProcessesFolder is /proc.
	ProcessesFolder string
}

// found is one folder to judge, before anybody looked at who uses it.
type found struct {
	path string
	kind Kind
	// parts are what would be deleted.
	parts []string
	// project is the tree the output belongs to: whoever works in it may build.
	project string
	// newestOfItsGroup marks the shared folder that the next one is copied from.
	newestOfItsGroup bool
}

// Scraps beside Cargo's output are not worth anybody's decision.
const smallestPackagedBuild = 10 << 20

const removalPrefix = ".being-removed-by-build-output-cleaner-"

var cargoLockNames = []string{".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock"}

func (c *Cleaner) List() Listing {
	listing := Listing{Machine: c.Machine, MadeAt: c.Now().UTC(), Entries: []Entry{}, Problems: []string{}}
	problem := func(err error) { listing.Problems = append(listing.Problems, err.Error()) }
	all := c.find(problem)
	users := c.lookAtUsers(all, problem)
	listing.UnreadableProcesses = users.unreadableProcesses
	for _, one := range all {
		entry := c.judge(one, users)
		if entry.Kind == PackagedBuild && entry.SizeBytes < smallestPackagedBuild {
			continue
		}
		listing.Entries = append(listing.Entries, entry)
	}
	sort.SliceStable(listing.Entries, func(i, j int) bool { return listing.Entries[i].SizeBytes > listing.Entries[j].SizeBytes })
	return listing
}

func (c *Cleaner) find(problem func(error)) []found {
	var all []found
	shared := map[string]bool{}
	for _, pattern := range c.Settings.Shared {
		groups, err := filepath.Glob(pattern)
		if err != nil {
			problem(fmt.Errorf("%s: %w", pattern, err))
		}
		for _, group := range groups {
			if about, err := os.Lstat(group); err == nil && about.IsDir() {
				shared[group] = true
				all = append(all, findShared(group, problem)...)
			}
		}
	}
	for _, root := range c.Settings.Search {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if !os.IsNotExist(err) {
					problem(err)
				}
				if entry != nil && entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.IsDir() {
				return nil
			}
			if name := entry.Name(); shared[path] || name == ".git" || name == "node_modules" {
				return filepath.SkipDir
			}
			output := cargoOutput(path, root)
			all = append(all, output...)
			if output != nil || isMarkedByCargo(path) {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			problem(err)
		}
	}
	return all
}

func findShared(group string, problem func(error)) []found {
	entries, err := os.ReadDir(group)
	if err != nil {
		problem(err)
		return nil
	}
	var all []found
	newest, newestUse := -1, time.Time{}
	for _, entry := range entries {
		path := filepath.Join(group, entry.Name())
		if !entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), removalPrefix) {
			all = append(all, found{path: path, kind: InterruptedRemoval, parts: []string{path}, project: path})
			continue
		}
		about, err := os.Lstat(filepath.Join(path, "used"))
		if err != nil {
			// Without "used" nothing says when it was used, or whether it is now.
			continue
		}
		all = append(all, found{path: path, kind: SharedBuildFolder, parts: []string{path}, project: path})
		if about.ModTime().After(newestUse) {
			newest, newestUse = len(all)-1, about.ModTime()
		}
	}
	if newest >= 0 {
		all[newest].newestOfItsGroup = true
	}
	return all
}

func isMarkedByCargo(folder string) bool {
	if about, err := os.Lstat(filepath.Join(folder, ".rustc_info.json")); err == nil && about.Mode().IsRegular() {
		return true
	}
	tag, err := os.ReadFile(filepath.Join(folder, "CACHEDIR.TAG"))
	return err == nil && bytes.Contains(tag, []byte("created by cargo"))
}

// cargoOutput is what a folder holds of Cargo's, and beside it. A folder that
// is not marked and does not look like it holds nothing.
func cargoOutput(folder, root string) []found {
	marked := isMarkedByCargo(folder)
	// Cargo puts the same tag on its downloads, which hold nothing compiled.
	_, err := os.Lstat(filepath.Join(folder, ".rustc_info.json"))
	compiledInto := err == nil
	name := filepath.Base(folder)
	if !marked && name != "target" && !strings.HasPrefix(name, "target-") {
		return nil
	}
	project := projectOf(folder, root)
	var profiles []string
	var all []found
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		path := filepath.Join(folder, entry.Name())
		if !entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), removalPrefix) {
			all = append(all, found{path: path, kind: InterruptedRemoval, parts: []string{path}, project: project})
			continue
		}
		inside := profilesIn(path)
		profiles = append(profiles, inside...)
		if compiledInto && len(inside) == 0 && !strings.HasPrefix(entry.Name(), ".") {
			all = append(all, found{path: path, kind: PackagedBuild, parts: []string{path}, project: project})
		}
	}
	if len(profiles) > 0 {
		kind := CargoTarget
		if !marked {
			kind = UnmarkedBuildOutput
		}
		all = append(all, found{path: folder, kind: kind, parts: profiles, project: project})
	}
	return all
}

// profilesIn lists the folders Cargo compiles into, which are the ones it
// locks: the folder itself (target/debug), or those in it (target/<platform>/debug).
func profilesIn(folder string) []string {
	if len(cargoLocks(folder)) > 0 {
		return []string{folder}
	}
	var profiles []string
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		path := filepath.Join(folder, entry.Name())
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), removalPrefix) && len(cargoLocks(path)) > 0 {
			profiles = append(profiles, path)
		}
	}
	return profiles
}

func cargoLocks(folder string) []string {
	var locks []string
	for _, name := range cargoLockNames {
		path := filepath.Join(folder, name)
		if about, err := os.Lstat(path); err == nil && about.Mode().IsRegular() {
			locks = append(locks, path)
		}
	}
	return locks
}

func projectOf(folder, root string) string {
	for at := filepath.Dir(folder); at == root || isInside(at, root); at = filepath.Dir(at) {
		if _, err := os.Lstat(filepath.Join(at, ".git")); err == nil {
			return at
		}
	}
	return filepath.Dir(folder)
}

func isInside(path, folder string) bool {
	return strings.HasPrefix(path, folder+string(filepath.Separator))
}

func (c *Cleaner) judge(one found, users users) Entry {
	entry := Entry{Machine: c.Machine, Path: one.path, Kind: one.kind, InUseEvidence: []string{}}
	contents := measure(one.parts)
	entry.SizeBytes, entry.FreedBytes = contents.size, contents.freed
	lastUsed := contents.newest
	if one.kind == SharedBuildFolder {
		if about, err := os.Lstat(filepath.Join(one.path, "used")); err == nil {
			lastUsed = about.ModTime()
		}
	}
	if !lastUsed.IsZero() {
		utc := lastUsed.UTC()
		entry.LastUsed = &utc
	}
	entry.InUseEvidence = append(entry.InUseEvidence, users.of(one)...)
	entry.InUseEvidence = append(entry.InUseEvidence, heldLocks(one)...)
	entry.InUse = len(entry.InUseEvidence) > 0

	wait := time.Duration(c.Settings.UnusedFor)
	idle := c.Now().Sub(lastUsed)
	switch {
	case entry.InUse:
		entry.Verdict, entry.Reason = Keep, "in use: "+entry.InUseEvidence[0]
	case one.kind == InterruptedRemoval:
		entry.Verdict, entry.Reason = CanGo, "an earlier run was stopped while deleting it"
	case len(contents.unreadable) > 0:
		entry.Verdict, entry.Reason = Unsure, "part of it cannot be read: "+contents.unreadable[0]
	case idle < wait:
		entry.Verdict, entry.Reason = Keep, fmt.Sprintf("used %s ago, less than %s", hours(idle), hours(wait))
	case one.newestOfItsGroup:
		entry.Verdict, entry.Reason = Keep, "the last one used of its group: the next build starts from a copy of it"
	case one.kind == PackagedBuild:
		entry.Verdict, entry.Reason = Unsure, fmt.Sprintf("unused for %s, but it is not Cargo's own, so somebody may keep it", hours(idle))
	case one.kind == UnmarkedBuildOutput:
		entry.Verdict, entry.Reason = Unsure, fmt.Sprintf("unused for %s and looks like Cargo's, but lacks its mark", hours(idle))
	default:
		entry.Verdict, entry.Reason = CanGo, fmt.Sprintf("nothing uses it, and nothing did for %s; a build makes it again", hours(idle))
	}
	return entry
}

func hours(d time.Duration) string {
	if d >= 72*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	return fmt.Sprintf("%d hours", int(d.Hours()))
}
