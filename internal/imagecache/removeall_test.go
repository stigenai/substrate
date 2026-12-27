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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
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
	for _, path := range []string{"absent", "absent/child"} {
		if err := RemoveAllWritable(filepath.Join(t.TempDir(), path)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoveAllWritableParentNotDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAllWritable(filepath.Join(file, "child")); err == nil {
		t.Fatal("RemoveAllWritable() = nil, want an error")
	}
}

func TestRemoveAllWritableReturnsError(t *testing.T) {
	// The name is longer than NAME_MAX.
	path := filepath.Join(t.TempDir(), strings.Repeat("n", 300))
	if err := RemoveAllWritable(path); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Fatalf("RemoveAllWritable() = %v, want ENAMETOOLONG", err)
	}
}

func TestRemoveAllWritableTrailingSlash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAllWritable(path + "/"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("path still exists: %v", err)
	}
}

// makeDeepTree makes a chain of 1500 directories at path, with a file at the
// bottom. It then limits the process to 256 descriptors, which os.RemoveAll
// cannot remove the chain with. Its callers must not call t.Parallel.
func makeDeepTree(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	// Make one level at a time, so no path is longer than PATH_MAX.
	for range 1500 {
		if err := dir.Mkdir("d", 0o755); err != nil {
			t.Fatal(err)
		}
		child, err := dir.OpenRoot("d")
		if err != nil {
			t.Fatal(err)
		}
		dir.Close()
		dir = child
	}
	if err := dir.WriteFile("bottom", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir.Close()

	var old unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	low := old
	low.Cur = 256
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &old); err != nil {
			t.Error(err)
		}
	})
}

func openFiles(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestRemoveAllWritableDeepTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tree")
	makeDeepTree(t, path)
	before := openFiles(t)
	if err := RemoveAllWritable(path); err != nil {
		t.Fatal(err)
	}
	if after := openFiles(t); after != before {
		t.Errorf("open descriptors: %d before, %d after", before, after)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("path still exists: %v", err)
	}
}
