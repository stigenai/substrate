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
	"errors"
	"fmt"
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
// The tree can be one that an actor wrote. safefs.RemoveAll follows no symlink
// and holds a limited number of descriptors at any depth.
func RemoveAllWritable(path string) error {
	// Without Clean, a trailing slash makes Dir return the tree itself.
	path = filepath.Clean(path)
	parent, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := safefs.RemoveAll(parent, filepath.Base(path)); err != nil {
		return fmt.Errorf("while removing %s: %w", path, err)
	}
	return nil
}
