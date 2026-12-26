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

package tarutil

import (
	"archive/tar"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func BenchmarkArchiveHeap(b *testing.B) {
	b.Run("dirs", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			dst := b.TempDir()
			var pipe [2]int
			if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
				b.Fatal(err)
			}
			reader := os.NewFile(uintptr(pipe[0]), "archive reader")
			writer := os.NewFile(uintptr(pipe[1]), "archive writer")
			defer reader.Close()
			archive := fmt.Sprintf("/proc/self/fd/%d", reader.Fd())
			before := archiveHeap()
			b.StartTimer()
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() {
				err := Extract(archive, dst)
				reader.Close()
				done <- err
				close(finished)
			}()
			defer func() {
				writer.Close()
				<-finished
			}()
			tw := tar.NewWriter(writer)
			for shard := range 1000 {
				parent := fmt.Sprintf("%04d", shard)
				if err := tw.WriteHeader(&tar.Header{Name: parent, Mode: 0700, Typeflag: tar.TypeDir}); err != nil {
					b.Fatal(err)
				}
				for entry := range 1000 {
					name := fmt.Sprintf("%s/%04d", parent, entry)
					if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0700, Typeflag: tar.TypeDir}); err != nil {
						b.Fatal(err)
					}
				}
			}
			if err := tw.WriteHeader(&tar.Header{Name: "sentinel", Mode: 0600, Typeflag: tar.TypeReg}); err != nil {
				b.Fatal(err)
			}
			for {
				_, err := os.Stat(filepath.Join(dst, "sentinel"))
				if err == nil {
					break
				}
				if !os.IsNotExist(err) {
					b.Fatal(err)
				}
				select {
				case err := <-done:
					b.Fatalf("Extract returned before the sample: %v", err)
				default:
					runtime.Gosched()
				}
			}
			b.ReportMetric(float64(archiveHeap()-before), "live-B/op")
			b.ReportMetric(1000, "shards")
			if err := tw.Close(); err != nil {
				b.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				b.Fatal(err)
			}
			if err := <-done; err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("links", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			src, out := b.TempDir(), b.TempDir()
			for shard := range 1000 {
				parent := filepath.Join(src, fmt.Sprintf("%04d", shard))
				if err := os.Mkdir(parent, 0700); err != nil {
					b.Fatal(err)
				}
				for entry := range 1000 {
					first := filepath.Join(parent, fmt.Sprintf("%04da", entry))
					if err := os.WriteFile(first, nil, 0600); err != nil {
						b.Fatal(err)
					}
					if err := os.Link(first, filepath.Join(parent, fmt.Sprintf("%04db", entry))); err != nil {
						b.Fatal(err)
					}
				}
			}
			if err := os.WriteFile(filepath.Join(src, "sentinel"), nil, 0600); err != nil {
				b.Fatal(err)
			}
			before := archiveHeap()
			var sample int64
			b.StartTimer()
			err := CreateFiltered(b.Context(), filepath.Join(out, "tree.tar"), src, func(name string) bool {
				if name == "sentinel" {
					sample = archiveHeap()
				}
				return false
			})
			if err != nil {
				b.Fatal(err)
			}
			if sample == 0 {
				b.Fatal("Create did not reach the sentinel")
			}
			b.ReportMetric(float64(sample-before), "live-B/op")
			b.ReportMetric(1000, "shards")
		}
	})
}

func archiveHeap() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

func BenchmarkEntryMaps(b *testing.B) {
	for _, kind := range []string{"links", "dirs"} {
		b.Run(kind, func(b *testing.B) {
			for b.Loop() {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				links := map[inodeKey]string{}
				dirs := map[string]*tar.Header{}
				for i := range 100000 {
					name := fmt.Sprintf("entry-%08d", i)
					if kind == "links" {
						links[inodeKey{ino: uint64(i)}] = name
					} else {
						dirs[name] = &tar.Header{Name: name, Typeflag: tar.TypeDir}
					}
				}
				runtime.GC()
				runtime.ReadMemStats(&after)
				b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc), "live-B/op")
				runtime.KeepAlive(links)
				runtime.KeepAlive(dirs)
			}
		})
	}
}
