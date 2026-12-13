// Command bench builds a large fake home folder and times diskdiet scans of it,
// so scan speed can be compared between builds and operating systems.
//
//	go run ./internal/bench -bin ./diskdiet -bin ./diskdiet-main -scale 1
//
// It writes a Markdown table to stdout. Nothing outside -dir is touched: the
// scans run with HOME, USERPROFILE, LOCALAPPDATA and the npm and XDG folders
// pointed into it.
package main

import (
	"context"
	"crypto/sha1" //nolint:gosec // cacache's index line format
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type bins []string

func (b *bins) String() string     { return strings.Join(*b, ",") }
func (b *bins) Set(v string) error { *b = append(*b, v); return nil }

func main() {
	var binaries bins
	flag.Var(&binaries, "bin", "diskdiet binary to time (repeatable)")
	dir := flag.String("dir", "", "fixture folder (default: a new temporary folder)")
	scale := flag.Float64("scale", 1, "fixture size: 1 is about 400,000 files")
	runs := flag.Int("runs", 2, "timed runs per binary and source")
	flag.Parse()
	if len(binaries) == 0 {
		fail(errors.New("give at least one -bin"))
	}
	if *dir == "" {
		d, err := os.MkdirTemp("", "diskdiet-bench-")
		if err != nil {
			fail(err)
		}
		*dir = d
		defer os.RemoveAll(d)
	}
	f := newFixture(*dir)
	start := time.Now()
	files, err := f.build(*scale)
	if err != nil {
		fail(err)
	}
	fmt.Printf("### Scan speed on %s/%s\n\n", runtime.GOOS, runtime.GOARCH)
	fmt.Printf("Fixture: %d files, built in %s. Times are the best of %d runs.\n\n", files, time.Since(start).Round(time.Second), *runs)

	sources := []string{"npm", "pnpm", "node_modules", "target", "npm,pnpm,node_modules,target"}
	fmt.Print("| source |")
	for _, b := range binaries {
		fmt.Printf(" %s |", filepath.Base(b))
	}
	fmt.Print("\n|---|")
	for range binaries {
		fmt.Print("---|")
	}
	fmt.Println()
	for _, s := range sources {
		label := s
		if strings.Contains(s, ",") {
			label = "all four together"
		}
		fmt.Printf("| %s |", label)
		for _, b := range binaries {
			best, err := f.time(b, s, *runs)
			if err != nil {
				fmt.Printf(" error: %v |", err)
				continue
			}
			fmt.Printf(" %.2fs |", best.Seconds())
		}
		fmt.Println()
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "bench:", err)
	os.Exit(1)
}

type fixture struct {
	root, home, local, npmCache, pnpmStore string
}

func newFixture(root string) *fixture {
	home := filepath.Join(root, "home")
	local := filepath.Join(home, "AppData", "Local")
	f := &fixture{root: root, home: home, local: local, npmCache: filepath.Join(home, "npm-cache")}
	switch runtime.GOOS {
	case "windows":
		f.pnpmStore = filepath.Join(local, "pnpm", "store", "v10")
	case "darwin":
		f.pnpmStore = filepath.Join(home, "Library", "pnpm", "store", "v10")
	default:
		f.pnpmStore = filepath.Join(home, ".local", "share", "pnpm", "store", "v10")
	}
	return f
}

// env points every folder diskdiet looks in at the fixture.
func (f *fixture) env() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_DATA_HOME",
			"NPM_CONFIG_CACHE", "NPM_CONFIG_STORE_DIR", "PNPM_HOME":
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"HOME="+f.home, "USERPROFILE="+f.home, "LOCALAPPDATA="+f.local,
		"APPDATA="+filepath.Join(f.home, "AppData", "Roaming"),
		"XDG_CACHE_HOME="+filepath.Join(f.home, ".cache"),
		"XDG_DATA_HOME="+filepath.Join(f.home, ".local", "share"),
		"npm_config_cache="+f.npmCache,
		"npm_config_store_dir="+filepath.Dir(f.pnpmStore),
	)
}

