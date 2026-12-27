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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// lowerFileLimit sets the soft descriptor limit of the process. Its callers
// must not call t.Parallel.
func lowerFileLimit(t *testing.T, n uint64) {
	t.Helper()
	var old unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	low := old
	low.Cur = n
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

func openRoot(t *testing.T, path string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

// makeChain makes the directory "tree" in path with levels directories below
// it, each in the one above, and a file at the bottom. Each level also gets
// files more files. visit, if set, gets each level before the descent.
func makeChain(t *testing.T, path string, levels int, name string, files int, visit func(level int, dir *os.Root)) {
	t.Helper()
	dir, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	// A chain can be longer than PATH_MAX, so make it one level at a time.
	next := "tree"
	for level := 0; level <= levels; level++ {
		if err := dir.Mkdir(next, 0o755); err != nil {
			t.Fatal(err)
		}
		child, err := dir.OpenRoot(next)
		if err != nil {
			t.Fatal(err)
		}
		dir.Close()
		dir, next = child, name
		for i := range files {
			if err := dir.WriteFile("f"+strconv.Itoa(i), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if visit != nil {
			visit(level, dir)
		}
	}
	if err := dir.WriteFile("bottom", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir.Close()
}

func assertEmpty(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%d entries are left in %s, first: %s", len(entries), path, entries[0].Name())
	}
}

func TestRemoveAllDeepTree(t *testing.T) {
	tests := []struct {
		name   string
		levels int
		entry  string
		// wide lists the levels that hold more than one batch of files.
		wide []int
	}{
		{name: "1500 levels", levels: 1500, entry: "d"},
		{name: "path longer than 4096 bytes", levels: 1500, entry: strings.Repeat("d", 200)},
		{name: "more than one batch of siblings", levels: maxRemoveDepth + 2, entry: "d", wide: []int{1, maxRemoveDepth}},
		{name: "one level above the depth limit", levels: maxRemoveDepth - 1, entry: "d"},
		{name: "at the depth limit", levels: maxRemoveDepth, entry: "d"},
		{name: "one level below the depth limit", levels: maxRemoveDepth + 1, entry: "d"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir()
			makeChain(t, path, tc.levels, tc.entry, 0, func(level int, dir *os.Root) {
				if !slices.Contains(tc.wide, level) {
					return
				}
				for i := range 2 * walkBatch {
					if err := dir.WriteFile("f"+strconv.Itoa(i), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			})
			root := openRoot(t, path)
			lowerFileLimit(t, 256)
			before := openFiles(t)
			if err := RemoveAll(root, "tree"); err != nil {
				t.Fatal(err)
			}
			if after := openFiles(t); after != before {
				t.Errorf("open descriptors: %d before, %d after", before, after)
			}
			assertEmpty(t, path)
		})
	}
}

func TestRemoveAllStaysInTree(t *testing.T) {
	// outside holds a read-only dir that a followed symlink would chmod.
	newOutside := func(t *testing.T) string {
		outside := filepath.Join(t.TempDir(), "outside")
		mustWrite(t, filepath.Join(outside, "keep"))
		if err := os.Chmod(outside, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(outside, 0o755) })
		return outside
	}
	symlink := func(t *testing.T, target, path string) {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		build func(t *testing.T, path, outside string)
	}{
		{"start entry is a symlink to an outside dir", func(t *testing.T, path, outside string) {
			symlink(t, outside, filepath.Join(path, "tree"))
		}},
		{"symlink in the tree", func(t *testing.T, path, outside string) {
			mustWrite(t, filepath.Join(path, "tree", "d", "f"))
			symlink(t, outside, filepath.Join(path, "tree", "d", "l"))
		}},
		{"symlink below the depth limit", func(t *testing.T, path, outside string) {
			makeChain(t, path, maxRemoveDepth+2, "d", 0, func(level int, dir *os.Root) {
				if level == maxRemoveDepth+1 {
					if err := dir.Symlink(outside, "l"); err != nil {
						t.Fatal(err)
					}
				}
			})
		}},
		{"regular file", func(t *testing.T, path, _ string) {
			mustWrite(t, filepath.Join(path, "tree"))
		}},
		{"FIFO", func(t *testing.T, path, _ string) {
			if err := unix.Mkfifo(filepath.Join(path, "tree"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"empty directory", func(t *testing.T, path, _ string) {
			if err := os.Mkdir(filepath.Join(path, "tree"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing start entry", func(*testing.T, string, string) {}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outside := newOutside(t)
			path := t.TempDir()
			tc.build(t, path, outside)
			if err := RemoveAll(openRoot(t, path), "tree"); err != nil {
				t.Fatal(err)
			}
			assertEmpty(t, path)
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

func TestRemoveAllRefusesName(t *testing.T) {
	for _, name := range []string{".", "..", "a/b", "/", strings.Repeat("n", 300)} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir()
			mustWrite(t, filepath.Join(path, "a", "b"))
			if err := RemoveAll(openRoot(t, path), name); err == nil {
				t.Fatalf("RemoveAll(%q) = nil, want an error", name)
			}
			if _, err := os.Stat(filepath.Join(path, "a", "b")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRemoveAllUnwritableDirs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions, so this proves no chmod")
	}
	path := t.TempDir()
	var locked []func()
	makeChain(t, path, maxRemoveDepth+2, "d", 1, func(level int, dir *os.Root) {
		mode := fs.FileMode(0o500)
		if level%2 == 0 {
			mode = 0
		}
		f, err := dir.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		locked = append(locked, func() {
			if err := f.Chmod(mode); err != nil {
				t.Fatal(err)
			}
			f.Close()
		})
	})
	// Lock the directories after the chain is complete.
	for _, lock := range locked {
		lock()
	}
	if err := RemoveAll(openRoot(t, path), "tree"); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, path)
}

func TestRemoveContinuesAfterError(t *testing.T) {
	path := t.TempDir()
	tree := filepath.Join(path, "tree")
	// Entries on both sides of "d" and "e", in name order and in creation
	// order, so that the read removes some of them after an error.
	for _, n := range []string{"a0", "g0", "d/f", "a1", "g1", "e/f", "a2", "g2"} {
		mustWrite(t, filepath.Join(tree, n))
	}
	// The read order depends on the file system.
	f, err := os.Open(tree)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	order, err := f.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	first := order[slices.IndexFunc(order, func(n string) bool { return n == "d" || n == "e" })]
	root := openRoot(t, path)
	parent, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	// A closed start directory makes each move at the depth limit fail.
	top, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	top.Close()
	// "d" and "e" are at the depth limit.
	err = remove(root, parent, top, "tree", maxRemoveDepth-1)
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "renameat" || pathErr.Path != first {
		t.Fatalf("remove() = %v, want the renameat error of %q", err, first)
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != "d" || entries[1].Name() != "e" {
		t.Errorf("tree holds %v, want only d and e", entries)
	}
}

func TestOpenDirRefusesReplacedEntry(t *testing.T) {
	tests := []struct {
		name    string
		replace func(t *testing.T, path, outside string) error
	}{
		{"symlink to an outside dir", func(_ *testing.T, path, outside string) error {
			return os.Symlink(outside, path)
		}},
		{"symlink to a sibling", func(_ *testing.T, path, _ string) error {
			return os.Symlink("sibling", path)
		}},
		{"another directory", func(_ *testing.T, path, _ string) error {
			return os.Mkdir(path, 0o755)
		}},
		{"FIFO", func(_ *testing.T, path, _ string) error {
			return unix.Mkfifo(path, 0o600)
		}},
		{"missing", func(*testing.T, string, string) error { return nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outside, path := t.TempDir(), t.TempDir()
			for _, d := range []string{"d", "sibling"} {
				if err := os.Mkdir(filepath.Join(path, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			root := openRoot(t, path)
			parent, err := root.Open(".")
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			info, err := root.Lstat("d")
			if err != nil {
				t.Fatal(err)
			}
			// Keep the old directory, so that no new entry gets its inode.
			if err := os.Rename(filepath.Join(path, "d"), filepath.Join(path, "old")); err != nil {
				t.Fatal(err)
			}
			if err := tc.replace(t, filepath.Join(path, "d"), outside); err != nil {
				t.Fatal(err)
			}
			before := openFiles(t)
			child, f, err := openDir(root, parent, "d", "d", info)
			if child != nil || f != nil {
				child.Close()
				f.Close()
				t.Fatal("openDir() returned a directory")
			}
			if err != nil {
				t.Fatalf("openDir() = %v, want no error", err)
			}
			if after := openFiles(t); after != before {
				t.Errorf("open descriptors: %d before, %d after", before, after)
			}
		})
	}
}

// Some kernels open the target of a symlink, so the open file can be the
// directory that Lstat saw while the name is a symlink to it.
func TestCheckedRootRefusesSymlinkToSeenDir(t *testing.T) {
	path := t.TempDir()
	if err := os.Mkdir(filepath.Join(path, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, path)
	info, err := root.Lstat("d")
	if err != nil {
		t.Fatal(err)
	}
	f, err := root.Open("d")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(filepath.Join(path, "d"), filepath.Join(path, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("old", filepath.Join(path, "d")); err != nil {
		t.Fatal(err)
	}
	child, err := checkedRoot(root, "d", f, info)
	if child != nil {
		child.Close()
		t.Fatal("checkedRoot() returned a directory")
	}
	if err != nil {
		t.Fatalf("checkedRoot() = %v, want no error", err)
	}
}

// The actor can replace a directory between the Lstat and the open.
func TestRemoveDirKeepsReplacedDir(t *testing.T) {
	tests := []struct {
		name string
		// link makes the replacement a symlink to the directory.
		link bool
	}{
		{name: "another directory"},
		{name: "symlink to a sibling", link: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir()
			d := filepath.Join(path, "d")
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
			root := openRoot(t, path)
			parent, err := root.Open(".")
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			info, err := root.Lstat("d")
			if err != nil {
				t.Fatal(err)
			}
			// Keep the old directory, so that no new entry gets its inode.
			if err := os.Rename(d, filepath.Join(path, "old")); err != nil {
				t.Fatal(err)
			}
			other := d
			if tc.link {
				other = filepath.Join(path, "sibling")
				if err := os.Symlink("sibling", d); err != nil {
					t.Fatal(err)
				}
			}
			mustWrite(t, filepath.Join(other, "keep"))
			if err := os.Chmod(other, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(other, 0o755) })
			if err := removeDir(root, parent, nil, "d", info, 0); err == nil {
				t.Fatal("removeDir() = nil, want an error")
			}
			if _, err := os.Stat(filepath.Join(other, "keep")); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Stat(other); err != nil || fi.Mode().Perm() != 0o500 {
				t.Fatalf("replacement changed: %v %v", fi, err)
			}
		})
	}
}

func TestRemoveAllReturnsOpenErrors(t *testing.T) {
	path := t.TempDir()
	if err := os.Mkdir(filepath.Join(path, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, path)
	info, err := root.Lstat("d")
	if err != nil {
		t.Fatal(err)
	}
	closedRoot := openRoot(t, path)
	closedRoot.Close()
	if err := RemoveAll(closedRoot, "d"); err == nil {
		t.Error("RemoveAll() with a closed root = nil, want an error")
	}
	parent, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	parent.Close()
	if err := removeDir(root, parent, nil, "d", info, 0); !errors.Is(err, unix.EBADF) {
		t.Errorf("removeDir() with a closed parent = %v, want EBADF", err)
	}
}

func TestRemoveEntryReturnsError(t *testing.T) {
	path := t.TempDir()
	mustWrite(t, filepath.Join(path, "d", "f"))
	if err := removeEntry(openRoot(t, path), "d"); err == nil {
		t.Fatal("removeEntry() of a directory with a file = nil, want an error")
	}
}

// An entry can go away between the Lstat and the removal.
func TestRemoveEntryIgnoresMissing(t *testing.T) {
	if err := removeEntry(openRoot(t, t.TempDir()), "gone"); err != nil {
		t.Fatal(err)
	}
}

// An entry can go away between the Lstat and the move.
func TestRemoveDirIgnoresMissingAtDepthLimit(t *testing.T) {
	path := t.TempDir()
	d := filepath.Join(path, "d")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, path)
	parent, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	info, err := root.Lstat("d")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d); err != nil {
		t.Fatal(err)
	}
	if err := removeDir(root, parent, parent, "d", info, maxRemoveDepth); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveContentsReturnsReadError(t *testing.T) {
	root := openRoot(t, t.TempDir())
	f, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := removeContents(root, f, nil, 1); err == nil {
		t.Fatal("removeContents() = nil, want the read error")
	}
}

// A read of a changing directory can miss an entry, as this read does for the
// name that was read before the removal.
func TestRemoveContentsReadsAgain(t *testing.T) {
	path := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		mustWrite(t, filepath.Join(path, n))
	}
	root := openRoot(t, path)
	f, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != nil {
		t.Fatal(err)
	}
	if err := removeContents(root, f, nil, 1); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, path)
}
