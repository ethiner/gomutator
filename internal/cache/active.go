package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/identity"
)

// activeLimit is how old an activeFile has to be to count as left behind whatever became of the process. It is
// what counts for processes that cannot be looked up from here (hostID).
const activeLimit = 24 * time.Hour

// activeFile is an empty file that says that a run is using the store. It only serves to tell the user about runs
// at the same time: nothing waits for it, and no result depends on it, so it does not matter if one is missing
// or left behind. Its name has all there is to know.
type activeFile struct {
	path    string
	host    string // hostID of the process
	pid     int
	started int64 // when the run started, in seconds since 1970
}

// activeName returns the name of the activeFile of this process for a run that starts at the time now.
func activeName(now time.Time, writer string) string {
	return fmt.Sprintf("run.%s.%d.%x.%s.active", hostID(), os.Getpid(), now.Unix(), writer)
}

// parseActiveName is the inverse of activeName. It returns false for any other file.
func parseActiveName(name string) (a activeFile, ok bool) {
	parts := strings.Split(name, ".")
	if len(parts) != 6 || parts[0] != "run" || parts[5] != "active" || !isHex(parts[1]) || !isHex(parts[3]) || !isHex(parts[4]) {
		return activeFile{}, false
	}
	pid, err := strconv.ParseInt(parts[2], 10, 32)
	if err != nil || pid <= 0 {
		return activeFile{}, false
	}
	started, err := strconv.ParseInt(parts[3], 16, 64)
	return activeFile{host: parts[1], pid: int(pid), started: started}, err == nil
}

// hostID returns 8 hexadecimal digits for what a PID is unique in: the machine and the operating system, which
// tells WSL from Windows, and on Linux, the PID namespace. A container can share the directory with its host, but
// neither can look up the processes of the other.
func hostID() string {
	name, _ := os.Hostname()
	namespace, _ := os.Readlink("/proc/self/ns/pid")
	return identity.Hash(runtime.GOOS, name, namespace)[:8]
}

// live reports whether the run may still be going on at the time now.
func (a activeFile) live(now time.Time) bool {
	started := time.Unix(a.started, 0)
	// It can be in the future if the clock was set back. That must not keep it forever.
	if now.Sub(started).Abs() > activeLimit {
		return false
	}
	return a.host != hostID() || processAlive(a.pid, started)
}

// activeFiles returns the activeFiles in root, the directory of a format.
func activeFiles(root string) []activeFile {
	entries, _ := os.ReadDir(root)
	var out []activeFile
	for _, e := range entries {
		if a, ok := parseActiveName(e.Name()); ok && e.Type().IsRegular() {
			a.path = filepath.Join(root, e.Name())
			out = append(out, a)
		}
	}
	return out
}

// Announce says that a run is using the store until done is called, and reports whether there are others that do.
// If two start at the same time, at least one of them learns about the other. It never waits for another run,
// and it ignores errors: without a directory to write to, the others do not learn about this run. A process must
// not have more than one run at a time.
func (s *SegmentStore) Announce() (others bool, done func()) {
	root, now := s.versionDir(s.dir), s.now()
	own := filepath.Join(root, activeName(now, s.writer))
	err := retry(openLimit, dirRemoved, func() error {
		if err := s.makeDir(root); err != nil {
			return err
		}
		f, err := os.OpenFile(own, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		return f.Close()
	})
	for _, a := range activeFiles(root) {
		switch {
		case a.path == own:
		case !a.live(now) || a.host == hostID() && a.pid == os.Getpid():
			// In a container, the process that left it behind can easily have had the same PID as this one.
			_, _ = remove(a.path)
		default:
			others = true
		}
	}
	return others, func() {
		if err == nil {
			_, _ = remove(own)
			os.Remove(root) // fails if there is anything in it
		}
	}
}
