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
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// chmodOwner sets mode 0700 on name in parent, if name is still the directory
// in info. O_PATH opens a directory of any mode, and /proc/self/fd changes
// only the inode that the check saw. It is best effort: the caller's next
// operation reports the failure.
func chmodOwner(parent *os.File, name string, info fs.FileInfo) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	if st, err := f.Stat(); err == nil && os.SameFile(info, st) {
		_ = os.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), 0o700)
	}
}

// childRoot returns a root for the directory that f names.
//
// ponytail: os.Root has no constructor from a descriptor. /proc/self/fd
// names the checked directory on Linux. Use a Root from a descriptor if the
// standard library adds one.
func childRoot(_ *os.Root, _ string, f *os.File, _ fs.FileInfo) (*os.Root, error) {
	return os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}
