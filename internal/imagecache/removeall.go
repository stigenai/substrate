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

package imagecache

import (
	"io/fs"
	"os"
	"path/filepath"

	"go.ate.dev/substrate/internal/safefs"
)

// RemoveAllWritable removes path and everything under it, first making every
// directory owner-writable so its children can be unlinked. Unpacked image
// trees keep the image's (possibly read-only) directory modes, which plain
// root without CAP_DAC_OVERRIDE cannot remove: os.RemoveAll alone fails there
// with EACCES. They also keep the image's owners, so removing them takes the
// capabilities manifests/ate-install/atelet.yaml grants atelet. An
// unprivileged caller owns every entry it unpacked.
//
// The tree can be one that an actor wrote, so the walk never follows a
// symlink, and each chmod stays inside the directory that holds the entry.
func RemoveAllWritable(path string) error {
	// Make dirs traversable/writable top-down (Walk calls fn for a directory
	// before reading it, so chmod here lets the walk descend into otherwise-
	// unreadable dirs). Best-effort: ignore errors and let os.RemoveAll surface
	// real ones.
	if parent, err := os.OpenRoot(filepath.Dir(path)); err == nil {
		_ = safefs.Walk(parent, filepath.Base(path), func(dir *os.Root, name, _ string, info fs.FileInfo) error {
			if info.IsDir() {
				_ = dir.Chmod(name, 0o700)
			}
			return nil
		})
		parent.Close()
	}
	return os.RemoveAll(path)
}
