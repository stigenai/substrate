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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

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
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			counted, mounts := tc.setup(t, root)
			got, err := dirAllocatedBytes(root, mounts)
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

func TestParseMountPoints(t *testing.T) {
	const root = "/var/lib/ate/actors"
	line := func(mp string) string {
		return "36 35 98:0 / " + mp + " rw,noatime - ext4 /dev/sda rw\n"
	}
	input := line(root) + line(root+"/u1/mnt") + line("/var/lib/ate/actorsx/y") +
		line("/other") + line(root+"/u2/with\\040space")
	got, err := parseMountPoints(strings.NewReader(input), root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{root + "/u1/mnt": true, root + "/u2/with space": true}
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
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != diskUsageMetric {
				continue
			}
			if m.Unit != "By" {
				t.Fatalf("unit %q, want By", m.Unit)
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
	linked := filepath.Join(nodepath.ActorsDir, "u1", "linked")
	writeData(t, linked, 512*1024)
	if err := os.Link(linked, filepath.Join(t.TempDir(), "link")); err != nil {
		t.Fatal(err)
	}

	if got := diskPoints(t, reader); len(got) != 0 {
		t.Fatalf("points before sample: %v", got)
	}
	d.sample(context.Background())
	got := diskPoints(t, reader)

	wantActors := sumBlocks(t, nodepath.ActorsDir, filepath.Join(nodepath.ActorsDir, "u1"),
		filepath.Join(nodepath.ActorsDir, "u1", "sub"), a1, a2)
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
