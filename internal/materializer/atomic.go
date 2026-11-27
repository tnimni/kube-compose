// Package materializer writes ConfigMap and Secret volume contents to the
// host using the Kubelet atomic writer layout, with Secret volumes placed
// on RAM-backed tmpfs.
//
// Layout of a volume directory (Linux, identical to the Kubelet):
//
//	<dir>/..2026_11_27_12_00_00.000000001_123/   one payload generation
//	<dir>/..data -> ..2026_11_27_12_00_00.000000001_123
//	<dir>/<key>  -> ..data/<key>                   user-visible entries
//
// An update writes a complete new generation, then atomically renames a
// fresh symlink over ..data, so readers see either the old or the new
// payload and never a partial one or ENOENT.
//
// On macOS ..data is instead a directory atomically exchanged with the
// new generation (see platformSwapLayout); the superseded payload is
// renamed to "..<time>_retired". User-visible entries are the same.
//
// Superseded generations are retained for a grace period, so a reader
// that resolved ..data just before a swap can still open files beneath it.
package materializer

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	dataDirName    = "..data"
	newDataDirName = "..data_tmp"
	// genTimeLayout prefixes generation directory names; the nanosecond
	// time lets garbage collection age generations without metadata.
	genTimeLayout = "..2006_01_02_15_04_05.000000000"
	retiredSuffix = "_retired"
)

// DefaultGrace is how long a superseded generation is retained after it
// was superseded.
const DefaultGrace = 2 * time.Second

// File is one projected file.
type File struct {
	Data []byte
	Mode os.FileMode
}

// Payload maps relative file paths to contents.
type Payload map[string]File

// AtomicWriter publishes payloads into one volume directory. Writes to
// the same directory must go through a single AtomicWriter.
type AtomicWriter struct {
	Dir string
	// DirMode is the mode of Dir and of generation directories.
	DirMode os.FileMode
	// Grace is the retention of superseded generations; the most recently
	// superseded generation is always retained.
	Grace time.Duration

	// swap selects the directory-exchange layout (macOS).
	swap bool
	now  func() time.Time
	mu   sync.Mutex
}

// NewAtomicWriter returns a writer for dir with DefaultGrace and the
// platform's publication strategy.
func NewAtomicWriter(dir string, dirMode os.FileMode) *AtomicWriter {
	return &AtomicWriter{Dir: dir, DirMode: dirMode, Grace: DefaultGrace, swap: platformSwapLayout, now: time.Now}
}

// ValidatePath checks that p is a safe relative payload path.
func ValidatePath(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if strings.ContainsRune(p, '\\') || path.IsAbs(p) || filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be relative", p)
	}
	if path.Clean(p) != p {
		return fmt.Errorf("path %q is not clean", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("path %q must not contain '..'", p)
		}
	}
	if strings.HasPrefix(p, "..") {
		return fmt.Errorf("path %q must not start with '..'", p)
	}
	return nil
}

func validatePayload(p Payload) error {
	for k := range p {
		if err := ValidatePath(k); err != nil {
			return err
		}
	}
	// A file may not also be a directory prefix of another file.
	for k := range p {
		for dir := path.Dir(k); dir != "."; dir = path.Dir(dir) {
			if _, ok := p[dir]; ok {
				return fmt.Errorf("path %q conflicts with file %q", k, dir)
			}
		}
	}
	return nil
}

// currentDir returns the directory holding the published payload, or ""
// before the first write.
func (w *AtomicWriter) currentDir() (string, error) {
	data := filepath.Join(w.Dir, dataDirName)
	fi, err := os.Lstat(data)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		t, err := os.Readlink(data)
		if err != nil {
			return "", err
		}
		return filepath.Join(w.Dir, t), nil
	}
	if fi.IsDir() {
		return data, nil
	}
	return "", fmt.Errorf("%s is neither a symlink nor a directory", data)
}

