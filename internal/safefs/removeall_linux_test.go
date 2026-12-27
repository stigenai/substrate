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
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// failSeek makes lseek fail with EPERM on the current thread. The caller must
// lock its goroutine to the thread and never unlock it, so that the thread and
// its filter end with the goroutine.
func failSeek() error {
	filter := []unix.SockFilter{
		// Load the syscall number.
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_LSEEK, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	return unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0)
}

func TestRemoveContentsReturnsSeekError(t *testing.T) {
	path := t.TempDir()
	mustWrite(t, filepath.Join(path, "a"))
	root := openRoot(t, path)
	f, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var filterErr, got error
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		if filterErr = failSeek(); filterErr == nil {
			got = removeContents(root, f, nil, 1)
		}
	}()
	<-done
	if filterErr != nil {
		t.Fatal(filterErr)
	}
	if !errors.Is(got, unix.EPERM) {
		t.Fatalf("removeContents() = %v, want the seek error", got)
	}
}
