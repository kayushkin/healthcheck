package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/healthcheck/internal/buildoutput"
)

func TestEachDiskIsNamedOnceByAFolderOnIt(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	disks, err := disksOf([]string{filepath.Join(first, "missing"), first, second, "/proc"})
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 2 || disks[0].folder != first || disks[0].free == 0 || disks[1].folder != "/proc" {
		t.Errorf("%+v", disks)
	}
}

func TestCleanDeletesWhatNothingUsesAndReportsTheDiskItLooksAt(t *testing.T) {
	home := t.TempDir()
	repos := filepath.Join(home, "repos")
	long := time.Now().Add(-100 * time.Hour)
	crate := filepath.Join(repos, "game/target/debug/deps/libgame.rlib")
	for path, text := range map[string]string{
		crate: strings.Repeat("x", 20000),
		filepath.Join(repos, "game/target/.rustc_info.json"):  "{}",
		filepath.Join(repos, "game/target/debug/.cargo-lock"): "",
		filepath.Join(home, "agent-logs/old.jsonl"):           "{}",
		filepath.Join(repos, "game/src/main.rs"):              "fn main() {}",
		filepath.Join(home, ".config/cleaner/settings.json"):  `{"search":["~/repos"],"shared":[],"agent_transcripts":["~/agent-logs"],"unused_for":"48h","agent_quiet_for":"2h"}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, long, long); err != nil {
			t.Fatal(err)
		}
	}
	settings, err := buildoutput.LoadSettings(filepath.Join(home, ".config/cleaner/settings.json"), home)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cleaner := &buildoutput.Cleaner{Settings: settings, Machine: "builder", Now: time.Now, ProcessesFolder: "/proc"}
	if err := clean(cleaner, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(crate); !os.IsNotExist(err) {
		t.Error("the compiled crate is still there:", err)
	}
	if _, err := os.Stat(filepath.Join(repos, "game/src/main.rs")); err != nil {
		t.Error(err)
	}
	for _, want := range []string{"deleted ", "builder: deleted 1 folders", "the disk of " + repos + ": "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing in:\n%s", want, out.String())
		}
	}
}
