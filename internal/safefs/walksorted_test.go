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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWalkSortedReplacedDir(t *testing.T) {
	for _, replacement := range []string{"outside", "sibling", "fifo", "directory"} {
		t.Run(replacement, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			mustWrite(t, filepath.Join(outside, "f"))
			mustWrite(t, filepath.Join(dir, "z/f"))
			name := filepath.Join(dir, "a")
			if err := os.Mkdir(name, 0o755); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			var got []string
			err = WalkSorted(root, func(rel string, _ fs.FileInfo) error {
				got = append(got, rel)
				if rel != "a" {
					return nil
				}
				if err := os.Rename(name, filepath.Join(dir, "old")); err != nil {
					t.Fatal(err)
				}
				var err error
				switch replacement {
				case "outside":
					err = os.Symlink(outside, name)
				case "sibling":
					err = os.Symlink("z", name)
				case "fifo":
					err = unix.Mkfifo(name, 0o600)
				case "directory":
					err = os.Mkdir(name, 0o755)
				}
				if err != nil {
					t.Fatal(err)
				}
				return nil
			})
			if err == nil || !slices.Equal(got, []string{".", "a"}) {
				t.Fatalf("walk visited %q, got error %v", got, err)
			}
		})
	}
}

func TestWalkSortedErrors(t *testing.T) {
	stop := errors.New("stop")
	for _, tc := range []struct {
		name                 string
		remove               string
		callbackErr, wantErr error
		want                 []string
	}{
		{"skip", "", fs.SkipDir, nil, []string{".", "a", "b", "b/f"}},
		{"stop", "", stop, stop, []string{".", "a"}},
		{"missing directory", "a", nil, fs.ErrNotExist, []string{".", "a"}},
		{"missing sibling", "b", nil, fs.ErrNotExist, []string{".", "a", "a/f"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "a/f"))
			mustWrite(t, filepath.Join(dir, "b/f"))
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			var got []string
			err = walkSorted(root, ".", 100, func(rel string, _ fs.FileInfo) error {
				got = append(got, rel)
				if rel != "a" {
					return nil
				}
				if tc.remove != "" {
					if err := os.RemoveAll(filepath.Join(dir, tc.remove)); err != nil {
						t.Fatal(err)
					}
				}
				return tc.callbackErr
			})
			if !errors.Is(err, tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Fatalf("walk visited %q, got error %v, want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestWalkSorted(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a/b/f", "a/g", "a-b", "a.d/x", "A", "\xff", "z/1", "z/2", "z/3", "z/4", "z/5"} {
		mustWrite(t, filepath.Join(dir, name))
	}
	if err := os.Symlink("a", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var want []string
	if err := fs.WalkDir(root.FS(), ".", func(name string, _ fs.DirEntry, err error) error {
		want = append(want, name)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 2, 3, 100} {
		var got []string
		err := walkSorted(root, ".", limit, func(name string, _ fs.FileInfo) error {
			got = append(got, name)
			return nil
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("limit %d: got %q, %v, want %q", limit, got, err, want)
		}
	}
}

func TestWalkSortedNonUTF8Dir(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "\xff/f"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var got []string
	err = WalkSorted(root, func(rel string, _ fs.FileInfo) error {
		got = append(got, rel)
		return nil
	})
	if want := []string{".", "\xff", "\xff/f"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("walk visited %q, got error %v, want %q", got, err, want)
	}
}

func TestNextNames(t *testing.T) {
	dir := t.TempDir()
	for i := range 200 {
		mustWrite(t, filepath.Join(dir, fmt.Sprintf("%03d", i)))
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	info, err := root.Lstat(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		after string
		want  []string
		more  bool
	}{
		{"100", []string{"101", "102", "103"}, true},
		{"196", []string{"197", "198", "199"}, false},
		{"198", []string{"199"}, false},
	} {
		got, more, err := nextNames(root, ".", info, tc.after, 3)
		if err != nil || !slices.Equal(got, tc.want) || more != tc.more {
			t.Errorf("after %s: got %q, %t, %v, want %q, %t", tc.after, got, more, err, tc.want, tc.more)
		}
	}
}
