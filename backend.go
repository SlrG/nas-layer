package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrOffline = errors.New("Quelle nicht erreichbar")
	ErrChanged = errors.New("Datei auf der Quelle geändert oder verschwunden")
	ErrFull    = errors.New("Cache voll")
)

// FileInfo beschreibt einen Eintrag relativ zur Freigabe ("Anime/X/01.mkv").
type FileInfo struct {
	Path  string
	Size  int64
	MTime int64 // Nanosekunden
	Dir   bool
}

// Backend ist die Quelle (NAS_MOff_Store). Die Schnittstelle kennt absichtlich keine
// einzige schreibende Operation: Mediendateien können hierüber nicht verändert
// oder gelöscht werden.
type Backend interface {
	Online(ctx context.Context) bool
	Wake() error
	List(ctx context.Context) ([]FileInfo, error)
	// ReadAt füllt p vollständig. ErrChanged, wenn Größe/Zeit nicht zu fi passen.
	ReadAt(ctx context.Context, fi FileInfo, p []byte, off int64) error
	Disconnect()
}

// SimBackend simuliert NAS_MOff_Store mit einem lokalen Ordner: ausschalten,
// Wake-on-LAN mit Hochfahrzeit und begrenzte Geschwindigkeit.
type SimBackend struct {
	Root      string
	BootDelay time.Duration
	BytesPerS int64

	mu          sync.Mutex
	on          bool
	booting     bool
	gen         int
	Wakes       int
	Disconnects int
	ReadBytes   int64
	Reads       []string // Reihenfolge der erstmals gelesenen Dateien
	seen        map[string]bool
	failNext    int // so viele Lesezugriffe reißen ab, weil NAS_MOff_Store ausgeht
}

func (s *SimBackend) SetOnline(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on, s.booting = v, false
	s.gen++
}

func (s *SimBackend) Online(context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on
}

func (s *SimBackend) Wake() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Wakes++
	if s.on || s.booting {
		return nil
	}
	s.booting = true
	gen := s.gen
	time.AfterFunc(s.BootDelay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.gen == gen {
			s.on, s.booting = true, false
		}
	})
	return nil
}

func (s *SimBackend) Disconnect() { s.mu.Lock(); s.Disconnects++; s.mu.Unlock() }

func (s *SimBackend) List(ctx context.Context) ([]FileInfo, error) {
	var out []FileInfo
	err := filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !s.Online(ctx) {
			return ErrOffline
		}
		rel, _ := filepath.Rel(s.Root, p)
		if rel == "." || !(d.IsDir() || d.Type().IsRegular()) {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, FileInfo{filepath.ToSlash(rel), st.Size(), st.ModTime().UnixNano(), d.IsDir()})
		return nil
	})
	return out, err
}

func (s *SimBackend) ReadAt(ctx context.Context, fi FileInfo, p []byte, off int64) error {
	if !s.Online(ctx) {
		return ErrOffline
	}
	f, err := os.Open(filepath.Join(s.Root, filepath.FromSlash(fi.Path))) // nur lesend
	if errors.Is(err, fs.ErrNotExist) {
		return ErrChanged
	} else if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != fi.Size || st.ModTime().UnixNano() != fi.MTime {
		return ErrChanged
	}
	if _, err := io.ReadFull(io.NewSectionReader(f, off, int64(len(p))), p); err != nil {
		return err
	}
	s.mu.Lock()
	if s.failNext > 0 {
		s.failNext--
		s.on = false
		s.gen++
	}
	s.mu.Unlock()
	if s.BytesPerS > 0 {
		time.Sleep(time.Duration(int64(len(p)) * int64(time.Second) / s.BytesPerS))
	}
	if !s.Online(ctx) { // während des Lesens ausgegangen
		return ErrOffline
	}
	s.mu.Lock()
	s.ReadBytes += int64(len(p))
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	if !s.seen[fi.Path] {
		s.seen[fi.Path] = true
		s.Reads = append(s.Reads, fi.Path)
	}
	s.mu.Unlock()
	return nil
}
