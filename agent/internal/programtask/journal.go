package programtask

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// There is one outstanding claim per enrollment, not one per invocation.
// Only these transitions exist: absent -> claiming -> started -> terminal
// -> absent, and claiming -> absent (204). Never resume a started child.
type journal struct {
	Phase  string          `json:"phase"`
	Host   string          `json:"host"`
	Server string          `json:"server"`
	Target string          `json:"target"`
	Claim  string          `json:"claim"`
	Task   string          `json:"task,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`
	Docker string          `json:"docker,omitempty"`
}

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func lock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "task-worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("worker lock: %w", err)
	}
	return f, nil
}

func syncDir(path string) error {
	f, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (j journal) save(path string) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".task-worker-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(path)
}

func clear(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDir(path)
}
