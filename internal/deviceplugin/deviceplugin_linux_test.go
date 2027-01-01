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

package deviceplugin

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestServeAndRegisterListenError(t *testing.T) {
	p := &Plugin{socketPrefix: filepath.Join(t.TempDir(), "missing", "p-")}
	if _, err := p.serveAndRegister(context.Background()); err == nil {
		t.Fatal("serveAndRegister succeeded without a socket directory")
	}
}

// Only kubelet, which runs as root, connects to the socket. A loose umask
// must not open it to other users.
func TestListenModeWithOpenUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	p := &Plugin{socketPrefix: filepath.Join(t.TempDir(), "p-")}
	lis, err := p.listen()
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	info, err := os.Stat(lis.Addr().String())
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket permissions = %04o, want 0600", perm)
	}
}
