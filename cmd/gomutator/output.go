package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// outputTarget says how the file of --output is written.
type outputTarget struct {
	path string // of the file itself, if --output is a symbolic link to it
	// inPlace means that path cannot be replaced by another file, because it is something like /dev/stdout or a
	// named pipe.
	inPlace bool
	old     fs.FileInfo // of the file to replace; nil if there is none
}

// findOutput returns the target for the value path of --output, or an error if it cannot be a file.
func findOutput(path string) (outputTarget, error) {
	fi, statErr := os.Stat(path)
	if statErr == nil {
		switch {
		case fi.IsDir():
			return outputTarget{}, fmt.Errorf("%s is a directory", path)
		case !fi.Mode().IsRegular():
			return outputTarget{path: path, inPlace: true}, nil
		}
	}
	path, err := followLinks(path)
	if err != nil {
		return outputTarget{}, err
	}
	dir := filepath.Dir(path)
	switch di, err := os.Stat(dir); {
	case errors.Is(err, fs.ErrNotExist):
		return outputTarget{}, fmt.Errorf("the directory %s does not exist", dir)
	case err != nil:
		return outputTarget{}, err
	case !di.IsDir():
		return outputTarget{}, fmt.Errorf("%s is not a directory", dir)
	}
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return outputTarget{}, statErr
	}
	return outputTarget{path: path, old: fi}, nil
}

// followLinks returns the path of the file that path is a symbolic link to, or path if it is none, so that the
// file is replaced and not the link. Unlike with filepath.EvalSymlinks, the file does not have to exist.
func followLinks(path string) (string, error) {
	for range 255 {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			return path, nil //nolint:nilerr // the caller looks at the file and its directory
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			// A .. in target is relative to where the directory really is.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			target = filepath.Join(dir, target)
		}
		path = target
	}
	return "", fmt.Errorf("too many symbolic links: %s", path)
}

// checkOutput returns an error if writeOutput could not write to path, so that this is known before the mutants
// are evaluated and not after. An existing file is not changed.
func checkOutput(path string) error {
	t, err := findOutput(path)
	if err != nil || t.inPlace {
		return err
	}
	if t.old != nil {
		// The file may be read-only although its directory is not.
		f, err := os.OpenFile(t.path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		f.Close()
	}
	dir := filepath.Dir(t.path)
	f, err := os.CreateTemp(dir, ".gomutator-*.tmp")
	if err != nil {
		return fmt.Errorf("cannot create files in %s: %w", dir, err)
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

// writeOutput writes data to path. It writes to a temporary file in the same directory and renames it, so that
// path never has only a part of the results, and keeps its old contents if they cannot be written.
func writeOutput(path string, data []byte) error {
	t, err := findOutput(path)
	if err != nil {
		return err
	}
	if t.inPlace {
		return os.WriteFile(t.path, data, 0o644)
	}
	tmp, err := writeTemp(t, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, t.path); err != nil {
		os.Remove(tmp)
		// On Windows, a file that another program has open cannot be replaced, but often it can be written to.
		// The same goes for a file that is mounted on its own into a container.
		return os.WriteFile(t.path, data, 0o644)
	}
	return nil
}

// writeTemp writes data to a new file next to t.path and returns its path. Its permissions are those of the file
// to replace, or else those of any new file. (os.CreateTemp would create one that only the user can read.)
func writeTemp(t outputTarget, data []byte) (string, error) {
	tmp := filepath.Join(filepath.Dir(t.path), fmt.Sprintf(".gomutator-%016x.tmp", rand.Uint64()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if t.old != nil {
		err = os.Chmod(tmp, t.old.Mode().Perm())
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}
