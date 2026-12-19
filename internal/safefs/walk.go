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
	"syscall"
)

const (
	// walkBatch is the number of names Walk reads from a directory at once.
	walkBatch = 64
	// maxWalkPath bounds the depth of the walk, and so its open descriptors.
	maxWalkPath = 4096
)

// WalkFunc is called for each entry that Walk visits. dir is a root for the
// directory that holds the entry and name is the entry's name in dir. path is
// the entry's path for messages, and info is its Lstat result. fn can modify
// the entry only through dir, which stays inside its directory.
type WalkFunc func(dir *os.Root, name, path string, info fs.FileInfo) error

// Walk calls fn for name in dir and for everything below it, parents first,
// in directory order. It is for trees that a less trusted process can write.
//
// Walk opens each directory relative to its parent, and only if it is the
// same inode that Lstat reported. An entry that was replaced since then,
// including by a symlink, is skipped, and Walk never follows a symlink. Walk
// reads each directory in batches of 64 names, so a directory with many
// entries does not take much memory. A path longer than 4096 bytes is an
// error. An entry that is gone is skipped.
//
// fn can return fs.SkipDir like an fs.WalkDirFunc does. Any other error from
// fn or from the file system stops the walk and is returned.
func Walk(dir *os.Root, name string, fn WalkFunc) error {
	err := walk(dir, name, filepath.Join(dir.Name(), name), fn)
	if errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

func walk(dir *os.Root, name, path string, fn WalkFunc) error {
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
	// fn or the actor can replace name here. Root.OpenRoot follows a symlink
	// inside dir, so compare the inode with the one that Lstat saw.
	child, err := dir.OpenRoot(name)
	if err != nil {
		if gone(dir, name, info) {
			return nil
		}
		return err
	}
	defer child.Close()
	st, err := child.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, st) {
		return nil
	}
	f, err := child.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		names, err := f.Readdirnames(walkBatch)
		for _, n := range names {
			if err := walk(child, n, filepath.Join(path, n), fn); err != nil {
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

// gone reports whether name is no longer the directory that info describes,
// or is a symlink, so an OpenRoot error for it is not a fault.
func gone(dir *os.Root, name string, info fs.FileInfo) bool {
	cur, err := dir.Lstat(name)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	return !cur.IsDir() || !os.SameFile(info, cur)
}
