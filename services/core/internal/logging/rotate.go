package logging

import (
	"errors"
	"os"
	"sync"
)

const maxLogBytes = 2 * 1024 * 1024

type Rotating struct {
	mu          sync.Mutex
	path        string
	size        int64
	initialized bool
}

func New(path string) *Rotating { return &Rotating{path: path} }

func (r *Rotating) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.initialized || r.size+int64(len(p)) > maxLogBytes {
		info, e := os.Stat(r.path)
		if e == nil {
			r.size = info.Size()
			r.initialized = true
			if r.size > maxLogBytes {
				_ = os.Remove(r.path + ".1")
				if err := os.Rename(r.path, r.path+".1"); err == nil {
					r.size = 0
				}
			}
		} else if errors.Is(e, os.ErrNotExist) {
			r.size = 0
			r.initialized = true
		}
	}
	f, e := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return 0, e
	}
	defer f.Close()
	n, e := f.Write(p)
	r.size += int64(n)
	return n, e
}
