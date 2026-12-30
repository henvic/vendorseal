//go:build unix

package analysis

import "syscall"

// cacheReadFlags adds O_NONBLOCK when opening cache entries on Unix so a
// racing FIFO or device file cannot block the reader before Stat verifies it.
const cacheReadFlags = syscall.O_NONBLOCK