// Write publishes payload atomically. It returns whether anything changed.
func (w *AtomicWriter) Write(payload Payload) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.now == nil {
		w.now = time.Now
	}
	if err := validatePayload(payload); err != nil {
		return false, err
	}
	if err := os.MkdirAll(w.Dir, w.DirMode); err != nil {
		return false, err
	}
	if err := os.Chmod(w.Dir, w.DirMode); err != nil {
		return false, err
	}
	cur, err := w.currentDir()
	if err != nil {
		return false, err
	}
	changed := true
	if cur != "" {
		same, err := payloadEqual(cur, payload)
		if err != nil {
			return false, err
		}
		changed = !same
	}
	current := ""
	if cur != "" {
		current = filepath.Base(cur)
	}
	if changed {
		gen, err := w.writeGeneration(payload)
		if err != nil {
			return false, err
		}
		current, err = w.publish(gen)
		if err != nil {
			_ = os.RemoveAll(filepath.Join(w.Dir, gen))
			return false, err
		}
	}
	if err := w.syncUserLinks(payload); err != nil {
		return changed, err
	}
	return changed, w.gc(current)
}

func (w *AtomicWriter) writeGeneration(payload Payload) (string, error) {
	prefix := w.now().UTC().Format(genTimeLayout) + "_"
	tmp, err := os.MkdirTemp(w.Dir, prefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, w.DirMode); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	for _, k := range sortedKeys(payload) {
		f := payload[k]
		dst := filepath.Join(tmp, filepath.FromSlash(k))
		if err := os.MkdirAll(filepath.Dir(dst), w.DirMode); err != nil {
			_ = os.RemoveAll(tmp)
			return "", err
		}
		if err := writeFile(dst, f.Data, f.Mode); err != nil {
			_ = os.RemoveAll(tmp)
			return "", err
		}
	}
	return filepath.Base(tmp), nil
}

func writeFile(dst string, data []byte, mode os.FileMode) error {
	fh, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm()) //nolint:gosec // dst is inside a freshly created generation dir
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	// Apply the exact mode regardless of umask.
	return os.Chmod(dst, mode.Perm())
}

// publish makes generation gen the visible payload and returns the base
// name of the current payload directory.
func (w *AtomicWriter) publish(gen string) (string, error) {
	data := filepath.Join(w.Dir, dataDirName)
	if !w.swap {
		tmpLink := filepath.Join(w.Dir, newDataDirName)
		if err := os.Remove(tmpLink); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err := os.Symlink(gen, tmpLink); err != nil {
			return "", err
		}
		return gen, os.Rename(tmpLink, data)
	}
	fi, err := os.Lstat(data)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dataDirName, os.Rename(filepath.Join(w.Dir, gen), data)
	case err != nil:
		return "", err
	case !fi.IsDir():
		return "", fmt.Errorf("%s is not a directory", data)
	}
	if err := exchange(filepath.Join(w.Dir, gen), data); err != nil {
		return "", err
	}
	// gen now holds the superseded payload; mark it retired as of now.
	// Renaming it does not affect readers already traversing it.
	retired := w.now().UTC().Format(genTimeLayout) + "_" + strings.TrimPrefix(gen[len(genTimeLayout):], "_") + retiredSuffix
	if err := os.Rename(filepath.Join(w.Dir, gen), filepath.Join(w.Dir, retired)); err != nil {
		return "", err
	}
	return dataDirName, nil
}

