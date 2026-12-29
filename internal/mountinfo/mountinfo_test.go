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

package mountinfo

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestMountPoints(t *testing.T) {
	line := func(mp string) string {
		return "36 35 98:0 / " + mp + " rw,noatime master:1 - ext4 /dev/root rw\n"
	}
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"fifth field of each line", line("/r/a") + line("/r/b"), []string{"/r/a", "/r/b"}},
		{"space", line(`/r/a\040b`), []string{"/r/a b"}},
		{"tab, newline, backslash", line(`/r/\011\012\134`), []string{"/r/\t\n\\"}},
		{"decoded one time", line(`/r/\134040`), []string{`/r/\040`}},
		{"unescaped white space", line("/r/a\u00a0\rb"), []string{"/r/a\u00a0\rb"}},
		{"short escape", line(`/r/a\12`), []string{`/r/a\12`}},
		{"not octal", line(`/r/a\999`), []string{`/r/a\999`}},
		{"more than one byte", line(`/r/a\777`), []string{`/r/a\777`}},
		{"long line", line("/r/" + strings.Repeat("a", 1<<17)), []string{"/r/" + strings.Repeat("a", 1<<17)}},
		{"fewer than five fields", "36 35 98:0 /\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MountPoints(strings.NewReader(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("MountPoints() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMountPointsReadError(t *testing.T) {
	want := errors.New("boom")
	if _, err := MountPoints(iotest.ErrReader(want)); !errors.Is(err, want) {
		t.Errorf("MountPoints() error = %v, want %v", err, want)
	}
}
