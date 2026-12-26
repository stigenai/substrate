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
	"path"
	"slices"

	"golang.org/x/sys/unix"
)

// sortedNames is the number of names kept for one directory. Each next group
// requires another pass over the directory.
//
// ponytail: the limit applies per level. Use a shared budget if deep trees
// with large directories use too much memory.
const sortedNames = 32768

// WalkSorted visits "." first, then each directory in byte order, parents first.
// It limits the names held per level and closes each directory before descent.
// A missing entry or a directory with a different inode at open returns an error.
// fn can return fs.SkipDir for a directory. Any other error stops the walk.
func WalkSorted(root *os.Root, fn func(string, fs.FileInfo) error) error {
	return walkSorted(root, ".", sortedNames, fn)
}

func walkSorted(root *os.Root, rel string, limit int, fn func(string, fs.FileInfo) error) error {
	info, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if err := fn(rel, info); err != nil || !info.IsDir() {
		if info.IsDir() && errors.Is(err, fs.SkipDir) {
			return nil
		}
		return err
	}
	for after, more := "", true; more; {
		var names []string
		names, more, err = nextNames(root, rel, info, after, limit)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := walkSorted(root, path.Join(rel, name), limit, fn); err != nil {
				return err
			}
			after = name
		}
	}
	return nil
}

func nextNames(root *os.Root, rel string, info fs.FileInfo, after string, limit int) (names []string, more bool, err error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !os.SameFile(info, st) {
		return nil, false, fmt.Errorf("%s: directory was replaced during the walk", f.Name())
	}
	trim := func() {
		slices.Sort(names)
		if len(names) > limit {
			clear(names[limit:])
			names, more = names[:limit], true
		}
	}
	for {
		batch, err := f.Readdirnames(1024)
		for _, name := range batch {
			if name > after {
				names = append(names, name)
			}
		}
		if errors.Is(err, io.EOF) {
			trim()
			return names, more, nil
		}
		if err != nil {
			return nil, false, err
		}
		if len(names) >= 2*limit {
			trim()
		}
	}
}
