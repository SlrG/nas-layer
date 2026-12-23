package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const marker = ".nas-layer-cache"

// Store verwaltet den Cache-Ordner. Alles Löschen läuft über os.Root: Es kann
// technisch nicht aus dem Cache-Ordner heraus, auch nicht über Symlinks.
type Store struct {
	dir  string
	root *os.Root
}

func OpenStore(dir, source string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if source != "" {
		s, _ := filepath.Abs(source)
		if inside(abs, s) || inside(s, abs) {
			return nil, fmt.Errorf("Cache %s und Quelle %s dürfen nicht ineinander liegen", abs, s)
		}
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(abs, marker)); err != nil {
		for _, e := range ents {
			if e.Name() != "@eaDir" {
				return nil, fmt.Errorf("%s ist nicht leer und kein Cache von nas-layer, Abbruch", abs)
			}
		}
		if err := os.WriteFile(filepath.Join(abs, marker), []byte("Nur Cache-Kopien, von nas-layer verwaltet.\n"), 0o600); err != nil {
			return nil, err
		}
	}
	for _, d := range []string{"data", "meta"} {
		if err := os.MkdirAll(filepath.Join(abs, d), 0o700); err != nil {
			return nil, err
		}
	}
	r, err := os.OpenRoot(abs)
	return &Store{abs, r}, err
}

func inside(p, parent string) bool {
	rel, err := filepath.Rel(parent, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func (s *Store) writeAtomic(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(s.dir, name))
	}
	if err != nil {
		s.root.Remove(filepath.Base(tmp.Name()))
	}
	return err
}

func (s *Store) readJSON(name string, v any) error {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Entry ist der gespeicherte Zustand einer Cache-Datei.
type Entry struct {
	FileInfo
	ID      string
	Have    []byte // ein Bit je Block
	Head    int64  // 0 = noch unbekannt
	HeadV   int    // Rechenregel, mit der Head bestimmt wurde
	LastUse int64
}

// newID ist zufällig: Nach einem Umbenennen kann unter dem alten Namen eine
// gleiche Datei entstehen, beide dürfen sich keine Cache-Datei teilen.
func newID() string {
	b := make([]byte, 16)
	rand.Read(b) // liefert laut Dokumentation nie einen Fehler
	return hex.EncodeToString(b)
}

type file struct {
	mu       sync.Mutex
	e        Entry
	data     *os.File
	refs     int // offene Zugriffe und laufende Aufträge
	dirty    int
	dropped  bool
	inflight map[int64]chan struct{}

	handles     int // offene Dateien im Mount
	lastRead    time.Time
	watchStart  time.Time
	watchBytes  int64
	playing     bool
	seriesAsked bool
}

func newFile(fi FileInfo) *file {
	return &file{e: Entry{FileInfo: fi, ID: newID(), Have: make([]byte, (blocks(fi.Size)+7)/8)},
		inflight: map[int64]chan struct{}{}}
}

func blocks(size int64) int64 { return (size + blockSize - 1) / blockSize }

func (f *file) blockLen(b int64) int64 { return min(blockSize, f.e.Size-b*blockSize) }
func (f *file) has(b int64) bool       { return f.e.Have[b/8]&(1<<(b%8)) != 0 }

func (f *file) missing(from, to int64) bool {
	for b := from; b < to; b++ {
		if !f.has(b) {
			return true
		}
	}
	return false
}

func (f *file) bytes() (n int64) {
	for b := range blocks(f.e.Size) {
		if f.has(b) {
			n += f.blockLen(b)
		}
	}
	return
}

func (f *file) complete() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.missing(0, blocks(f.e.Size))
}

func (s *Store) acquire(f *file) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		if f.dropped {
			return ErrChanged
		}
		p := filepath.Join(s.dir, "data", f.e.ID[:2])
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		d, err := os.OpenFile(filepath.Join(p, f.e.ID), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		f.data = d
	}
	f.refs++
	return nil
}

