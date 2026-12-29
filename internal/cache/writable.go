package cache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// MakeWritable creates the directory dir if it does not exist, and checks that files can be created in it.
func MakeWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return CheckWritable(dir)
}

// CheckWritable returns an error if MakeWritable would, but without creating dir. It finds out by creating
// something and removing it at once, because permission bits do not tell (ACLs, read-only file systems,
// sandboxes): a file in dir, or if there is no dir, a directory next to where it would be. The parent of dir has
// to exist.
func CheckWritable(dir string) error {
	const pattern = "check.*.tmp"
	var name string
	f, err := os.CreateTemp(dir, pattern)
	if err == nil {
		name = f.Name()
		f.Close()
	} else if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
		name, err = os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+"."+pattern)
	}
	if err != nil {
		return err
	}
	// Another program may have it open for a moment, such as a virus scanner. That says nothing about dir.
	_, _ = remove(name)
	return nil
}
