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

//go:build !linux

package safefs

import (
	"errors"
	"io/fs"
	"os"
)

// childRoot returns a root for name in dir. It returns nil if that directory
// is not st. There is no /proc here, so the comparison catches a swap after
// the checks. It does not prevent one.
func childRoot(dir *os.Root, name string, _ *os.File, st fs.FileInfo) (*os.Root, error) {
	child, err := dir.OpenRoot(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cur, err := child.Stat(".")
	if err != nil {
		child.Close()
		return nil, err
	}
	if !os.SameFile(st, cur) {
		child.Close()
		return nil, nil
	}
	return child, nil
}
