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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/metric"

	"go.ate.dev/substrate/cmd/atelet/internal/sparsefile"
	"go.ate.dev/substrate/internal/ateattr"
	"go.ate.dev/substrate/internal/nodepath"
	"go.ate.dev/substrate/internal/safefs"
)

const (
	diskUsageMetric = "atelet.disk.usage"
	// ponytail: fixed period, no flag. Add a flag if a node needs another period.
	diskUsagePeriod = 5 * time.Minute
	// ponytail: count new inodes at each link after the set fills.
	// Use a disk-backed set if large trees need exact totals.
	actorInodeLimit = 1 << 18
)

// diskUsage holds the last sample of the bytes that atelet state occupies
// under /var/lib/ate. The metric callback only reads it.
type diskUsage struct {
	cacheSize func() (int64, error)
	period    time.Duration
	mountinfo string
	latest    atomic.Pointer[diskSample]
}

type diskSample struct {
	bytes   map[string]int64
	skipped map[string]int64
}

func newDiskUsage(meter metric.Meter, cacheSize func() (int64, error)) (*diskUsage, error) {
	d := &diskUsage{cacheSize: cacheSize, period: diskUsagePeriod, mountinfo: "/proc/self/mountinfo"}
	gauge, err := meter.Int64ObservableGauge(
		diskUsageMetric,
		metric.WithUnit("By"),
		metric.WithDescription("Bytes of disk that atelet state under /var/lib/ate occupies, by class, as allocated blocks, sampled on a period."),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s gauge: %w", diskUsageMetric, err)
	}
	skipped, err := meter.Int64ObservableGauge(
		"atelet.disk.skipped_entries",
		metric.WithUnit("{entry}"),
		metric.WithDescription("Entries that atelet could not walk in the last disk usage sample, by class."),
	)
	if err != nil {
		return nil, fmt.Errorf("create skipped disk entries gauge: %w", err)
	}
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		sample := d.latest.Load()
		if sample == nil {
			return nil
		}
		for class, bytes := range sample.bytes {
			o.ObserveInt64(gauge, bytes, metric.WithAttributes(ateattr.DiskClassKey.String(class)))
		}
		for class, count := range sample.skipped {
			o.ObserveInt64(skipped, count, metric.WithAttributes(ateattr.DiskClassKey.String(class)))
		}
		return nil
	}, gauge, skipped)
	if err != nil {
		return nil, fmt.Errorf("register %s callback: %w", diskUsageMetric, err)
	}
	return d, nil
}

// sample publishes each class that it can measure, including partial walks.
func (d *diskUsage) sample(ctx context.Context) {
	result := diskSample{bytes: map[string]int64{}, skipped: map[string]int64{}}
	measure := func(class string, fn func() (int64, error)) {
		n, err := fn()
		if err != nil {
			slog.WarnContext(ctx, "Failed to measure disk usage", slog.String("class", class), slog.Any("err", err))
			var skipped *safefs.SkippedError
			if !errors.As(err, &skipped) {
				return
			}
			result.skipped[class] = int64(skipped.Count)
		}
		result.bytes[class] = n
		if class != ateattr.DiskClassImageCache && err == nil {
			result.skipped[class] = 0
		}
	}
	walk := func(root string, inodeLimit int) func() (int64, error) {
		return func() (int64, error) {
			mounts, err := mountPoints(d.mountinfo, root)
			if err != nil {
				return 0, err
			}
			return dirAllocatedBytes(root, mounts, inodeLimit)
		}
	}
	measure(ateattr.DiskClassImageCache, d.cacheSize)
	measure(ateattr.DiskClassActors, walk(nodepath.ActorsDir, actorInodeLimit))
	measure(ateattr.DiskClassSnapshots, walk(nodepath.SnapshotsDir, 0))
	d.latest.Store(&result)
}

// run samples at start and then on every period until ctx ends.
func (d *diskUsage) run(ctx context.Context) {
	d.sample(ctx)
	ticker := time.NewTicker(d.period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.sample(ctx)
		}
	}
}

// dirAllocatedBytes sums the allocated bytes (st_blocks * 512) under root,
// root included. It skips mount points and counts a missing root as zero.
// A positive inodeLimit enables actor hard-link accounting.
func dirAllocatedBytes(root string, mounts map[string]bool, inodeLimit int) (int64, error) {
	fi, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !fi.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", root)
	}
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	var total int64
	err = safefs.Walk(parent, filepath.Base(root), visitAllocated(root, mounts, &total, inodeLimit))
	return total, err
}

// visitAllocated returns the safefs.Walk callback that adds the allocated
// bytes of each entry to total.
func visitAllocated(root string, mounts map[string]bool, total *int64, inodeLimit int) safefs.WalkFunc {
	type inode struct{ dev, ino uint64 }
	seen := map[inode]struct{}{}
	return func(_ *os.Root, _, path string, info fs.FileInfo) error {
		if mounts[path] {
			// A file mount skips only itself: SkipDir on a file skips its siblings.
			if info.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && !info.IsDir() && st.Nlink > 1 {
			if inodeLimit == 0 {
				return nil
			}
			relative := strings.TrimPrefix(path, root+"/")
			_, actorPath, _ := strings.Cut(relative, "/")
			if strings.HasPrefix(actorPath, "sandbox-assets/") ||
				strings.HasPrefix(actorPath, "sandbox-assets.staging/") {
				return nil
			}
			key := inode{dev: uint64(st.Dev), ino: st.Ino}
			if _, ok := seen[key]; ok {
				return nil
			}
			if len(seen) < inodeLimit {
				seen[key] = struct{}{}
			}
		}
		*total += sparsefile.AllocatedBytes(info)
		return nil
	}
}

// mountPoints reads the mountinfo file and returns the mount points under root
// that atelet sees in its own mount namespace.
func mountPoints(mountinfo, root string) (map[string]bool, error) {
	f, err := os.Open(mountinfo)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseMountPoints(f, root)
}

// parseMountPoints reads mountinfo text and returns the mount points below
// root. root itself is not in the set.
func parseMountPoints(r io.Reader, root string) (map[string]bool, error) {
	mounts := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		mp := unescapeMountPath(fields[4])
		if strings.HasPrefix(mp, root+"/") {
			mounts[mp] = true
		}
	}
	return mounts, sc.Err()
}

// unescapeMountPath decodes the octal escapes (\040, \011, \012, \134) that
// the kernel writes in mountinfo paths.
func unescapeMountPath(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
