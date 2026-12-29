// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package safefs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const (
	// walkBatch is the number of names Walk reads from a directory at once.
	walkBatch = 64
	// maxWalkPath bounds the length of the paths that Walk builds.
	maxWalkPath = 4096
	// maxWalkDepth bounds the levels below the start entry that Walk opens.
	// Each open level holds two descriptors, so a walk holds about 512.
	// ponytail: entries below the limit are not visited. To visit them, close
	// each parent before the descent and open it again after it.
	maxWalkDepth = 256
	// maxHeldNames bounds the names that all open directories remember.
	// ponytail: above the limit, Walk can visit a repeated name again. To
	// stop that, walk in name order as WalkSorted does.
	maxHeldNames = 32768
)

// WalkFunc is called for each entry that Walk visits. dir is a root for the
// directory that holds the entry and name is the entry's name in dir. path is
// the path of the root that Walk got, joined with the names below it. info is
// the entry's Lstat result. fn must modify the entry only through dir, which
// stays inside its directory.
type WalkFunc func(dir *os.Root, name, path string, info fs.FileInfo) error

// SkippedError reports file system errors below the start entry.
type SkippedError struct {
	Count int
	First error
}

func (e *SkippedError) Error() string {
	return fmt.Sprintf("skipped %d entries, first: %v", e.Count, e.First)
}

func (e *SkippedError) Unwrap() error { return e.First }

type walker struct {
	fn      WalkFunc
	start   string
	skipped SkippedError
	// held is the number of names that all open directories remember.
	held int
}

// first reports whether name is not in seen, and adds it. It adds no name
// when the walk holds maxHeldNames names.
func (w *walker) first(seen map[string]struct{}, name string) bool {
	if _, ok := seen[name]; ok {
		return false
	}
	if w.held < maxHeldNames {
		seen[name] = struct{}{}
		w.held++
	}
	return true
}

func (w *walker) record(path string, err error) error {
	if path == w.start {
		return err
	}
	w.skipped.Count++
	if w.skipped.First == nil {
		w.skipped.First = err
	}
	return nil
}

// Walk calls fn for name in dir and for everything below it, parents first,
// in directory order. It is for trees that a less trusted process can write.
//
// Walk opens each directory relative to its parent with O_DIRECTORY and
// O_NOFOLLOW, and only if it is the same inode that
// Lstat reported. An entry that was replaced since then, by a symlink, a FIFO
// or another file, is skipped. Walk follows no symlink below dir. Walk reads
// each directory in batches of 64 names, so a directory with many entries does
// not take much memory. Walk skips an entry that is gone.
//
// Walk calls fn at most one time for each name in a directory, also when the
// directory stream repeats the name. It does not visit an entry that is gone
// and then comes back. Walk remembers at most 32768 names in the open
// directories. Above that limit, it can visit a repeated name again.
//
// A path longer than 4096 bytes is an error. Walk calls fn for a directory that
// is 256 levels below the start entry, but does not open it. That is also an
// error.
//
// fn can return fs.SkipDir like an fs.WalkDirFunc does. Any other error from
// fn stops the walk. A file system error at the start entry also stops it.
// For errors below that entry, Walk continues and returns a SkippedError.
func Walk(dir *os.Root, name string, fn WalkFunc) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	w := walker{fn: fn, start: filepath.Join(dir.Name(), name)}
	err = w.walk(dir, d, name, w.start, 0)
	if err != nil && !errors.Is(err, fs.SkipDir) {
		return err
	}
	if w.skipped.Count != 0 {
		return &w.skipped
	}
	return nil
}

// walk visits name in dir. parent is dir opened as a file. depth is the number
// of levels between name and the start entry.
func (w *walker) walk(dir *os.Root, parent *os.File, name, path string, depth int) error {
	if len(path) > maxWalkPath {
		return w.record(path, fmt.Errorf("%s: path is longer than %d bytes", path[:64], maxWalkPath))
	}
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return w.record(path, err)
	}
	err = w.fn(dir, name, path, info)
	if errors.Is(err, fs.SkipDir) && info.IsDir() {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	if depth == maxWalkDepth {
		// The path has at least two bytes per level, so it has 64 bytes.
		return w.record(path, fmt.Errorf("%s: directory is %d levels below the start", path[:64], maxWalkDepth))
	}
	// fn or the actor can replace name here.
	child, f, err := openDir(dir, parent, name, path, info)
	if err != nil {
		return w.record(path, err)
	}
	if child == nil {
		return nil
	}
	defer f.Close()
	defer child.Close()
	seen := map[string]struct{}{}
	defer func() { w.held -= len(seen) }()
	for {
		names, err := f.Readdirnames(walkBatch)
		for _, n := range names {
			if !w.first(seen, n) {
				continue
			}
			if err := w.walk(child, f, n, filepath.Join(path, n), depth+1); err != nil {
				// SkipDir from a file skips the rest of its directory.
				if errors.Is(err, fs.SkipDir) {
					return nil
				}
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return w.record(path, err)
		}
	}
}

// openDir opens the directory name in dir as a root and as a file. parent is
// dir opened as a file. path is the path for errors. info is the Lstat result
// for name. It opens name without a symlink or a blocking open, and compares
// the inode with the one that Lstat saw. It returns no directory and no error
// if the entry is gone or replaced. The caller closes both results.
func openDir(dir *os.Root, parent *os.File, name, path string, info fs.FileInfo) (*os.Root, *os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		switch err {
		case unix.ENOENT, unix.ENOTDIR, unix.ELOOP:
			return nil, nil, nil
		}
		return nil, nil, &fs.PathError{Op: "openat", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	child, err := checkedRoot(dir, name, f, info)
	if child == nil {
		f.Close()
		return nil, nil, err
	}
	return child, f, nil
}

// checkedRoot returns a root for f if f and name in dir are still the
// directory in info.
func checkedRoot(dir *os.Root, name string, f *os.File, info fs.FileInfo) (*os.Root, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// Some kernels, gVisor among them, follow a symlink to a directory
	// despite O_NOFOLLOW with O_DIRECTORY. Lstat tells a symlink to the
	// directory from the directory.
	cur, err := dir.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !os.SameFile(info, st) || !os.SameFile(st, cur) {
		return nil, nil
	}
	return childRoot(dir, name, f, st)
}