func (s *Store) release(f *file) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refs--; f.refs == 0 {
		s.saveLocked(f)
		f.data.Close()
		f.data = nil
	}
}

// saveLocked schreibt erst die Daten fest, dann die Karte der vorhandenen
// Blöcke. Nach einem Absturz gilt also nie ein Block als da, der fehlt.
func (s *Store) saveLocked(f *file) error {
	if f.dirty == 0 || f.dropped {
		return nil
	}
	if f.data != nil {
		if err := f.data.Sync(); err != nil {
			return err
		}
	}
	d := filepath.Join("meta", f.e.ID[:2])
	if err := os.MkdirAll(filepath.Join(s.dir, d), 0o700); err != nil {
		return err
	}
	if err := s.writeAtomic(filepath.Join(d, f.e.ID+".json"), &f.e); err != nil {
		return err
	}
	f.dirty = 0
	return nil
}

// punchLocked gibt alle Blöcke frei, die nicht zu [0,head) oder [tail,size)
// gehören, und liefert die Zahl freigegebener Bytes. Betrifft nur Cache-Kopien.
func (s *Store) punchLocked(f *file, keep func(b int64) bool) (int64, error) {
	var drop []int64
	var freed int64
	for b := range blocks(f.e.Size) {
		if f.has(b) && !keep(b) {
			drop = append(drop, b)
			freed += f.blockLen(b)
		}
	}
	if len(drop) == 0 {
		return 0, nil
	}
	old := append([]byte(nil), f.e.Have...)
	for _, b := range drop {
		f.e.Have[b/8] &^= 1 << (b % 8)
	}
	f.dirty++
	if err := s.saveLocked(f); err != nil { // erst austragen, dann freigeben
		f.e.Have = old
		return 0, err
	}
	d, err := s.root.OpenFile(filepath.Join("data", f.e.ID[:2], f.e.ID), os.O_RDWR, 0)
	if err != nil {
		return freed, err
	}
	defer d.Close()
	const punchHole, keepSize = 0x02, 0x01
	for i := 0; i < len(drop); {
		j := i + 1
		for j < len(drop) && drop[j] == drop[j-1]+1 {
			j++
		}
		if err := syscall.Fallocate(int(d.Fd()), punchHole|keepSize, drop[i]*blockSize, int64(j-i)*blockSize); err != nil {
			return freed, err
		}
		i = j
	}
	return freed, nil
}

// drop entfernt die Cache-Kopie einer Datei, die es auf der Quelle so nicht mehr gibt.
func (s *Store) drop(f *file) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dropped {
		return 0
	}
	f.dropped = true
	n := f.bytes()
	s.root.Remove(filepath.Join("meta", f.e.ID[:2], f.e.ID+".json"))
	s.root.Remove(filepath.Join("data", f.e.ID[:2], f.e.ID))
	return n
}

func (s *Store) loadEntries() (map[string]*file, error) {
	out := map[string]*file{}
	names, err := filepath.Glob(filepath.Join(s.dir, "meta", "??", "*.json"))
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, n := range names {
		rel, _ := filepath.Rel(s.dir, n)
		var e Entry
		if err := s.readJSON(rel, &e); err != nil || len(e.ID) != 32 || int64(len(e.Have)) != (blocks(e.Size)+7)/8 {
			s.root.Remove(rel) // beschädigter Cache-Eintrag, wird neu geladen
			continue
		}
		f := newFile(e.FileInfo)
		f.e = e
		out[e.Path] = f
		known[e.ID] = true
	}
	data, _ := filepath.Glob(filepath.Join(s.dir, "data", "??", "*"))
	for _, n := range data {
		if !known[filepath.Base(n)] { // Rest eines Absturzes
			rel, _ := filepath.Rel(s.dir, n)
			s.root.Remove(rel)
		}
	}
	return out, nil
}
