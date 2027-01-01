package buildoutput

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// users is who uses what right now: running processes, and agents by what
// they logged lately. An agent between two commands has no process in the tree
// it works in, so the processes alone would miss it.
type users struct {
	processes           []process
	unreadableProcesses int
	// agents maps a project to the log of an agent that lately worked in it.
	agents map[string]string
}

type process struct {
	id, name string
	works    string
	open     []string
}

func (c *Cleaner) lookAtUsers(all []found, problem func(error)) users {
	var now users
	now.processes, now.unreadableProcesses = c.runningProcesses(problem)
	now.agents = c.agentsAtWork(all, problem)
	return now
}

func (u users) of(one found) []string {
	var evidence []string
	for _, p := range u.processes {
		if p.works == one.project || isInside(p.works, one.project) {
			evidence = append(evidence, fmt.Sprintf("process %s (%s) works in %s", p.id, p.name, p.works))
			continue
		}
		for _, file := range p.open {
			if file == one.path || isInside(file, one.path) {
				evidence = append(evidence, fmt.Sprintf("process %s (%s) has %s open", p.id, p.name, file))
				break
			}
		}
	}
	if log, ok := u.agents[one.project]; ok {
		evidence = append(evidence, fmt.Sprintf("an agent lately worked in %s, by its log %s", one.project, log))
	}
	return evidence
}

func (c *Cleaner) runningProcesses(problem func(error)) ([]process, int) {
	entries, err := os.ReadDir(c.ProcessesFolder)
	if err != nil {
		problem(err)
		return nil, 0
	}
	var all []process
	unreadable := 0
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil || entry.Name() == strconv.Itoa(os.Getpid()) {
			continue
		}
		folder := filepath.Join(c.ProcessesFolder, entry.Name())
		works, err := os.Readlink(filepath.Join(folder, "cwd"))
		if err != nil {
			if os.IsPermission(err) {
				unreadable++
			}
			continue // or it ended meanwhile
		}
		name, _ := os.ReadFile(filepath.Join(folder, "comm"))
		one := process{id: entry.Name(), name: strings.TrimSpace(string(name)), works: works}
		if program, err := os.Readlink(filepath.Join(folder, "exe")); err == nil {
			one.open = append(one.open, program)
		}
		descriptors, _ := os.ReadDir(filepath.Join(folder, "fd"))
		for _, descriptor := range descriptors {
			if file, err := os.Readlink(filepath.Join(folder, "fd", descriptor.Name())); err == nil && strings.HasPrefix(file, "/") {
				one.open = append(one.open, file)
			}
		}
		maps, _ := os.ReadFile(filepath.Join(folder, "maps"))
		last := ""
		for _, line := range strings.Split(string(maps), "\n") {
			if at := strings.IndexByte(line, '/'); at >= 0 && line[at:] != last {
				last = line[at:]
				one.open = append(one.open, last)
			}
		}
		all = append(all, one)
	}
	return all, unreadable
}

// Only the end of a log is read: one can be hundreds of megabytes, and what an
// agent did lately is at the end.
const readFromLogEnd = 32 << 20

var (
	loggedAt = regexp.MustCompile(`"timestamp":"([^"]+)"`)
	// A command an agent ran, as Claude Code and Codex log it.
	ranSomething = regexp.MustCompile(`"type":"(tool_use|function_call|custom_tool_call)"`)
)

func (c *Cleaner) agentsAtWork(all []found, problem func(error)) map[string]string {
	since := c.Now().Add(-time.Duration(c.Settings.AgentQuietFor))
	projects := map[string][][]byte{}
	home, _ := os.UserHomeDir()
	for _, one := range all {
		names := [][]byte{[]byte(one.project)}
		if rest, ok := strings.CutPrefix(one.project, home+"/"); ok {
			names = append(names, []byte("~/"+rest), []byte("$HOME/"+rest))
		}
		projects[one.project] = names
	}
	working := map[string]string{}
	for _, folder := range c.Settings.AgentTranscripts {
		err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil // this agent was never used here
				}
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
				return nil
			}
			about, err := entry.Info()
			if err != nil || about.ModTime().Before(since) {
				return nil
			}
			end, err := endOf(path, readFromLogEnd)
			if err != nil {
				return err
			}
			lines := bytes.Split(end, []byte("\n"))
			for i := len(lines) - 1; i >= 0; i-- {
				line := lines[i]
				stamp := loggedAt.FindSubmatch(line)
				if stamp == nil {
					continue
				}
				at, err := time.Parse(time.RFC3339, string(stamp[1]))
				if err != nil || at.Before(since) {
					if err == nil && at.Before(since.Add(-time.Hour)) {
						break // a log is in order, or nearly
					}
					continue
				}
				ran := ranSomething.Match(line)
				for project, names := range projects {
					if working[project] == "" && (namesFolder(line, []byte(`"cwd":"`+project)) || ran && namesAny(line, names)) {
						working[project] = path
					}
				}
			}
			return nil
		})
		if err != nil {
			problem(err)
		}
	}
	return working
}

func namesAny(line []byte, names [][]byte) bool {
	for _, name := range names {
		if namesFolder(line, name) {
			return true
		}
	}
	return false
}

// namesFolder says whether a line holds a path itself or one inside it, not
// one that only starts the same, as a worktree beside its repository does.
func namesFolder(line, path []byte) bool {
	for {
		at := bytes.Index(line, path)
		if at < 0 {
			return false
		}
		line = line[at+len(path):]
		if len(line) == 0 {
			return true
		}
		next := line[0]
		if !(next == '-' || next == '_' || next == '.' || next >= '0' && next <= '9' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z') {
			return true
		}
	}
}

func endOf(path string, most int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	about, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if about.Size() > most {
		if _, err := file.Seek(-most, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(file)
}
