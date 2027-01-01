package buildoutput

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const mark = "Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by cargo.\n"

type place struct {
	t    *testing.T
	root string
	*Cleaner
}

func newPlace(t *testing.T) place {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := place{t, root, nil}
	for _, folder := range []string{"repos", "queues/quick", "agents"} {
		p.folder(folder)
	}
	p.Cleaner = &Cleaner{
		Settings: Settings{
			Search: []string{p.at("repos")}, Shared: []string{p.at("queues/*")}, AgentTranscripts: []string{p.at("agents")},
			UnusedFor: Duration(48 * time.Hour), AgentQuietFor: Duration(2 * time.Hour),
		},
		Machine: "builder", Now: time.Now, ProcessesFolder: "/proc",
	}
	return p
}

func (p place) at(path string) string { return filepath.Join(p.root, path) }

func (p place) folder(path string) {
	p.t.Helper()
	if err := os.MkdirAll(p.at(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
}

// file writes one that was last used this long ago.
func (p place) file(path, text string, ago time.Duration) {
	p.t.Helper()
	p.folder(filepath.Dir(path))
	if err := os.WriteFile(p.at(path), []byte(text), 0o644); err != nil {
		p.t.Fatal(err)
	}
	at := time.Now().Add(-ago)
	if err := os.Chtimes(p.at(path), at, at); err != nil {
		p.t.Fatal(err)
	}
}

// project is a repository with what Cargo made in it this long ago.
func (p place) project(name string, ago time.Duration) {
	p.folder(name + "/.git")
	p.file(name+"/src/main.rs", "fn main() {}", ago)
	p.file(name+"/target/CACHEDIR.TAG", mark, ago)
	p.file(name+"/target/.rustc_info.json", "{}", ago)
	for _, profile := range []string{"debug", "wasm32-wasip1/release"} {
		p.file(name+"/target/"+profile+"/.cargo-lock", "", ago)
		p.file(name+"/target/"+profile+"/deps/a.rlib", strings.Repeat("a", 9000), ago)
	}
}

func (p place) shared(name string, ago time.Duration) {
	p.file("queues/quick/.lock", "", ago)
	p.file("queues/quick/"+name+"/used", "", ago)
	p.file("queues/quick/"+name+"/source/target/debug/deps/a.rlib", strings.Repeat("a", 9000), ago)
}

func (p place) entry(path string) Entry {
	p.t.Helper()
	listing := p.List()
	if len(listing.Problems) > 0 {
		p.t.Fatalf("problems: %v", listing.Problems)
	}
	for _, entry := range listing.Entries {
		if entry.Path == p.at(path) {
			return entry
		}
	}
	p.t.Fatalf("%s is not listed: %+v", path, listing.Entries)
	return Entry{}
}

func (p place) expect(path string, verdict Verdict, reason string) Entry {
	p.t.Helper()
	entry := p.entry(path)
	if entry.Verdict != verdict || !strings.Contains(entry.Reason, reason) {
		p.t.Fatalf("%s: got %s, %q; want %s, %q", path, entry.Verdict, entry.Reason, verdict, reason)
	}
	return entry
}

func (p place) exists(path string) bool {
	_, err := os.Lstat(p.at(path))
	return err == nil
}

func (p place) expectRemoval(entry Entry, alsoUnsure bool, outcome Outcome, reason string) {
	p.t.Helper()
	removal := p.Delete([]Entry{entry}, alsoUnsure)[0]
	if removal.Outcome != outcome || !strings.Contains(removal.Reason, reason) {
		p.t.Fatalf("got %s, %q; want %s, %q", removal.Outcome, removal.Reason, outcome, reason)
	}
}

const old = 100 * time.Hour

func TestUnusedCargoOutputGoesAndEverythingElseStays(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	p.file("repos/game/target/pictures/gate.png", "small", old)
	entry := p.expect("repos/game/target", CanGo, "4 days")
	if entry.SizeBytes < 18000 || entry.FreedBytes != entry.SizeBytes || entry.InUse || entry.LastUsed == nil || entry.Machine != "builder" {
		t.Fatalf("entry: %+v", entry)
	}
	p.expectRemoval(entry, false, Deleted, "nothing uses it")
	for path, want := range map[string]bool{
		"repos/game/target/debug": false, "repos/game/target/wasm32-wasip1/release": false,
		"repos/game/target/pictures/gate.png": true, "repos/game/src/main.rs": true,
	} {
		if p.exists(path) != want {
			t.Errorf("%s exists: %v", path, !want)
		}
	}
	if left := p.List().Entries; len(left) != 0 {
		t.Errorf("still listed: %+v", left)
	}
}

func TestRecentlyBuiltOrReadOutputStays(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	path := p.at("repos/game/target/debug/deps/a.rlib")
	if err := os.Chtimes(path, time.Now().Add(-30*time.Hour), time.Now().Add(-old)); err != nil {
		t.Fatal(err)
	}
	p.expect("repos/game/target", Keep, "used 30 hours ago")
}

func TestAProcessWorkingInTheTreeKeepsIt(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	entry := p.expect("repos/game/target", CanGo, "")
	sleeper := exec.Command("sleep", "60")
	sleeper.Dir = p.at("repos/game/src")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	now := p.expect("repos/game/target", Keep, "(sleep) works in")
	if !now.InUse || len(now.InUseEvidence) != 1 {
		t.Errorf("entry: %+v", now)
	}
	// The listing from before it started must not delete it.
	p.expectRemoval(entry, true, Kept, "(sleep) works in")
	if !p.exists("repos/game/target/debug/deps/a.rlib") {
		t.Error("deleted under a process")
	}
}

func TestAProcessWithAFileOpenKeepsIt(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	file, err := os.Open(p.at("repos/game/target/debug/deps/a.rlib"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	sleeper := exec.Command("sleep", "60")
	sleeper.Stdin = file
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	p.expect("repos/game/target", Keep, "a.rlib open")
}

func TestAHeldCargoLockKeepsIt(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	entry := p.expect("repos/game/target", CanGo, "")
	lock, free, err := tryLock(p.at("repos/game/target/wasm32-wasip1/release/.cargo-lock"))
	if err != nil || !free {
		t.Fatal(free, err)
	}
	defer lock.Close()
	p.expect("repos/game/target", Keep, "holds the lock")
	p.expectRemoval(entry, true, Kept, "holds the lock")
}

func TestAnAgentThatLatelyWorkedInTheTreeKeepsIt(t *testing.T) {
	line := func(ago time.Duration, rest string) string {
		return fmt.Sprintf(`{"timestamp":"%s",%s}`+"\n", time.Now().Add(-ago).UTC().Format(time.RFC3339Nano), rest)
	}
	for name, test := range map[string]struct {
		log  func(p place) string
		want Verdict
	}{
		"works there": {func(p place) string { return line(time.Minute, `"cwd":"`+p.at("repos/game/src")+`"`) }, Keep},
		"ran a command there": {func(p place) string {
			return line(time.Minute, `"type":"tool_use","command":"cd `+p.at("repos/game")+` && cargo test"`)
		}, Keep},
		"ran a command there in Codex": {func(p place) string {
			return line(time.Minute, `"type":"function_call","arguments":"{\"workdir\":\"`+p.at("repos/game")+`\"}"`)
		}, Keep},
		"worked there yesterday": {func(p place) string {
			return line(20*time.Hour, `"cwd":"`+p.at("repos/game")+`"`) + line(time.Minute, `"cwd":"/"`)
		}, CanGo},
		"works in a tree with a longer name": {func(p place) string { return line(time.Minute, `"cwd":"`+p.at("repos/game-wt-look")+`"`) }, CanGo},
		"only read about it":                 {func(p place) string { return line(time.Minute, `"type":"text","text":"see `+p.at("repos/game")+`"`) }, CanGo},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			p.project("repos/game", old)
			p.file("agents/a/session.jsonl", test.log(p), 0)
			p.expect("repos/game/target", test.want, "")
		})
	}
}

func TestUnsureEntriesAreListedAndGoOnlyWhenSomebodyDecided(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", time.Hour)
	p.file("repos/game/target/release-package/game.zip", strings.Repeat("z", smallestPackagedBuild), old)
	p.file("repos/copy/target/debug/.cargo-lock", "", old)
	p.expect("repos/copy/target", Unsure, "lacks its mark")
	entry := p.expect("repos/game/target/release-package", Unsure, "somebody may keep it")
	p.expectRemoval(entry, false, Kept, "somebody may keep it")
	p.expectRemoval(entry, true, Deleted, "")
	if p.exists("repos/game/target/release-package") || !p.exists("repos/game/target/debug/deps/a.rlib") {
		t.Error("deleted the wrong folder")
	}
}

func TestSharedFoldersGoButTheNewestAndThoseInUse(t *testing.T) {
	p := newPlace(t)
	p.shared("newest", 60*time.Hour)
	p.shared("idle", old)
	p.shared("locked", old)
	p.file("queues/quick/stranger/notes", "no file named used", old)
	lock, _, err := tryLock(p.at("queues/quick/locked/used"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	p.expect("queues/quick/newest", Keep, "the last one used")
	p.expect("queues/quick/locked", Keep, "holds the lock")
	idle := p.expect("queues/quick/idle", CanGo, "")

	handingOut, _, err := tryLock(p.at("queues/quick/.lock"))
	if err != nil {
		t.Fatal(err)
	}
	p.expectRemoval(idle, false, Kept, "being handed out")
	handingOut.Close()
	p.expectRemoval(idle, false, Deleted, "")
	if p.exists("queues/quick/idle") || !p.exists("queues/quick/newest/source") || !p.exists("queues/quick/stranger/notes") {
		t.Error("deleted the wrong folder")
	}
}

func TestCargosDownloadsAreNotBuildOutput(t *testing.T) {
	p := newPlace(t)
	p.file("repos/registry/CACHEDIR.TAG", mark, old)
	p.file("repos/registry/cache/crate.tar.gz", strings.Repeat("c", smallestPackagedBuild), old)
	if listed := p.List().Entries; len(listed) != 0 {
		t.Errorf("listed: %+v", listed)
	}
}

func TestFilesWithANameElsewhereAreNotCountedAsFreed(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	if err := os.Link(p.at("repos/game/target/debug/deps/a.rlib"), p.at("repos/kept.rlib")); err != nil {
		t.Fatal(err)
	}
	entry := p.entry("repos/game/target")
	var about syscall.Stat_t
	if err := syscall.Stat(p.at("repos/kept.rlib"), &about); err != nil {
		t.Fatal(err)
	}
	if entry.SizeBytes-entry.FreedBytes != about.Blocks*512 {
		t.Errorf("size %d, freed %d, the linked file %d", entry.SizeBytes, entry.FreedBytes, about.Blocks*512)
	}
}

func TestAStoppedRemovalIsFinished(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", time.Hour)
	p.file("repos/game/target/"+removalPrefix+"debug-1-0/deps/a.rlib", "a", time.Hour)
	p.shared("newest", time.Hour)
	p.file("queues/quick/"+removalPrefix+"gone-1-0/used", "", time.Hour)
	for _, path := range []string{"repos/game/target/" + removalPrefix + "debug-1-0", "queues/quick/" + removalPrefix + "gone-1-0"} {
		p.expectRemoval(p.expect(path, CanGo, "stopped"), false, Deleted, "")
		if p.exists(path) {
			t.Errorf("%s is still there", path)
		}
	}
}

func TestDeleteRefusesWhatItWouldNotList(t *testing.T) {
	p := newPlace(t)
	p.project("repos/game", old)
	p.file("outside/target/CACHEDIR.TAG", mark, old)
	p.file("outside/target/debug/.cargo-lock", "", old)
	if err := os.Symlink(p.at("outside"), p.at("repos/link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"repos/game", "repos/game/src", "repos/game/target/debug", "outside/target", "repos/link/target", "repos/game/../game/target"} {
		asked := Entry{Machine: "builder", Path: p.root + "/" + path, Kind: CargoTarget, Verdict: CanGo}
		p.expectRemoval(asked, true, Kept, "no cargo_target is found there")
	}
	p.expectRemoval(Entry{Machine: "other", Path: p.at("repos/game/target"), Kind: CargoTarget}, true, Kept, `the entry is of "other"`)
	if !p.exists("repos/game/target/debug/deps/a.rlib") || !p.exists("outside/target/debug/.cargo-lock") {
		t.Error("deleted something")
	}
}

func TestSettingsThatWouldHideUseAreRefused(t *testing.T) {
	p := newPlace(t)
	good := `{"search":["~/repos"],"shared":["~/queues/*"],"agent_transcripts":["~/agents"],"unused_for":"48h","agent_quiet_for":"2h"}`
	p.file("good.json", good, 0)
	settings, err := LoadSettings(p.at("good.json"), p.root)
	if err != nil || settings.Search[0] != p.at("repos") || settings.Shared[0] != p.at("queues/*") {
		t.Fatalf("%+v, %v", settings, err)
	}
	for _, change := range [][2]string{{`"48h"`, `"12h"`}, {`["~/agents"]`, `[]`}, {`["~/repos"]`, `["/"]`}, {`["~/repos"]`, `["repos"]`}, {`"2h"`, `"0h"`}, {`"shared"`, `"shard"`}} {
		p.file("bad.json", strings.Replace(good, change[0], change[1], 1), 0)
		if _, err := LoadSettings(p.at("bad.json"), p.root); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
}
