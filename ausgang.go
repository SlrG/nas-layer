package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// Ausgang überträgt Dateien aus einem lokalen Ordner auf das NAS und löscht
// die lokale Fassung erst, wenn die Kopie zurückgelesen und gleich ist.
//
// Auf dem NAS wird nie gelöscht, umbenannt oder überschrieben: Dateien werden
// nur neu angelegt (O_EXCL). Eine abgebrochene Übertragung wird fortgesetzt,
// wenn das Vorhandene genau dem Anfang des Originals entspricht. Achtung:
// Share.Rename aus go-smb2 ersetzt vorhandene Ziele, hier nicht verwenden.
type Ausgang struct {
	b      *SMBBackend // eigener Zugang mit Schreibrecht
	root   *os.Root    // Löschen geht technisch nur hier drin
	to     string
	settle time.Duration
	neu    *Neu // gesetzt: Bereich des beschreibbaren Laufwerks

	mu       sync.Mutex
	seen     map[string]seenFile
	problems map[string]string
	pending  int
	scanned  bool
}

type seenFile struct {
	size    int64
	mt      time.Time
	since   time.Time
	retryAt time.Time
}

// OutboxConfig: from ist ein lokaler Ordner, to ein Ordner in der Freigabe.
type OutboxConfig struct {
	From          string     `json:"from"`
	To            string     `json:"to"`
	SMB           *SMBConfig `json:"smb"`
	SettleSeconds float64    `json:"settle_seconds"` // so lange muss eine Datei unverändert sein
}

const outboxRetry = 6 * time.Hour // Probleme nicht ständig prüfen, das hielte das NAS wach

var errConflict = errors.New("am Ziel liegt schon etwas anderes")

func NewAusgang(c OutboxConfig) (*Ausgang, error) {
	b, err := NewSMBBackend(c.SMB)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(c.From)
	if err != nil {
		return nil, err
	}
	s := dur(c.SettleSeconds)
	if c.SettleSeconds == 0 {
		s = time.Minute
	}
	return &Ausgang{b: b, root: r, to: strings.Trim(path.Clean("/"+c.To), "/"), settle: s,
		seen: map[string]seenFile{}, problems: map[string]string{}}, nil
}

// smbName meldet, ob ein Name per SMB unverändert ankommt. Ein \ wäre dort ein
// Ordnertrenner und die Datei läge woanders.
func smbName(n string) bool {
	return !strings.ContainsAny(n, "\\:*?\"<>|") && !strings.HasSuffix(n, ".") && !strings.HasSuffix(n, " ") &&
		!strings.ContainsFunc(n, func(r rune) bool { return r < 32 || r == 0xFFFD })
}

