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
	"runtime"
	"testing"
)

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
