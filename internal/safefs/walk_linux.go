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
)

// childRoot returns a root for the directory that f names.
//
// ponytail: os.Root has no constructor from a descriptor. /proc/self/fd
// names the checked directory on Linux. Use a Root from a descriptor if the
// standard library adds one.
func childRoot(_ *os.Root, _ string, f *os.File, _ fs.FileInfo) (*os.Root, error) {
	return os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}
