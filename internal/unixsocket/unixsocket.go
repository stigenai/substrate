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

// Package unixsocket listens on unix sockets with a fixed file mode.
package unixsocket

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"syscall"
)

// Listen listens on a unix socket at path and sets its file mode to mode. On
// Linux, the socket file never has a permission that mode does not have.
func Listen(path string, mode os.FileMode) (net.Listener, error) {
	lis, err := bind(path, mode)
	if err != nil {
		return nil, err
	}
	// The umask can remove bits from the mode at bind. Restore them.
	if err := os.Chmod(path, mode); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("while setting the mode of socket %s: %w", path, err)
	}
	return lis, nil
}

// bind sets the mode on the descriptor before bind(2), so Linux creates the
// socket file with mode minus the umask.
func bind(path string, mode os.FileMode) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var chmodErr error
		err := c.Control(func(fd uintptr) { chmodErr = syscall.Fchmod(int(fd), uint32(mode.Perm())) })
		// darwin cannot fchmod a socket. The socket has the umask mode there
		// until Listen calls chmod.
		if runtime.GOOS == "darwin" && errors.Is(chmodErr, syscall.EINVAL) {
			chmodErr = nil
		}
		return errors.Join(err, chmodErr)
	}}
	return lc.Listen(context.Background(), "unix", path)
}
