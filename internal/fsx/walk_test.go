package fsx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
)

// tree makes dirs×files files in dirs nested folders under root.
func tree(t *testing.T, root string, dirs, files int) int {
	t.Helper()
	n := 0
	for d := range dirs {
		dir := filepath.Join(root, fmt.Sprintf("d%02d", d), "inner")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := range files {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d", f)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			n++
		}
	}
	return n
}

func TestWalkVisitsEverythingOnce(t *testing.T) {
	root := t.TempDir()
	want := tree(t, root, 40, 25)
	var mu sync.Mutex
	seen := map[string]int{}
	var files atomic.Int64
	err := Walk(context.Background(), root, func(p string, d fs.DirEntry) bool {
		mu.Lock()
		seen[p]++
		mu.Unlock()
		if d.Type().IsRegular() {
			files.Add(1)
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if int(files.Load()) != want {
		t.Errorf("files = %d, want %d", files.Load(), want)
	}
	for p, n := range seen {
		if n != 1 {
			t.Errorf("%s visited %d times", p, n)
		}
	}
	if seen[root] != 1 {
		t.Error("root not visited")
	}
}

func TestWalkSkipsWhatVisitDeclines(t *testing.T) {
	root := t.TempDir()
	tree(t, root, 3, 2)
	var mu sync.Mutex
	var got []string
	err := Walk(context.Background(), root, func(p string, _ fs.DirEntry) bool {
		if p == root {
			return true
		}
		mu.Lock()
		got = append(got, filepath.Base(p))
		mu.Unlock()
		return false // don't descend below the top
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint([]string{"d00", "d01", "d02"}) {
		t.Errorf("visited %v", got)
	}
}

func TestWalkRootFileAndMissingRoot(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	n := 0
	if err := Walk(context.Background(), f, func(string, fs.DirEntry) bool { n++; return true }); err != nil || n != 1 {
		t.Errorf("file root: %v, %d visits", err, n)
	}
	err := Walk(context.Background(), filepath.Join(t.TempDir(), "missing"), func(string, fs.DirEntry) bool { return true })
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing root: %v", err)
	}
}

func TestWalkDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	tree(t, outside, 2, 2)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	n := 0
	var mu sync.Mutex
	_ = Walk(context.Background(), root, func(string, fs.DirEntry) bool { mu.Lock(); n++; mu.Unlock(); return true })
	if n != 2 { // root and the link itself
		t.Errorf("visited %d entries, want 2", n)
	}
}

func TestWalkStopsWhenCancelled(t *testing.T) {
	root := t.TempDir()
	tree(t, root, 5, 5)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Walk(ctx, root, func(string, fs.DirEntry) bool { return true }); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestWalkReportsUnreadableFolders(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions don't block reading here")
	}
	root := t.TempDir()
	tree(t, root, 2, 2)
	locked := filepath.Join(root, "d00")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	var files atomic.Int64
	err := Walk(context.Background(), root, func(_ string, d fs.DirEntry) bool {
		if d.Type().IsRegular() {
			files.Add(1)
		}
		return true
	})
	if err == nil {
		t.Error("an unreadable folder must be reported")
	}
	if files.Load() != 2 {
		t.Errorf("the readable folder's files: %d, want 2", files.Load())
	}
}

func TestEachRunsEveryIndex(t *testing.T) {
	var got [500]atomic.Bool
	each(len(got), func(i int) { got[i].Store(true) })
	for i := range got {
		if !got[i].Load() {
			t.Fatalf("index %d not run", i)
		}
	}
}
