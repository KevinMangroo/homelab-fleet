// Package logfile is a size-capped log file for running under Task Scheduler or launchd, which throw away
// console output. At the cap, the file moves to <path>.1 (replacing the previous .1) and starts over,
// so at most about 2× the cap is ever kept on disk.
package logfile

import (
	"os"
	"sync"
)

type File struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func Open(path string, max int64) (*File, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &File{path: path, max: max, f: f, size: st.Size()}, nil
}

func (l *File) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size+int64(len(p)) > l.max {
		l.f.Close()
		_ = os.Rename(l.path, l.path+".1") // Windows: Go's Rename replaces an existing .1
		f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		l.f, l.size = f, 0
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}
