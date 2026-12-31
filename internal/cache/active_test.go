package cache

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// exitedPID returns the PID of a process that has exited.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// activeOf returns the name of an activeFile of any process.
func activeOf(host string, pid int, started time.Time) string {
	return fmt.Sprintf("run.%s.%d.%x.%s.active", host, pid, started.Unix(), newWriter())
}

func TestParseActiveName(t *testing.T) {
	a, ok := parseActiveName(activeName(testStart, "0123abcd"))
	if want := (activeFile{host: hostID(), pid: os.Getpid(), started: testStart.Unix()}); !ok || a != want {
		t.Errorf("%+v, %v; want %+v", a, ok, want)
	}
	for _, name := range []string{"", "gc.20260301", "run.active", "run.0123abcd.12.69a42cc0.active", "run.0123abcd.0.69a42cc0.0123abcd.active",
		"run.0123abcd.-1.69a42cc0.0123abcd.active", "run.0123abcd.99999999999.69a42cc0.0123abcd.active", "run.0123abcd.x.69a42cc0.0123abcd.active",
		"run.X.12.69a42cc0.0123abcd.active", "run.0123abcd.12.-1.0123abcd.active", "run.0123abcd.12.ffffffffffffffffff.0123abcd.active",
		"run.0123abcd.12.69a42cc0.0123abcd.tmp", "ran.0123abcd.12.69a42cc0.0123abcd.active"} {
		if a, ok := parseActiveName(name); ok {
			t.Errorf("%q: %+v", name, a)
		}
	}
}

// TestActiveFiles checks which files of other runs count, and that Announce, Prune, the daily Prune, and Clean delete
// the others and nothing else.
func TestActiveFiles(t *testing.T) {
	now := time.Now()
	other := "ffffffff"
	parent, exited := os.Getppid(), exitedPID(t)
	live := []string{
		activeOf(hostID(), parent, now),
		activeOf(other, exited, now.Add(-23*time.Hour)), // nobody can tell from here
	}
	// The clock was set back since then, or the process was stopped long ago.
	dead := []string{
		activeOf(hostID(), exited, now.Add(-time.Minute)), // Windows may use the PID again at once
		activeOf(hostID(), parent, now.Add(-25*time.Hour)),
		activeOf(hostID(), parent, now.Add(25*time.Hour)),
		activeOf(other, parent, now.Add(-25*time.Hour)),
	}
	if runtime.GOOS == "windows" {
		// The process that has this PID now was created later.
		dead = append(dead, activeOf(hostID(), os.Getpid(), now.Add(-23*time.Hour)))
	}
	notes := []string{"notes.active", "run.txt"}
	for _, tt := range []struct {
		name string
		do   func(s *SegmentStore) (removed int)
	}{
		{"Announce", func(s *SegmentStore) int {
			others, done := s.Announce()
			if !others {
				t.Error("Announce does not report the others")
			}
			done()
			return -1
		}},
		{"Prune", func(s *SegmentStore) int {
			st, err := s.Prune()
			if err != nil {
				t.Error(err)
			}
			return st.Temporary
		}},
		{"Save", func(s *SegmentStore) int {
			mustSave(t, s)
			return -1
		}},
		{"Clean", func(s *SegmentStore) int {
			if _, err := s.Clean(); err != nil {
				t.Error(err)
			}
			return -1
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			s := OpenSegments(dir, "", testEnv)
			mustSave(t, s, one(fpA, killed(fpA, "T1")))
			root := s.versionDir(dir)
			for _, name := range slices.Concat(live, dead, notes) {
				touch(t, root, name)
			}
			if err := os.Mkdir(filepath.Join(root, activeOf(hostID(), exited, now)), 0o755); err != nil {
				t.Fatal(err)
			}
			if removed := tt.do(s); removed >= 0 && removed != len(dead) {
				t.Errorf("%d files removed, want %d", removed, len(dead))
			}
			var got []string
			for _, path := range activeFiles(root) {
				got = append(got, filepath.Base(path.path))
			}
			slices.Sort(got)
			want := slices.Sorted(slices.Values(live))
			if !slices.Equal(got, want) {
				t.Errorf("left: %q, want %q", got, want)
			}
			for _, name := range notes {
				if _, err := os.Stat(filepath.Join(root, name)); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// TestAnnounce checks that runs find each other in any order, and that nothing is left afterwards.
func TestAnnounce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	s := OpenSegments(dir, "", "")
	root := s.versionDir(dir)
	others, done := s.Announce()
	if others {
		t.Error("the only run finds another one")
	}
	files := activeFiles(root)
	if len(files) != 1 || files[0].host != hostID() || files[0].pid != os.Getpid() || !files[0].live(time.Now()) {
		t.Errorf("files: %+v", files)
	}
	// It is still there after tidying up at the end of the run, and that does not leave a file either.
	mustSave(t, OpenSegments(dir, "", testEnv))
	if got := activeFiles(root); !slices.Equal(got, files) {
		t.Errorf("after the run: %+v, want %+v", got, files)
	}
	if got := dailyMarks(root); len(got) != 0 {
		t.Errorf("a daily Prune without results: %q", got)
	}
	done()
	if got := paths(t, dir); !slices.Equal(got, []string{".", ".gitignore"}) {
		t.Errorf("left: %q", got)
	}

	// This process cannot have left it behind, so it was one that had the same PID.
	touch(t, root, activeOf(hostID(), os.Getpid(), time.Now()))
	touch(t, root, "notes.txt")
	others, done = s.Announce()
	if got := activeFiles(root); others || len(got) != 1 {
		t.Errorf("same PID: others = %v, files %+v", others, got)
	}
	done()
	done() // does nothing
	if got := paths(t, dir); !slices.Equal(got, []string{".", ".gitignore", "v13", "v13/notes.txt"}) {
		t.Errorf("left: %q", got)
	}

	// It does not matter if the directory cannot be used.
	touch(t, dir, "file")
	others, done = OpenSegments(filepath.Join(dir, "file"), "", "").Announce()
	if others {
		t.Error("a file has other runs")
	}
	done()
}

// TestWritable checks that MakeWritable and CheckWritable agree, that only the first creates the directory, and that
// neither leaves anything else.
func TestWritable(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, "file")
	expect := func(step, path string, check func(string) error, ok bool, want ...string) {
		t.Helper()
		if err := check(filepath.Join(dir, path)); (err == nil) != ok {
			t.Errorf("%s: %v, want success = %v", step, err, ok)
		}
		if got := paths(t, dir); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", step, got, want)
		}
	}
	expect("missing", "cache", CheckWritable, true, ".", "file")
	expect("a file", "file", CheckWritable, false, ".", "file")
	expect("a file", "file", MakeWritable, false, ".", "file")
	expect("in a file", filepath.Join("file", "cache"), CheckWritable, false, ".", "file")
	expect("in a file", filepath.Join("file", "cache"), MakeWritable, false, ".", "file")
	expect("missing", "cache", MakeWritable, true, ".", "cache", "file")
	expect("there", "cache", CheckWritable, true, ".", "cache", "file")
	expect("there", "cache", MakeWritable, true, ".", "cache", "file")
	if err := CheckWritable(filepath.Join(dir, "missing", "cache")); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("without a parent: %v", err)
	}
}
