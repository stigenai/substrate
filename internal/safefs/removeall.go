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
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// maxRemoveDepth bounds the levels below the start entry that RemoveAll opens.
// Each open level holds two descriptors.
const maxRemoveDepth = 64

// RemoveAll removes name in dir and everything below it. It is for trees that
// a less trusted process can write. name is one path element, and "." is an
// error. dir refuses "..". A missing entry is not an error.
//
// RemoveAll follows no symlink. It makes each directory owner-writable before
// it removes the contents. It holds about 130 descriptors at most, for a tree
// of any depth: it moves a directory that is 64 levels below the start entry
// into the start directory and removes it from there. If an entry cannot be
// removed, RemoveAll tries the others and returns the first error. A moved
// directory can then stay in the start directory until the next call.
func RemoveAll(dir *os.Root, name string) error {
	if name == "." || strings.ContainsRune(name, os.PathSeparator) {
		return &fs.PathError{Op: "RemoveAll", Path: name, Err: unix.EINVAL}
	}
	parent, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	return remove(dir, parent, nil, name, 0)
}

// remove removes name in dir. parent is dir opened as a file. top is the start
// directory, or nil if name is the start entry. depth is the number of levels
// between name and the start entry.
func remove(dir *os.Root, parent, top *os.File, name string, depth int) error {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return removeEntry(dir, name)
	}
	return removeDir(dir, parent, top, name, info, depth)
}

// removeDir removes the directory name in dir and everything below it. info is
// the Lstat result for name. The other arguments are those of remove.
func removeDir(dir *os.Root, parent, top *os.File, name string, info fs.FileInfo, depth int) error {
	// Best effort: the open, the move or the removal reports the failure. A
	// move changes "..", so it needs write permission on the directory.
	_ = dir.Chmod(name, 0o700)
	if depth == maxRemoveDepth {
		// The move follows no symlink.
		err := unix.Renameat(int(parent.Fd()), name, int(top.Fd()), rand.Text())
		if err != nil && err != unix.ENOENT {
			return &fs.PathError{Op: "renameat", Path: name, Err: err}
		}
		return nil
	}
	child, f, err := openDir(dir, parent, name, name, info)
	if err != nil {
		return err
	}
	if child == nil {
		return fmt.Errorf("%s: was replaced while it was opened", name)
	}
	defer f.Close()
	defer child.Close()
	if top == nil {
		top = f
	}
	if err := removeContents(child, f, top, depth+1); err != nil {
		return err
	}
	return removeEntry(dir, name)
}

// removeContents removes the entries of dir. f is dir opened as a file. depth
// is the number of levels between the entries and the start entry.
func removeContents(dir *os.Root, f, top *os.File, depth int) error {
	var first error
	for {
		found := false
		for {
			names, err := f.Readdirnames(walkBatch)
			for _, n := range names {
				found = true
				first = cmp.Or(first, remove(dir, f, top, n, depth))
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return cmp.Or(first, err)
			}
		}
		if first != nil || !found {
			return first
		}
		// Read again for the directories that were moved here, and for
		// entries that a read of a changing directory can miss.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
}

func removeEntry(dir *os.Root, name string) error {
	if err := dir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
