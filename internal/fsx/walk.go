package fsx

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// slots bounds the folders read at the same time across every walk in the
// process. Scanning waits on the disk (and, on Windows, on antivirus checks of
// each file), not the CPU, so reading many folders at once is what makes a
// scan fast; the bound keeps open file handles reasonable.
var slots = make(chan struct{}, min(max(4*runtime.NumCPU(), 16), 64))

// Walk calls visit for root and every file and folder under it, reading
// folders concurrently: visit is called from many goroutines at once, in no
// particular order, and must be safe for that. It descends into a folder only
// when visit returns true. Symlinks are never followed.
//
// Walk returns the first error it met (an unreadable folder, or ctx ending);
// it keeps going past unreadable folders, so the visits are a best effort.
func Walk(ctx context.Context, root string, visit func(path string, d fs.DirEntry) bool) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("walking: %w", err)
	}
	w := &walker{ctx: ctx, visit: visit}
	if visit(root, fs.FileInfoToDirEntry(info)) && info.IsDir() {
		w.dir(root)
	}
	w.wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.err
}

type walker struct {
	ctx   context.Context
	visit func(path string, d fs.DirEntry) bool
	wg    sync.WaitGroup
	mu    sync.Mutex
	err   error
}

func (w *walker) fail(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
}

func (w *walker) dir(path string) {
	if w.ctx.Err() != nil {
		return
	}
	f, err := os.Open(path) //nolint:gosec // G304: walking folders the caller chose
	if err != nil {
		w.fail(err)
		return
	}
	// ReadDir(-1) skips the sorting os.ReadDir does; order doesn't matter here.
	des, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		w.fail(err)
	}
	for _, d := range des {
		if w.ctx.Err() != nil {
			return
		}
		p := filepath.Join(path, d.Name())
		if !w.visit(p, d) || !d.IsDir() {
			continue
		}
		go1(&w.wg, func() { w.dir(p) })
	}
}

// go1 runs fn on a new goroutine when a slot is free, and otherwise right
// away on this one, so nested walks never wait for each other.
func go1(wg *sync.WaitGroup, fn func()) {
	select {
	case slots <- struct{}{}:
		wg.Go(func() {
			defer func() { <-slots }()
			fn()
		})
	default:
		fn()
	}
}

// each calls fn(i) for i in [0, n) concurrently, bounded like Walk.
func each(n int, fn func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		go1(&wg, func() { fn(i) })
	}
	wg.Wait()
}
