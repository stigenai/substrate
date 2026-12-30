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
	"strings"
	"syscall"
	"testing"
)

func TestWalkPreservesFirstError(t *testing.T) {
	w := walker{start: "."}
	first := errors.New("first child error")
	second := errors.New("second child error")
	if err := w.record("a", first); err != nil {
		t.Fatal(err)
	}
	if err := w.record("b", second); err != nil {
		t.Fatal(err)
	}
	if w.skipped.First != first {
		t.Fatalf("first skipped error = %v, want %v", w.skipped.First, first)
	}
}

func TestWalkerFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		held     int
		seen     []string
		want     []bool
		wantHeld int
	}{
		{name: "below the limit", held: maxHeldNames - 1, want: []bool{true, false}, wantHeld: maxHeldNames},
		{name: "at the limit", held: maxHeldNames, want: []bool{true, true}, wantHeld: maxHeldNames},
		{name: "known name at the limit", held: maxHeldNames, seen: []string{"a"}, want: []bool{false}, wantHeld: maxHeldNames},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := walker{held: tc.held}
			seen := map[string]struct{}{}
			for _, n := range tc.seen {
				seen[n] = struct{}{}
			}
			var got []bool
			for range tc.want {
				got = append(got, w.first(seen, "a"))
			}
			if !slices.Equal(got, tc.want) || w.held != tc.wantHeld {
				t.Fatalf("got %v and held %d, want %v and %d", got, w.held, tc.want, tc.wantHeld)
			}
		})
	}
}

func TestWalkReleasesNames(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		// atFile is the result of fn at each file.
		atFile error
		want   error
	}{
		{name: "full walk"},
		{name: "SkipDir from a file", atFile: fs.SkipDir},
		{name: "fn error", atFile: boom, want: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustWrite(t, filepath.Join(root, "a", "f"))
			mustWrite(t, filepath.Join(root, "b", "f"))
			r, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			d, err := r.Open(".")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			var files int
			w := walker{start: r.Name()}
			w.fn = func(_ *os.Root, _, _ string, info fs.FileInfo) error {
				if info.IsDir() {
					return nil
				}
				files++
				if w.held == 0 {
					t.Error("held = 0 at a file")
				}
				return tc.atFile
			}
			if err := w.walk(r, d, ".", w.start, 0); err != tc.want {
				t.Fatalf("got error %v, want %v", err, tc.want)
			}
			if files == 0 || w.held != 0 {
				t.Fatalf("visited %d files, held = %d, want held = 0", files, w.held)
			}
		})
	}
}

