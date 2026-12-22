package agent

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type timingStorage struct {
	path   string
	dir    *os.File
	parent *os.Root
}

func (s *timingStorage) close() error {
	_ = s.dir.Close()
	defer s.parent.Close()
	return s.parent.RemoveAll(filepath.Base(s.path))
}

func openTimingFile(dir *os.File, name string, directory bool) *os.File {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(int(dir.Fd()), name, flags, 0)
	if err != nil {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil ||
		(!directory && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1)) {
		_ = unix.Close(fd)
		return nil
	}
	return os.NewFile(uintptr(fd), name)
}
