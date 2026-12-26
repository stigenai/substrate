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

package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"go.ate.dev/substrate/internal/ateattr"
	"go.ate.dev/substrate/internal/nodepath"
)

const mib = 1 << 20

// writeData writes n non-zero bytes, so st_blocks is not 0 on a filesystem
// that keeps holes. It fails the test if the filesystem reports 0 blocks.
func writeData(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, n), 0o644); err != nil {
		t.Fatal(err)
	}
	if blocksOf(t, path) == 0 {
		t.Fatalf("%s: filesystem reports 0 blocks", path)
	}
}

// blocksOf returns the allocated bytes of path itself, without following links.
func blocksOf(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int64(fi.Sys().(*syscall.Stat_t).Blocks) * 512
}

func sumBlocks(t *testing.T, paths ...string) int64 {
	t.Helper()
	var total int64
	for _, p := range paths {
		total += blocksOf(t, p)
	}
	return total
}

func TestDirAllocatedBytes(t *testing.T) {
	tests := []struct {
		name string
		// setup builds the tree under root and returns the paths whose
		// blocks the total must hold, and the mounts set.
		setup   func(t *testing.T, root string) (counted []string, mounts map[string]bool)
		missing bool
		wantErr bool
	}{
		{
			name:    "root does not exist",
			missing: true,
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				return nil, nil
			},
		},
		{
			name: "file with one link",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				f := filepath.Join(root, "a", "f")
				writeData(t, f, mib)
				return []string{root, filepath.Join(root, "a"), f}, nil
			},
		},
		{
			name: "file with a link outside root",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				f := filepath.Join(root, "a", "f")
				writeData(t, f, mib)
				if err := os.Link(f, filepath.Join(t.TempDir(), "other")); err != nil {
					t.Fatal(err)
				}
				return []string{root, filepath.Join(root, "a")}, nil
			},
		},
		{
			name: "symlink to a file outside root",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				target := filepath.Join(t.TempDir(), "big")
				writeData(t, target, mib)
				if err := os.MkdirAll(root, 0o755); err != nil {
					t.Fatal(err)
				}
				l := filepath.Join(root, "l")
				if err := os.Symlink(target, l); err != nil {
					t.Fatal(err)
				}
				return []string{root, l}, nil
			},
		},
		{
			name: "symlink to a directory outside root",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				target := filepath.Join(t.TempDir(), "dir")
				writeData(t, filepath.Join(target, "big"), mib)
				if err := os.MkdirAll(root, 0o755); err != nil {
					t.Fatal(err)
				}
				l := filepath.Join(root, "l")
				if err := os.Symlink(target, l); err != nil {
					t.Fatal(err)
				}
				return []string{root, l}, nil
			},
		},
		{
			name:    "root is a regular file",
			wantErr: true,
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				writeData(t, root, 10)
				return nil, nil
			},
		},
		{
			name: "mount point is skipped",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				writeData(t, filepath.Join(root, "keep"), mib)
				writeData(t, filepath.Join(root, "mnt", "big"), mib)
				return []string{root, filepath.Join(root, "keep")},
					map[string]bool{filepath.Join(root, "mnt"): true}
			},
		},
		{
			name: "file mount point keeps its siblings",
			setup: func(t *testing.T, root string) ([]string, map[string]bool) {
				writeData(t, filepath.Join(root, "a-mount"), mib)
				writeData(t, filepath.Join(root, "z-keep"), mib)
				return []string{root, filepath.Join(root, "z-keep")},
					map[string]bool{filepath.Join(root, "a-mount"): true}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			counted, mounts := tc.setup(t, root)
			got, err := dirAllocatedBytes(root, mounts, 0)
			if tc.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := sumBlocks(t, counted...); got != want {
				t.Fatalf("got %d bytes, want %d", got, want)
			}
		})
	}
}

func TestDirAllocatedBytesLstatError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	writeData(t, file, 10)
	if _, err := dirAllocatedBytes(filepath.Join(file, "sub"), nil, 0); err == nil {
		t.Fatal("want an error for a root below a regular file")
	}
}

// fakeInfo is a FileInfo with a chosen Sys value.
type fakeInfo struct {
	fs.FileInfo
	dir bool
	st  *syscall.Stat_t
}

func (f fakeInfo) IsDir() bool { return f.dir }
func (f fakeInfo) Sys() any    { return f.st }

