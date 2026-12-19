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
	// maxWalkPath bounds the depth of the walk. A level uses a path of at
	// least two bytes and two descriptors, so a walk holds about 4096
	// descriptors at most.
	maxWalkPath = 4096
)

// WalkFunc is called for each entry that Walk visits. dir is a root for the
// directory that holds the entry and name is the entry's name in dir. path is
// the path of the root that Walk got, joined with the names below it. info is
// the entry's Lstat result. fn can modify the entry only through dir, which
// stays inside its directory.
type WalkFunc func(dir *os.Root, name, path string, info fs.FileInfo) error

// Walk calls fn for name in dir and for everything below it, parents first,
// in directory order. It is for trees that a less trusted process can write.
//
// Walk opens each directory relative to its parent with O_DIRECTORY and
// O_NOFOLLOW, and only if it is the same inode that Lstat reported. An entry that was replaced since then, by a symlink, a FIFO or
// another file, is skipped. Walk follows no symlink below dir, so it visits
// each path one time. Walk reads each directory in batches of 64 names, so a
// directory with many entries does not take much memory. A path longer than
// 4096 bytes is an error. An entry that is gone is skipped.
//
// fn can return fs.SkipDir like an fs.WalkDirFunc does. Any other error from
// fn or from the file system stops the walk and is returned.
func Walk(dir *os.Root, name string, fn WalkFunc) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	err = walk(dir, d, name, filepath.Join(dir.Name(), name), fn)
	if errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

// walk visits name in dir. parent is dir opened as a file.
func walk(dir *os.Root, parent *os.File, name, path string, fn WalkFunc) error {
	if len(path) > maxWalkPath {
		return fmt.Errorf("%s: path is longer than %d bytes", path[:64], maxWalkPath)
	}
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = fn(dir, name, path, info)
	if errors.Is(err, fs.SkipDir) && info.IsDir() {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	// fn or the actor can replace name here, so open it without a symlink
	// or a blocking open, and compare the inode with the one that Lstat saw.
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		switch err {
		case unix.ENOENT, unix.ENOTDIR:
			return nil
		}
		return &fs.PathError{Op: "openat", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	// Some kernels, gVisor among them, follow a symlink to a directory
	// despite O_NOFOLLOW with O_DIRECTORY. Lstat tells a symlink to the
	// directory from the directory.
	cur, err := dir.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !os.SameFile(info, st) || !os.SameFile(st, cur) {
		return nil
	}
	// ponytail: os.Root has no constructor from a descriptor. /proc/self/fd
	// names the checked directory on Linux, where atelet runs. Use a Root
	// from a descriptor if the standard library adds one.
	child, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return err
	}
	defer child.Close()
	for {
		names, err := f.Readdirnames(walkBatch)
		for _, n := range names {
			if err := walk(child, f, n, filepath.Join(path, n), fn); err != nil {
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
			return err
		}
	}
}
