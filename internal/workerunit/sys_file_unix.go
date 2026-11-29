//go:build unix

package workerunit

import (
	"io/fs"
	"os"
	"syscall"
)

// statFile stats an open descriptor without taking it over.
type statFile struct {
	fd   int
	name string
}

func newFile(fd int, name string) statFile { return statFile{fd: fd, name: name} }

// Stat returns the descriptor's FileInfo, through a duplicate so that
// closing the os.File never closes fd.
func (s statFile) Stat() (fs.FileInfo, error) {
	dup, err := syscall.Dup(s.fd)
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(dup), s.name)
	defer func() { _ = f.Close() }()

	return f.Stat()
}
