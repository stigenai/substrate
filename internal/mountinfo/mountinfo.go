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

// Package mountinfo reads mount points from the kernel's mountinfo text.
package mountinfo

import (
	"bufio"
	"io"
	"strconv"
	"strings"
)

// MountPoints returns the decoded mount point of each line of r. It splits on
// the space byte only, because the kernel leaves other white space unescaped.
func MountPoints(r io.Reader) ([]string, error) {
	var mounts []string
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), " ")
		if len(fields) < 5 {
			continue
		}
		mounts = append(mounts, unescape(fields[4]))
	}
	return mounts, sc.Err()
}

// unescape decodes the octal escapes (\040, \011, \012, \134) that the kernel
// writes in mountinfo paths.
func unescape(s string) string {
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
