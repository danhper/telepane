package bench

import (
	"os"
	"syscall"
	"unsafe"
)

// ptyRaw reports whether the program on the slave side of the pty master f has
// switched off echo and line editing. Until it has, the line discipline echoes
// typed bytes back at once, which would be mistaken for a fast answer.
func ptyRaw(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	raw := false
	_ = rc.Control(func(fd uintptr) {
		var t syscall.Termios
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
		raw = e == 0 && t.Lflag&(syscall.ECHO|syscall.ICANON) == 0
	})
	return raw
}