// scan liefert alles, was jetzt übertragen werden kann.
func (a *Ausgang) scan(now time.Time) (ready []string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := map[string]seenFile{}
	a.pending = 0
	err = fs.WalkDir(a.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gerade verschoben
		} else if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && skipName(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if skipName(d.Name()) && !strings.Contains(d.Name(), `\`) {
			return nil
		}
		a.pending++
		if !d.Type().IsRegular() {
			a.problems[p] = "keine normale Datei"
			return nil
		}
		for _, n := range strings.Split(p, "/") {
			if !smbName(n) {
				a.problems[p] = "Name ist per SMB nicht möglich"
				return nil
			}
		}
		st, err := d.Info()
		if err != nil {
			return nil
		}
		s := a.seen[p]
		if s.size != st.Size() || !s.mt.Equal(st.ModTime()) || s.since.IsZero() {
			s = seenFile{size: st.Size(), mt: st.ModTime(), since: now}
		}
		next[p] = s
		if now.Sub(s.since) >= a.settle && !now.Before(s.retryAt) {
			ready = append(ready, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	a.seen, a.scanned = next, true
	for p := range a.problems {
		if _, err := a.root.Lstat(p); err != nil {
			delete(a.problems, p)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return naturalLess(ready[i], ready[j]) })
	return ready, nil
}

// Run überträgt alles Bereite. Bricht bei ausgeschaltetem NAS ab.
func (a *Ausgang) Run(ctx context.Context, ready []string) error {
	defer a.b.Disconnect() // das NAS nicht wach halten
	for _, p := range ready {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := a.move(ctx, p)
		if errors.Is(err, fs.ErrNotExist) {
			if _, e := a.root.Lstat(p); e != nil {
				continue // vom Nutzer wieder weggenommen
			}
		}
		if errors.Is(err, errBusy) {
			continue // gleich noch einmal
		}
		if errors.Is(err, ErrOffline) || ctx.Err() != nil {
			return ErrOffline
		}
		a.mu.Lock()
		if err != nil {
			s := a.seen[p]
			s.retryAt = time.Now().Add(outboxRetry)
			a.seen[p] = s
			a.problems[p] = err.Error()
			log.Printf("Ausgang: %q bleibt liegen: %v", p, err)
		} else {
			delete(a.problems, p)
			delete(a.seen, p)
			a.pending--
			log.Printf("Ausgang: %q übertragen und geprüft", p)
		}
		a.mu.Unlock()
	}
	return nil
}

func offline(err error) error {
	if err != nil && !errors.Is(err, errConflict) && !errors.Is(err, fs.ErrExist) && classify(err) == ErrOffline {
		return ErrOffline
	}
	return err
}

// move überträgt eine Datei, prüft sie und löscht dann die lokale Fassung.
func (a *Ausgang) move(ctx context.Context, p string) error {
	sh, err := a.b.connect(ctx)
	if err != nil {
		return err
	}
	sh = sh.WithContext(ctx)
	f, err := a.root.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("keine normale Datei")
	}
	if a.neu != nil {
		if a.neu.m.ren.blocks(p) {
			return errBusy // die alte Datei dieses Namens zieht erst um
		}
		if a.neu.m.imp != nil {
			if err := a.neu.m.imp.allow(p, f, before.Size()); err != nil {
				return err
			}
		}
		if err := a.neu.begin(p, before); err != nil {
			return err
		}
	}
	dst := join(a.to, p)
	if err := mkdirs(sh, path.Dir(dst)); err != nil {
		return offline(err)
	}
	name := strings.ReplaceAll(dst, "/", `\`)
	if err := a.copyTo(sh, f, before, name); err != nil {
		return err
	}
	if err := same(sh, f, before.Size(), name); err != nil {
		return err
	}
	if a.neu != nil {
		return a.neu.finish(sh, name, p, f, before, func() error { return a.remove(p, before) })
	}
	return a.remove(p, before)
}

// remove löscht die übertragene lokale Fassung, wenn sie noch dieselbe ist.
func (a *Ausgang) remove(p string, before fs.FileInfo) error {
	if _, err := a.root.Lstat(p); err != nil {
		return err
	}
	if !unchanged(a.root, p, before) {
		return errors.New("lokale Datei wurde währenddessen verändert")
	}
	if err := a.root.Remove(p); err != nil {
		return fmt.Errorf("übertragen, aber lokal nicht löschbar: %w", err)
	}
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if a.root.Remove(d) != nil { // löscht nur leere Ordner
			break
		}
	}
	return nil
}

func mkdirs(sh *smb2.Share, d string) error {
	if d == "." || d == "" {
		return nil
	}
	n := strings.ReplaceAll(d, "/", `\`)
	st, err := sh.Stat(n)
	if err == nil {
		if !st.IsDir() {
			return errConflict
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := mkdirs(sh, path.Dir(d)); err != nil {
		return err
	}
	if err := sh.Mkdir(n, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// copyTo legt die Datei neu an oder ergänzt eine abgebrochene Übertragung.
func (a *Ausgang) copyTo(sh *smb2.Share, f *os.File, st fs.FileInfo, name string) error {
	from := int64(0)
	w, err := sh.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if errors.Is(err, fs.ErrExist) {
		have, err := sh.Stat(name)
		if err != nil {
			return offline(err)
		}
		if have.IsDir() || have.Size() > st.Size() {
			return errConflict
		}
		if err := same(sh, f, have.Size(), name); err != nil {
			return err
		}
		if have.Size() == st.Size() {
			return nil // schon da und gleich
		}
		from = have.Size()
		if w, err = sh.OpenFile(name, os.O_WRONLY, 0o666); err != nil {
			return offline(err)
		}
	} else if err != nil {
		return offline(err)
	}
	buf := make([]byte, 4*MB)
	for off := from; off < st.Size(); {
		n := min(int64(len(buf)), st.Size()-off)
		if _, err := io.ReadFull(io.NewSectionReader(f, off, n), buf[:n]); err != nil {
			w.Close()
			return fmt.Errorf("lokales Lesen: %w", err)
		}
		if _, err := w.WriteAt(buf[:n], off); err != nil {
			w.Close()
			return offline(err)
		}
		off += n
	}
	if err := w.Sync(); err != nil {
		w.Close()
		return offline(err)
	}
	if err := w.Close(); err != nil {
		return offline(err)
	}
	if err := sh.Chtimes(name, st.ModTime(), st.ModTime()); err != nil {
		log.Printf("Ausgang: Änderungszeit von %q: %v", name, err)
	}
	return nil
}

// same vergleicht die ersten size Bytes beider Seiten per SHA-256. Die Datei
// am Ziel muss genau so lang sein.
func same(sh *smb2.Share, f *os.File, size int64, name string) error {
	r, err := sh.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return offline(err)
	}
	defer r.Close()
	remote, local := sha256.New(), sha256.New()
	n, err := io.CopyBuffer(struct{ io.Writer }{remote}, struct{ io.Reader }{r}, make([]byte, 4*MB))
	if err != nil {
		return offline(err)
	}
	if _, err := io.Copy(local, io.NewSectionReader(f, 0, size)); err != nil {
		return fmt.Errorf("lokales Lesen: %w", err)
	}
	if n != size || !bytes.Equal(remote.Sum(nil), local.Sum(nil)) {
		return errConflict
	}
	return nil
}

// state: wurde schon nachgesehen, und wartet p noch? Nach einem Neustart ist
// ein altes Problem erst beim nächsten Versuch wieder bekannt.
func (a *Ausgang) state(p string) (scanned, waiting bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, waiting = a.seen[p]
	return a.scanned, waiting
}

// OutboxStatus für die Statusseite.
type OutboxStatus struct {
	Pending  int               `json:"pending"`
	Problems map[string]string `json:"problems"`
}

func (a *Ausgang) Status() OutboxStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := OutboxStatus{a.pending, map[string]string{}}
	for p, e := range a.problems {
		s.Problems[p] = e
	}
	return s
}

// outboxLoop sieht regelmäßig in die lokalen Ordner. Geweckt wird nie, und
// nur wenn etwas wartet, wird überhaupt nach dem NAS gefragt.
func (m *Manager) outboxLoop(as []*Ausgang, every time.Duration) {
	defer m.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for _, a := range as {
			if a.neu != nil && m.ren.due(time.Now()) && m.pw.Begin(m.ctx, false) == nil {
				if err := m.ren.run(m.ctx, a.b); err != nil && m.ctx.Err() == nil {
					log.Printf("Umbenennen unterbrochen, später weiter: %v", err)
				}
				m.pw.End(nil)
			}
			ready, err := a.scan(time.Now())
			if err != nil {
				log.Printf("Ausgang: %v", err)
			}
			if len(ready) == 0 || m.pw.Begin(m.ctx, false) != nil {
				continue
			}
			// Fehler des Schreibzugangs sagen nichts über den Lesezugang.
			if err := a.Run(m.ctx, ready); err != nil && m.ctx.Err() == nil {
				log.Printf("Ausgang: unterbrochen, später weiter: %v", err)
			}
			m.pw.End(nil)
		}
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// StartOutbox richtet die Ausgänge ein.
func (m *Manager) StartOutbox(every time.Duration) error {
	for _, c := range m.cfg.Outbox {
		a, err := NewAusgang(c)
		if err != nil {
			return fmt.Errorf("outbox %s: %w", c.From, err)
		}
		m.outbox = append(m.outbox, a)
	}
	if m.imp != nil {
		m.wg.Add(1)
		go m.imp.loop(every)
	}
	if len(m.outbox) > 0 {
		m.wg.Add(1)
		go m.outboxLoop(m.outbox, every)
	}
	return nil
}