func (f *fixture) time(bin, only string, runs int) (time.Duration, error) {
	best := time.Duration(1<<63 - 1)
	for range runs {
		cmd := exec.CommandContext(context.Background(), bin, "scan", "--json", "--only", only) //nolint:gosec // the binary under test
		cmd.Env = f.env()
		start := time.Now()
		out, err := cmd.CombinedOutput()
		d := time.Since(start)
		if err != nil {
			return 0, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		best = min(best, d)
	}
	return best, nil
}

// build writes the fixture and returns how many files it made:
//   - 30 projects, each with a node_modules of 400 packages × 20 files, half
//     of them untouched for a year;
//   - 4 Rust projects with target folders;
//   - a OneDrive folder of documents (walked by the project search);
//   - an npm cache (cacache) with index and content for each entry;
//   - a pnpm store, part of it hard-linked into projects.
func (f *fixture) build(scale float64) (int, error) {
	n := func(v int) int { return max(1, int(float64(v)*scale)) }
	old := time.Now().AddDate(-1, 0, 0)
	w := newWriter()

	for p := range n(30) {
		proj := filepath.Join(f.home, "projects", fmt.Sprintf("app%02d", p))
		w.file(filepath.Join(proj, "package.json"), []byte(`{"name":"app"}`))
		for pkg := range 400 {
			dir := filepath.Join(proj, "node_modules", fmt.Sprintf("pkg%03d", pkg))
			w.file(filepath.Join(dir, "package.json"), []byte(`{"name":"pkg"}`))
			for i := range 19 {
				w.file(filepath.Join(dir, "lib", fmt.Sprintf("f%02d.js", i)), make([]byte, 600))
			}
		}
		if p%2 == 0 {
			w.age(proj, old)
		}
	}
	for p := range n(4) {
		proj := filepath.Join(f.home, "rust", fmt.Sprintf("crate%d", p))
		w.file(filepath.Join(proj, "Cargo.toml"), []byte("[package]\n"))
		for i := range 2000 {
			w.file(filepath.Join(proj, "target", "debug", "deps", fmt.Sprintf("o%04d.rlib", i)), make([]byte, 1500))
		}
	}
	for d := range n(2000) {
		for i := range 25 {
			w.file(filepath.Join(f.home, "OneDrive", "Documents", fmt.Sprintf("folder%04d", d), fmt.Sprintf("doc%02d.docx", i)), make([]byte, 300))
		}
	}
	for e := range n(60000) {
		f.npmEntry(w, e, old)
	}
	store := filepath.Join(f.pnpmStore, "files")
	for i := range n(40000) {
		sum := sha512.Sum512([]byte(fmt.Sprint("pnpm", i)))
		h := hex.EncodeToString(sum[:])
		w.file(filepath.Join(store, h[:2], h[2:]), make([]byte, 800))
	}
	if err := w.wait(); err != nil {
		return 0, err
	}
	// Hard-link a quarter of the store into one project, as pnpm does.
	linked := 0
	for i := range n(10000) {
		sum := sha512.Sum512([]byte(fmt.Sprint("pnpm", i)))
		h := hex.EncodeToString(sum[:])
		dst := filepath.Join(f.home, "projects", "app01", "node_modules", ".pnpm", h[:2], h[2:])
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return 0, fmt.Errorf("fixture: %w", err)
		}
		if err := os.Link(filepath.Join(store, h[:2], h[2:]), dst); err != nil {
			return 0, fmt.Errorf("hard link: %w", err)
		}
		linked++
	}
	return w.count + linked, nil
}

// npmEntry writes one cacache entry: an index bucket and its content file.
func (f *fixture) npmEntry(w *writer, e int, old time.Time) {
	content := []byte(fmt.Sprint("tarball", e, strings.Repeat("x", 2000)))
	sum := sha512.Sum512(content)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	h := hex.EncodeToString(sum[:])
	cacache := filepath.Join(f.npmCache, "_cacache")
	w.file(filepath.Join(cacache, "content-v2", "sha512", h[:2], h[2:4], h[4:]), content)

	t := time.Now()
	if e%2 == 0 {
		t = old
	}
	key := fmt.Sprintf("make-fetch-happen:request-cache:https://registry.npmjs.org/pkg%d/-/pkg%d-1.0.0.tgz", e, e)
	body, _ := json.Marshal(map[string]any{"key": key, "integrity": integrity, "time": t.UnixMilli(), "size": len(content)})
	ls := sha1.Sum(body) //nolint:gosec // cacache's index line format
	ks := sha512.Sum512([]byte(key))
	kh := hex.EncodeToString(ks[:])
	line := "\n" + hex.EncodeToString(ls[:]) + "\t" + string(body)
	w.file(filepath.Join(cacache, "index-v5", kh[:2], kh[2:4], kh[4:]), []byte(line))
}

// writer creates files in parallel; the fixture is large.
type writer struct {
	jobs  chan job
	wg    sync.WaitGroup
	mu    sync.Mutex
	err   error
	count int
	ages  []aged
}

type job struct {
	path string
	data []byte
}

type aged struct {
	path string
	t    time.Time
}

func newWriter() *writer {
	w := &writer{jobs: make(chan job, 1024)}
	for range 4 * runtime.NumCPU() {
		w.wg.Go(func() {
			for j := range w.jobs {
				err := os.MkdirAll(filepath.Dir(j.path), 0o750)
				if err == nil {
					err = os.WriteFile(j.path, j.data, 0o644) //nolint:gosec // fixture files
				}
				w.mu.Lock()
				if err != nil && w.err == nil {
					w.err = err
				}
				w.count++
				w.mu.Unlock()
			}
		})
	}
	return w
}

func (w *writer) file(path string, data []byte) { w.jobs <- job{path, data} }

// age marks a project folder and its top-level entries as last changed at t,
// once every file is written.
func (w *writer) age(path string, t time.Time) { w.ages = append(w.ages, aged{path, t}) }

func (w *writer) wait() error {
	close(w.jobs)
	w.wg.Wait()
	if w.err != nil {
		return w.err
	}
	for _, a := range w.ages {
		entries, err := os.ReadDir(a.path)
		if err != nil {
			return fmt.Errorf("fixture: %w", err)
		}
		for _, e := range entries {
			if err := os.Chtimes(filepath.Join(a.path, e.Name()), a.t, a.t); err != nil {
				return fmt.Errorf("fixture: %w", err)
			}
		}
		if err := os.Chtimes(a.path, a.t, a.t); err != nil {
			return fmt.Errorf("fixture: %w", err)
		}
	}
	return nil
}
