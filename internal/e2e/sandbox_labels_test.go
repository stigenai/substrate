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

package e2e

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var namespaceKind = regexp.MustCompile(`(?m)^kind:.*\bNamespace\b`)

// TestFixtureNamespaceLabels checks that hack/cleanup-e2e.sh can find every
// fixture namespace. A failed test keeps the namespace.
func TestFixtureNamespaceLabels(t *testing.T) {
	found := 0
	err := filepath.WalkDir("fixtures", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for doc := range strings.SplitSeq(string(raw), "\n---") {
			if !namespaceKind.MatchString(doc) {
				continue
			}
			found++
			t.Run(path, func(t *testing.T) {
				var ns struct {
					Metadata struct {
						Labels map[string]string `json:"labels"`
					} `json:"metadata"`
				}
				if err := yaml.Unmarshal([]byte(doc), &ns); err != nil {
					t.Fatal(err)
				}
				if got := ns.Metadata.Labels[NamespaceLabel]; got != "true" {
					t.Errorf("label %s = %q, want \"true\"", NamespaceLabel, got)
				}
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("no Namespace documents in fixtures")
	}
}
