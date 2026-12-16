package cache

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ethiner/gomutator/internal/identity"
)

type linkKind struct {
	name string
	dir  func(t *testing.T, link, target string)
	file func(t *testing.T, link, target string) // nil means no links to files are created
}

// linkKinds lists the kinds of links that the HashDir tests create. Windows junctions can only
// point to directories, and symbolic links require a privilege on Windows (skipped if they cannot
// be created).
var linkKinds = []linkKind{
	{"junction", junction, nil},
	{"symlink", symlink, symlink},
}

func junction(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junctions exist only on Windows")
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("could not create a junction: %v\n%s", err, out)
	}
}

func symlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("could not create a symbolic link (requires a privilege): %v", err)
		}
		t.Fatal(err)
	}
}

// linkTree creates the following tree under root and returns the path of testdata. If dangling is
// true, it also adds a link that cannot be followed.
//
//	root/out/o.txt                 file in a directory outside testdata
//	root/file.txt                  file outside testdata
//	root/td/real/f.txt
//	root/td/in    -> root/td/real  directory inside testdata
//	root/td/out   -> root/out      directory outside testdata
//	root/td/loop  -> root/td       ancestor (loop)
//	root/td/real/back -> root/td   ancestor (loop; with two, exponential unless cut)
//	root/td/f.txt -> root/file.txt  file (only for the kinds that can link to files)
//	root/td/dead  -> root/nowhere  cannot be followed (only if dangling)
func linkTree(t *testing.T, k linkKind, root string, dangling bool) string {
	t.Helper()
	td := filepath.Join(root, "td")
	writeFile(t, filepath.Join(root, "out", "o.txt"), "1")
	writeFile(t, filepath.Join(root, "file.txt"), "1")
	writeFile(t, filepath.Join(td, "real", "f.txt"), "1")
	k.dir(t, filepath.Join(td, "in"), filepath.Join(td, "real"))
	k.dir(t, filepath.Join(td, "out"), filepath.Join(root, "out"))
	k.dir(t, filepath.Join(td, "loop"), td)
	k.dir(t, filepath.Join(td, "real", "back"), td)
	if k.file != nil {
		k.file(t, filepath.Join(td, "f.txt"), filepath.Join(root, "file.txt"))
	}
	if dangling {
		k.dir(t, filepath.Join(td, "dead"), filepath.Join(root, "nowhere"))
	}
	return td
}

// TestHashDirLinks checks that HashDir does not fail on links in testdata (junctions and symbolic
// links), and that changing a link target (including one outside testdata) changes the hash. Loops
// are cut, and a link that cannot be followed is recorded as a link. The target path of a followed
// link is not part of the hash, so trees of the same shape have the same hash even in different
// places.
func TestHashDirLinks(t *testing.T) {
	for _, k := range linkKinds {
		t.Run(k.name, func(t *testing.T) {
			root := t.TempDir()
			td := linkTree(t, k, root, true)
			before, err := HashDir(td)
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			changes := []string{filepath.Join("out", "o.txt")}
			if k.file != nil {
				changes = append(changes, "file.txt")
			}
			for _, f := range changes {
				writeFile(t, filepath.Join(root, f), "2")
				after, err := HashDir(td)
				if err != nil {
					t.Fatalf("HashDir: %v", err)
				}
				if after == before {
					t.Errorf("changing the link target %s outside testdata did not change the hash", f)
				}
				before = after
			}

			// The target of a link that cannot be followed is recorded, so use trees without one to
			// check that the location does not matter.
			a, err := HashDir(linkTree(t, k, t.TempDir(), false))
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			b, err := HashDir(linkTree(t, k, t.TempDir(), false))
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			if a != b {
				t.Error("trees of the same shape have different hashes in different places")
			}
		})
	}
}

// TestHashDirNestedLinks checks that in nested directories that each contain a link to themselves,
// the links are not followed but cut as "the ancestor 1 level up". If ordinary directories were not
// counted as ancestors, a link would be cut only after going around once, and the amount of work
// would grow exponentially with the depth (with Windows junctions at depth 16, it read about
// 130,000 directories and took several minutes). On Linux even depth 16 finishes quickly, so this
// checks the hashed values instead of the time.
func TestHashDirNestedLinks(t *testing.T) {
	for _, k := range linkKinds {
		t.Run(k.name, func(t *testing.T) {
			td := filepath.Join(t.TempDir(), "td")
			d0 := filepath.Join(td, "d0")
			d1 := filepath.Join(d0, "d1")
			writeFile(t, filepath.Join(d0, "f.txt"), "0")
			writeFile(t, filepath.Join(d1, "f.txt"), "1")
			k.dir(t, filepath.Join(d0, "self"), d0)
			k.dir(t, filepath.Join(d1, "self"), d1)
			got, err := HashDir(td)
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			want := identity.Hash(
				"d0/d1/f.txt", identity.Hash("1"), "d0/d1/self", "loop 1",
				"d0/f.txt", identity.Hash("0"), "d0/self", "loop 1")
			if got != want {
				t.Error("a link to its own directory is not cut as the ancestor 1 level up")
			}
		})
	}
}