// syncUserLinks creates "<top> -> ..data/<top>" for every top-level
// payload entry and removes links for entries no longer present.
func (w *AtomicWriter) syncUserLinks(payload Payload) error {
	want := map[string]bool{}
	for k := range payload {
		want[strings.SplitN(k, "/", 2)[0]] = true
	}
	for _, top := range sortedSet(want) {
		target := dataDirName + "/" + top
		p := filepath.Join(w.Dir, top)
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Symlink(target, p); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return fmt.Errorf("%s exists and is not a managed symlink", p)
		}
		if t, err := os.Readlink(p); err != nil || t != target {
			tmp := p + ".kc-tmp"
			_ = os.Remove(tmp)
			if err := os.Symlink(target, tmp); err != nil {
				return err
			}
			if err := os.Rename(tmp, p); err != nil {
				return err
			}
		}
	}
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "..") || want[name] || e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		t, err := os.Readlink(filepath.Join(w.Dir, name))
		if err != nil || !strings.HasPrefix(t, dataDirName+"/") {
			continue // not ours
		}
		if err := os.Remove(filepath.Join(w.Dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

type generation struct {
	name    string
	created time.Time
	retired bool
}

// generations lists generation directories (never ..data itself) in
// creation order.
func (w *AtomicWriter) generations() ([]generation, error) {
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return nil, err
	}
	var gens []generation
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || len(name) <= len(genTimeLayout) || !strings.HasPrefix(name, "..") {
			continue
		}
		t, err := time.Parse(genTimeLayout, name[:len(genTimeLayout)])
		if err != nil {
			continue
		}
		gens = append(gens, generation{name: name, created: t, retired: strings.HasSuffix(name, retiredSuffix)})
	}
	sort.Slice(gens, func(i, j int) bool {
		if !gens[i].created.Equal(gens[j].created) {
			return gens[i].created.Before(gens[j].created)
		}
		return gens[i].name < gens[j].name
	})
	return gens, nil
}

// expired returns the generations that may be deleted: superseded more
// than Grace ago, excluding the current payload and the most recently
// superseded generation. Unpublished leftovers of an interrupted write
// age from their creation.
func (w *AtomicWriter) expired(gens []generation, current string) []generation {
	now := w.now()
	var out []generation
	if w.swap {
		newestRetired := -1
		for i, g := range gens {
			if g.retired {
				newestRetired = i
			}
		}
		for i, g := range gens {
			if i != newestRetired && now.Sub(g.created) >= w.Grace {
				out = append(out, g)
			}
		}
		return out
	}
	ci := -1
	for i, g := range gens {
		if g.name == current {
			ci = i
		}
	}
	for i, g := range gens {
		if i == ci || (ci >= 0 && i == ci-1) {
			continue
		}
		since := g.created
		if ci >= 0 && i < ci {
			since = gens[i+1].created // superseded when its successor was published
		}
		if now.Sub(since) >= w.Grace {
			out = append(out, g)
		}
	}
	return out
}

func (w *AtomicWriter) gc(current string) error {
	gens, err := w.generations()
	if err != nil {
		return err
	}
	for _, g := range w.expired(gens, current) {
		if err := os.RemoveAll(filepath.Join(w.Dir, g.name)); err != nil {
			return err
		}
	}
	return nil
}

// Prune removes every generation except the current payload, ignoring
// Grace. Use it when no reader can be mid-resolution (the consuming
// containers are stopped) or to drop old Secret material promptly.
func (w *AtomicWriter) Prune() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur, err := w.currentDir()
	if err != nil {
		return err
	}
	gens, err := w.generations()
	if err != nil {
		return err
	}
	for _, g := range gens {
		if cur == "" || g.name != filepath.Base(cur) {
			if err := os.RemoveAll(filepath.Join(w.Dir, g.name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// payloadEqual reports whether directory dir holds exactly payload.
func payloadEqual(dir string, payload Payload) (bool, error) {
	seen := 0
	equal := true
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		f, ok := payload[filepath.ToSlash(rel)]
		if !ok || !d.Type().IsRegular() {
			equal = false
			return filepath.SkipAll
		}
		seen++
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode().Perm() != f.Mode.Perm() {
			equal = false
			return filepath.SkipAll
		}
		data, err := os.ReadFile(p) //nolint:gosec // p is inside the managed volume dir
		if err != nil {
			return err
		}
		if !bytes.Equal(data, f.Data) {
			equal = false
			return filepath.SkipAll
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return equal && seen == len(payload), nil
}

func sortedKeys(p Payload) []string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
