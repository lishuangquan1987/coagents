package testkit

import (
	"errors"
	"io/fs"
	"sync"
)

// ErrInjected is returned by FailFS when a configured fault fires.
var ErrInjected = errors.New("testkit: injected filesystem failure")

// FailFS is a small deterministic fault-injection helper. Call Check(op) from a
// filesystem wrapper or store hook to fail a named operation a fixed number of
// times. It is a test fixture, never evidence about real disks.
type FailFS struct {
	mu    sync.Mutex
	plans map[string]int // remaining failures; negative means always fail
	calls map[string]int
}

// NewFailFS creates an empty fault plan.
func NewFailFS() *FailFS {
	return &FailFS{
		plans: make(map[string]int),
		calls: make(map[string]int),
	}
}

// FailOn schedules failures for op. times <= 0 fails every subsequent call.
func (f *FailFS) FailOn(op string, times int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if times <= 0 {
		times = -1
	}
	f.plans[op] = times
}

// Clear removes any scheduled failure for op.
func (f *FailFS) Clear(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.plans, op)
}

// Calls reports how many times Check was invoked for op.
func (f *FailFS) Calls(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

// Check records a call and returns ErrInjected when the plan says so.
func (f *FailFS) Check(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[op]++
	n, ok := f.plans[op]
	if !ok {
		return nil
	}
	if n < 0 {
		return ErrInjected
	}
	if n == 1 {
		delete(f.plans, op)
	} else {
		f.plans[op] = n - 1
	}
	return ErrInjected
}

// FS wraps an fs.FS and fails Open/ReadDir/ReadFile when a matching plan fires.
type FS struct {
	Base fs.FS
	Fail *FailFS
}

// Open implements fs.FS.
func (f FS) Open(name string) (fs.File, error) {
	if err := f.Fail.Check("open:" + name); err != nil {
		return nil, err
	}
	return f.Base.Open(name)
}

// ReadDir implements fs.ReadDirFS.
func (f FS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := f.Fail.Check("readdir:" + name); err != nil {
		return nil, err
	}
	return fs.ReadDir(f.Base, name)
}

// ReadFile implements fs.ReadFileFS.
func (f FS) ReadFile(name string) ([]byte, error) {
	if err := f.Fail.Check("readfile:" + name); err != nil {
		return nil, err
	}
	return fs.ReadFile(f.Base, name)
}