func mustWrite(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// swapWithSymlink replaces the directory at path with a symlink to target.
func swapWithSymlink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestWalk(t *testing.T) {
	tests := []struct {
		name string
		// setup builds the tree under root and returns the outside dir.
		setup func(t *testing.T, root, outside string)
		// onEntry runs in fn for the entry at rel.
		onEntry func(t *testing.T, root, outside, rel string) error
		want    []string
		wantErr string
		present []string
		starts  []string
	}{
		{
			name: "entries once, parents first",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "a", "b", "f"))
				mustWrite(t, filepath.Join(root, "a", "g"))
			},
			want: []string{"", "a", "a/b", "a/b/f", "a/g"},
		},
		{
			name: "non-UTF-8 name",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "d", "\xff\xfe"))
			},
			want: []string{"", "d", "d/\xff\xfe"},
		},
		{
			name: "static symlink to an outside dir",
			setup: func(t *testing.T, root, outside string) {
				if err := os.Symlink(outside, filepath.Join(root, "l")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"", "l"},
		},
		{
			name: "swap for a symlink to an outside dir",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, outside, rel string) error {
				if rel == "victim" {
					swapWithSymlink(t, filepath.Join(root, rel), outside)
				}
				return nil
			},
			starts: []string{"victim"},
			want:   []string{"victim"},
		},
		{
			name: "swap for a symlink to a sibling",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "sibling", "f"))
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "victim" {
					swapWithSymlink(t, filepath.Join(root, rel), "sibling")
				}
				return nil
			},
			starts: []string{"victim", "sibling"},
			want:   []string{"sibling", "sibling/f", "victim"},
		},
		{
			name: "child of an open parent replaced by a symlink",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, outside, rel string) error {
				if rel == "victim" {
					swapWithSymlink(t, filepath.Join(root, rel), outside)
				}
				return nil
			},
			want: []string{"", "victim"},
		},
		{
			name: "files of an open parent replaced",
			setup: func(t *testing.T, root, _ string) {
				for i := range 3 * walkBatch {
					mustWrite(t, filepath.Join(root, fmt.Sprint(i)))
				}
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel != "" {
					p := filepath.Join(root, rel)
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
					mustWrite(t, p)
				}
				return nil
			},
			want: func() []string {
				w := []string{""}
				for i := range 3 * walkBatch {
					w = append(w, fmt.Sprint(i))
				}
				return w
			}(),
		},
		{
			name: "swap for a FIFO",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "victim" {
					p := filepath.Join(root, rel)
					if err := os.RemoveAll(p); err != nil {
						t.Fatal(err)
					}
					if err := syscall.Mkfifo(p, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			},
			starts: []string{"victim"},
			want:   []string{"victim"},
		},
		{
			name: "swap for another directory",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "victim" {
					p := filepath.Join(root, rel)
					// Keep the old directory alive so the new one gets a new inode.
					if err := os.Rename(p, p+".old"); err != nil {
						t.Fatal(err)
					}
					mustWrite(t, filepath.Join(p, "g"))
				}
				return nil
			},
			starts: []string{"victim"},
			want:   []string{"victim"},
		},
		{
			name: "swap for a symlink to a renamed copy",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "victim" {
					p := filepath.Join(root, rel)
					if err := os.Rename(p, filepath.Join(root, "x")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("x", p); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			},
			starts: []string{"victim", "x"},
			want:   []string{"victim", "x", "x/f"},
		},
		{
			name: "entry removed in fn",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "victim", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "victim" {
					return os.RemoveAll(filepath.Join(root, rel))
				}
				return nil
			},
			starts: []string{"victim"},
			want:   []string{"victim"},
		},
		{
			name: "SkipDir skips a directory",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "a", "f"))
				mustWrite(t, filepath.Join(root, "b", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "a" {
					return fs.SkipDir
				}
				return nil
			},
			want: []string{"", "a", "b", "b/f"},
		},
		{
			name: "fn error stops the walk",
			setup: func(t *testing.T, root, _ string) {
				mustWrite(t, filepath.Join(root, "a", "f"))
			},
			onEntry: func(t *testing.T, root, _, rel string) error {
				if rel == "a" {
					return errors.New("boom")
				}
				return nil
			},
			want:    []string{"", "a"},
			wantErr: "boom",
		},
		{
			name: "more entries than one batch",
			setup: func(t *testing.T, root, _ string) {
				for i := range 3000 {
					mustWrite(t, filepath.Join(root, "d", fmt.Sprint(i)))
				}
			},
			want: func() []string {
				w := []string{"", "d"}
				for i := range 3000 {
					w = append(w, "d/"+fmt.Sprint(i))
				}
				return w
			}(),
		},
		{
			name: "path longer than 4096 bytes",
			setup: func(t *testing.T, root, _ string) {
				// A path this long cannot be made in one call, so descend by root.
				for _, name := range []string{"a", "b"} {
					mustWrite(t, filepath.Join(root, name, "keep"))
					r, err := os.OpenRoot(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					for range 40 {
						n := strings.Repeat("n", 120)
						if err := r.Mkdir(n, 0o755); err != nil {
							t.Fatal(err)
						}
						next, err := r.OpenRoot(n)
						if err != nil {
							t.Fatal(err)
						}
						r.Close()
						r = next
					}
					r.Close()
				}
			},
			present: []string{"a/keep", "b/keep"},
			wantErr: "skipped 2 entries, first:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			mustWrite(t, filepath.Join(outside, "keep"))
			if err := os.Chmod(outside, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(outside, 0o755) })
			tc.setup(t, root, outside)
			r, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var got []string
			visit := func(_ *os.Root, _, path string, _ fs.FileInfo) error {
				rel, _ := filepath.Rel(root, path)
				if rel == "." {
					rel = ""
				}
				if slices.Contains(got, rel) {
					t.Fatalf("visited %q more than once", rel)
				}
				got = append(got, rel)
				if tc.onEntry != nil {
					return tc.onEntry(t, root, outside, rel)
				}
				return nil
			}
			// A row with starts begins at each swap target, so Walk opens
			// no parent stream during the swap.
			starts := tc.starts
			if starts == nil {
				starts = []string{"."}
			}
			for _, start := range starts {
				err = Walk(r, start, visit)
				if err != nil {
					break
				}
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got error %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(tc.present) != 0 {
				var skipped *SkippedError
				if !errors.As(err, &skipped) || skipped.Count != 2 || skipped.First == nil {
					t.Fatalf("got %v, want two skipped entries", err)
				}
			}
			for i, p := range got {
				if p != "" && !slices.Contains(got[:i], filepath.Dir(p)) && filepath.Dir(p) != "." {
					t.Errorf("visited %q before its parent", p)
				}
				if tc.starts == nil && p != "" && filepath.Dir(p) == "." && got[0] != "" {
					t.Errorf("visited %q before the root", p)
				}
			}
			for _, p := range tc.present {
				if !slices.Contains(got, p) {
					t.Errorf("did not visit %q", p)
				}
			}
			if tc.want != nil {
				slices.Sort(got)
				want := slices.Clone(tc.want)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Fatalf("visited %q, want %q", got, want)
				}
			}
			fi, err := os.Stat(outside)
			if err != nil || fi.Mode().Perm() != 0o555 {
				t.Fatalf("outside dir changed: %v %v", fi, err)
			}
			if es, _ := os.ReadDir(outside); len(es) != 1 {
				t.Fatalf("outside dir has %d entries, want 1", len(es))
			}
		})
	}
}