func TestSnapshotAllocatedBytes(t *testing.T) {
	tests := []struct {
		name  string
		dir   bool
		links bool
		want  int64
	}{
		{"file with one link", false, false, 4096},
		{"file with two links", false, true, 0},
		{"directory with two links", true, true, 4096},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := &syscall.Stat_t{Nlink: 1, Blocks: 8}
			if tc.links {
				st.Nlink = 2
			}
			info := fakeInfo{dir: tc.dir, st: st}
			var got int64
			if err := visitAllocated("/snapshots", nil, &got, 0)(nil, "entry", "/snapshots/entry", info); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestVisitAllocated(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		info   fs.FileInfo
		wantIs error
	}{
		{name: "directory mount point", path: "/m", info: fakeInfo{dir: true}, wantIs: fs.SkipDir},
		{name: "file mount point", path: "/m", info: fakeInfo{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var total int64
			err := visitAllocated("/", map[string]bool{"/m": true}, &total, 0)(nil, "m", tc.path, tc.info)
			if !errors.Is(err, tc.wantIs) || (tc.wantIs == nil) != (err == nil) {
				t.Fatalf("got %v, want %v", err, tc.wantIs)
			}
			if total != 0 {
				t.Fatalf("total %d, want 0", total)
			}
		})
	}
}

func TestVisitAllocatedInodeLimit(t *testing.T) {
	var total int64
	visit := visitAllocated("/actors", nil, &total, 1)
	for _, st := range []syscall.Stat_t{
		{Dev: 1, Ino: 1, Nlink: 2, Blocks: 8},
		{Dev: 1, Ino: 2, Nlink: 2, Blocks: 8},
		{Dev: 2, Ino: 1, Nlink: 2, Blocks: 8},
	} {
		info := fakeInfo{st: &st}
		for range 2 {
			if err := visit(nil, "file", "/actors/u1/file", info); err != nil {
				t.Fatal(err)
			}
		}
	}
	if want := int64(5 * 4096); total != want {
		t.Fatalf("total %d, want %d", total, want)
	}
}

func TestMountPointsOpenError(t *testing.T) {
	if _, err := mountPoints(filepath.Join(t.TempDir(), "absent"), "/r"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want ErrNotExist", err)
	}
}

func TestParseMountPointsReadError(t *testing.T) {
	boom := errors.New("boom")
	if _, err := parseMountPoints(iotest.ErrReader(boom), "/r"); !errors.Is(err, boom) {
		t.Fatalf("got %v, want %v", err, boom)
	}
}

func TestParseMountPoints(t *testing.T) {
	const root = "/var/lib/ate/actors"
	line := func(mp string) string {
		return "36 35 98:0 / " + mp + " rw,noatime - ext4 /dev/sda rw\n"
	}
	input := "short line\n" + line(root) + line(root+"/u1/mnt") + line("/var/lib/ate/actorsx/y") +
		line("/other") + line(root+"/u2/with\\040space") + line(root+"/u3/end\\12") + line(root+"/u4/bad\\999")
	got, err := parseMountPoints(strings.NewReader(input), root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{root + "/u1/mnt": true, root + "/u2/with space": true, root + "/u3/end\\12": true, root + "/u4/bad\\999": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func diskPoints(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	return diskGaugePoints(t, reader, diskUsageMetric, "By")
}

func diskGaugePoints(t *testing.T, reader *sdkmetric.ManualReader, name, unit string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if m.Unit != unit {
				t.Fatalf("unit %q, want %q", m.Unit, unit)
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("data is %T, want Gauge[int64]", m.Data)
			}
			for _, dp := range g.DataPoints {
				if dp.Attributes.Len() != 1 {
					t.Fatalf("attributes %v, want only the class", dp.Attributes)
				}
				class, _ := dp.Attributes.Value(ateattr.DiskClassKey)
				got[class.AsString()] = dp.Value
			}
		}
	}
	return got
}

func newTestDiskUsage(t *testing.T, cacheSize func() (int64, error)) (*diskUsage, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("atelet")
	d, err := newDiskUsage(meter, cacheSize)
	if err != nil {
		t.Fatal(err)
	}
	return d, reader
}

func TestDiskUsageByClass(t *testing.T) {
	useTempNodeDirs(t)
	d, reader := newTestDiskUsage(t, func() (int64, error) { return 12345, nil })

	a1 := filepath.Join(nodepath.ActorsDir, "u1", "a")
	a2 := filepath.Join(nodepath.ActorsDir, "u1", "sub", "b")
	s1 := filepath.Join(nodepath.SnapshotsDir, "u1", "s")
	writeData(t, a1, 100*1024)
	writeData(t, a2, 200*1024)
	writeData(t, s1, 300*1024)
	actorPaths := []string{nodepath.ActorsDir, filepath.Join(nodepath.ActorsDir, "u1"),
		filepath.Join(nodepath.ActorsDir, "u1", "sub"), a1, a2}
	for _, tc := range []struct {
		path, link string
		count      bool
	}{
		{"u1/local", "u1/local-link", true},
		{"u1/shared", "u2/shared-link", true},
		{"u1/external", "", true},
		{"u1/rootfs-upper/x/sandbox-assets/file", "u1/rootfs-upper/x/sandbox-assets/link", true},
		{"u1/sandbox-assets-x/file", "u1/sandbox-assets-x/link", true},
		{"u1/sandbox-assets/file", "", false},
		{"u1/sandbox-assets.staging/file", "", false},
	} {
		path := filepath.Join(nodepath.ActorsDir, tc.path)
		link := filepath.Join(nodepath.ActorsDir, tc.link)
		if tc.link == "" {
			link = filepath.Join(t.TempDir(), "link")
		}
		writeData(t, path, 512*1024)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(path, link); err != nil {
			t.Fatal(err)
		}
		if tc.count {
			actorPaths = append(actorPaths, path)
		}
	}
	single := filepath.Join(nodepath.ActorsDir, "u1", "sandbox-assets", "single")
	writeData(t, single, 4096)
	for _, dir := range []string{"u2", "u1/rootfs-upper", "u1/rootfs-upper/x",
		"u1/rootfs-upper/x/sandbox-assets", "u1/sandbox-assets-x", "u1/sandbox-assets",
		"u1/sandbox-assets.staging"} {
		actorPaths = append(actorPaths, filepath.Join(nodepath.ActorsDir, dir))
	}
	actorPaths = append(actorPaths, single)
	snapshotLink := filepath.Join(nodepath.SnapshotsDir, "u1", "linked")
	writeData(t, snapshotLink, 512*1024)
	if err := os.Link(snapshotLink, filepath.Join(t.TempDir(), "link")); err != nil {
		t.Fatal(err)
	}

	if got := diskPoints(t, reader); len(got) != 0 {
		t.Fatalf("points before sample: %v", got)
	}
	d.sample(context.Background())
	got := diskPoints(t, reader)

	wantActors := sumBlocks(t, actorPaths...)
	wantSnapshots := sumBlocks(t, nodepath.SnapshotsDir, filepath.Join(nodepath.SnapshotsDir, "u1"), s1)
	want := map[string]int64{
		ateattr.DiskClassImageCache: 12345,
		ateattr.DiskClassActors:     wantActors,
		ateattr.DiskClassSnapshots:  wantSnapshots,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("class %s: got %d, want %d", k, got[k], v)
		}
	}
	gotSkipped := diskGaugePoints(t, reader, "atelet.disk.skipped_entries", "{entry}")
	actors, actorsOK := gotSkipped[ateattr.DiskClassActors]
	snapshots, snapshotsOK := gotSkipped[ateattr.DiskClassSnapshots]
	if len(gotSkipped) != 2 || !actorsOK || !snapshotsOK || actors != 0 || snapshots != 0 {
		t.Fatalf("skipped entries = %v, want actors=0 and snapshots=0", gotSkipped)
	}
}

func TestDiskUsagePartialWalk(t *testing.T) {
	useTempNodeDirs(t)
	d, reader := newTestDiskUsage(t, func() (int64, error) { return 0, nil })
	for _, name := range []string{"a", "b"} {
		dir := filepath.Join(nodepath.ActorsDir, name)
		writeData(t, filepath.Join(dir, "keep"), 1<<20)
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		for range 40 {
			name := strings.Repeat("n", 120)
			if err := root.Mkdir(name, 0o755); err != nil {
				root.Close()
				t.Fatal(err)
			}
			next, err := root.OpenRoot(name)
			root.Close()
			if err != nil {
				t.Fatal(err)
			}
			root = next
		}
		root.Close()
	}
	// Actor c is deeper than the safefs.Walk limit, with short names.
	deep := filepath.Join(nodepath.ActorsDir, "c")
	writeData(t, filepath.Join(deep, "keep"), 1<<20)
	writeData(t, filepath.Join(deep, strings.Repeat("d/", 300), "f"), 8<<20)
	d.sample(context.Background())
	// The file below the limit is not counted. The margin is for directory blocks.
	if got := diskPoints(t, reader)[ateattr.DiskClassActors]; got < 3<<20 || got >= 8<<20 {
		t.Fatalf("actor bytes = %d, want at least 3 MiB and less than 8 MiB", got)
	}
	got := diskGaugePoints(t, reader, "atelet.disk.skipped_entries", "{entry}")
	if snapshots, ok := got[ateattr.DiskClassSnapshots]; len(got) != 2 || got[ateattr.DiskClassActors] != 3 || !ok || snapshots != 0 {
		t.Fatalf("skipped entries = %v, want actors=3 and snapshots=0", got)
	}
}

func TestDiskUsageSkipsFailedClass(t *testing.T) {
	useTempNodeDirs(t)
	d, reader := newTestDiskUsage(t, func() (int64, error) { return 0, errors.New("boom") })
	writeData(t, filepath.Join(nodepath.ActorsDir, "u1", "a"), 4096)

	d.sample(context.Background())
	got := diskPoints(t, reader)
	if _, ok := got[ateattr.DiskClassImageCache]; ok {
		t.Fatalf("image_cache has a point after a failure: %v", got)
	}
	if len(got) != 2 {
		t.Fatalf("got %v, want actors and snapshots", got)
	}
}
