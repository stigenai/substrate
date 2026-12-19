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
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveAllWritableSymlinks(t *testing.T) {
	// outside holds a read-only dir that a followed symlink would chmod.
	newOutside := func(t *testing.T) string {
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.Mkdir(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outside, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(outside, 0o755) })
		return outside
	}
	tests := []struct {
		name  string
		build func(t *testing.T, path, outside string)
	}{
		{"symlink inside the tree", func(t *testing.T, path, outside string) {
			if err := os.MkdirAll(filepath.Join(path, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(path, "d", "l")); err != nil {
				t.Fatal(err)
			}
		}},
		{"path is a symlink", func(t *testing.T, path, outside string) {
			if err := os.Symlink(outside, path); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outside := newOutside(t)
			path := filepath.Join(t.TempDir(), "tree")
			tc.build(t, path, outside)
			if err := RemoveAllWritable(path); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("path still exists: %v", err)
			}
			fi, err := os.Stat(outside)
			if err != nil || fi.Mode().Perm() != 0o555 {
				t.Fatalf("outside dir changed: %v %v", fi, err)
			}
			if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRemoveAllWritableMissing(t *testing.T) {
	if err := RemoveAllWritable(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatal(err)
	}
}