func TestWalkStartError(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = Walk(root, strings.Repeat("a", maxWalkPath), func(*os.Root, string, string, fs.FileInfo) error {
		t.Fatal("visited the start entry")
		return nil
	})
	var skipped *SkippedError
	if err == nil || errors.As(err, &skipped) {
		t.Fatalf("got %v, want a plain start error", err)
	}
}

// TestWalkChmodConfined shows fn's chmod through dir does not follow a swap.
func TestWalkChmodConfined(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(root, "victim", "f"))
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o755) })
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var swapped bool
	err = Walk(r, "victim", func(dir *os.Root, name, path string, info fs.FileInfo) error {
		if name == "victim" {
			if swapped {
				t.Fatal("visited victim more than once")
			}
			swapped = true
			swapWithSymlink(t, path, outside)
			// Root.Chmod follows a symlink only inside the root.
			if err := dir.Chmod(name, 0o700); err == nil {
				t.Error("chmod through the swapped symlink succeeded")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("did not visit victim")
	}
	if fi, _ := os.Stat(outside); fi.Mode().Perm() != 0o555 {
		t.Fatalf("outside mode %v, want 0555", fi.Mode().Perm())
	}
}

func TestWalkDepthLimit(t *testing.T) {
	// walk makes each chain: a directory, then levels-1 directories below it,
	// then a file. It returns the deepest level visited and the descriptor peak.
	walk := func(t *testing.T, levels int, onDir func(level int) error, chains ...string) (visited []string, deepest, peak int, err error) {
		t.Helper()
		root := t.TempDir()
		for _, c := range chains {
			mustWrite(t, filepath.Join(root, c, "keep"))
			mustWrite(t, filepath.Join(root, c, strings.Repeat("d/", levels-1), "f"))
		}
		r, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		openFDs := func() int {
			es, err := os.ReadDir("/dev/fd")
			if err != nil {
				t.Fatal(err)
			}
			return len(es)
		}
		before := openFDs()
		err = Walk(r, ".", func(_ *os.Root, _, path string, info fs.FileInfo) error {
			rel, _ := filepath.Rel(root, path)
			visited = append(visited, rel)
			peak = max(peak, openFDs()-before)
			if rel == "." {
				return nil
			}
			level := strings.Count(rel, "/") + 1
			deepest = max(deepest, level)
			if info.IsDir() && onDir != nil {
				return onDir(level)
			}
			return nil
		})
		if after := openFDs(); after != before {
			t.Errorf("%d descriptors open after the walk, want %d", after, before)
		}
		return visited, deepest, peak, err
	}

	t.Run("deeper than the limit", func(t *testing.T) {
		visited, deepest, peak, err := walk(t, 300, nil, "a", "b")
		var skipped *SkippedError
		if !errors.As(err, &skipped) || skipped.Count != 2 || skipped.First == nil {
			t.Errorf("got %v, want two skipped entries", err)
		}
		if peak > 520 {
			t.Errorf("walk held %d descriptors, want at most 520", peak)
		}
		if deepest != 256 {
			t.Errorf("deepest visited level = %d, want 256", deepest)
		}
		for _, p := range []string{"a/keep", "b/keep"} {
			if !slices.Contains(visited, p) {
				t.Errorf("did not visit %q", p)
			}
		}
	})

	t.Run("at the limit", func(t *testing.T) {
		// The deepest directory is at level 255 and its file at level 256.
		_, deepest, _, err := walk(t, 255, nil, "a")
		if err != nil || deepest != 256 {
			t.Fatalf("got level %d and error %v, want level 256 and no error", deepest, err)
		}
	})

	t.Run("SkipDir at the limit", func(t *testing.T) {
		_, _, _, err := walk(t, 300, func(level int) error {
			if level == 256 {
				return fs.SkipDir
			}
			return nil
		}, "a")
		if err != nil {
			t.Fatalf("got %v, want no skipped entry", err)
		}
	})
}
