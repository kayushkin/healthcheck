package buildoutput

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type contents struct {
	size, freed int64
	// newest is when any file was last written or read.
	newest     time.Time
	unreadable []string
}

func measure(parts []string) contents {
	var all contents
	type inode struct{ device, number uint64 }
	type names struct {
		here, everywhere uint64
		size             int64
	}
	linked := map[inode]*names{}
	for _, part := range parts {
		_ = filepath.WalkDir(part, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if !os.IsNotExist(err) {
					all.unreadable = append(all.unreadable, err.Error())
				}
				return nil
			}
			about, err := entry.Info()
			if err != nil {
				return nil // gone since the folder was read
			}
			raw := about.Sys().(*syscall.Stat_t)
			size := raw.Blocks * 512
			if entry.IsDir() {
				// Listing a folder counts as reading it, so its times say nothing.
				all.size += size
				all.freed += size
				return nil
			}
			for _, at := range []time.Time{about.ModTime(), time.Unix(raw.Atim.Sec, raw.Atim.Nsec)} {
				if at.After(all.newest) {
					all.newest = at
				}
			}
			if raw.Nlink < 2 {
				all.size += size
				all.freed += size
				return nil
			}
			key := inode{uint64(raw.Dev), raw.Ino}
			if linked[key] == nil {
				linked[key] = &names{everywhere: uint64(raw.Nlink), size: size}
				all.size += size
			}
			linked[key].here++
			return nil
		})
	}
	for _, file := range linked {
		if file.here >= file.everywhere {
			all.freed += file.size
		}
	}
	return all
}

// tryLock takes a file's lock without waiting, and says whether it got it.
func tryLock(path string) (*os.File, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return file, true, nil
	}
	file.Close()
	if err == syscall.EWOULDBLOCK {
		return nil, false, nil
	}
	return nil, false, err
}

func locksOf(one found) []string {
	if one.kind == SharedBuildFolder {
		return []string{filepath.Join(one.path, "used")}
	}
	var locks []string
	for _, part := range one.parts {
		locks = append(locks, cargoLocks(part)...)
	}
	return locks
}

func heldLocks(one found) []string {
	var evidence []string
	for _, path := range locksOf(one) {
		file, free, err := tryLock(path)
		switch {
		case err != nil:
			evidence = append(evidence, "cannot tell whether "+path+" is locked: "+err.Error())
		case !free:
			evidence = append(evidence, "a build holds the lock "+path)
		default:
			file.Close()
		}
	}
	return evidence
}
