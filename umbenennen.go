package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// change ist eine Änderung an Vorhandenem, die auf dem NAS noch aussteht.
type change struct {
	From        string
	To          string // leer: From soll weg, ein leerer Ordner oder mit Delete eine Datei
	Delete      bool   `json:",omitempty"`
	Size, MTime int64  // daran wird die Datei auf dem NAS wiedererkannt
}

// Renamer merkt sich, was ein Programm über das beschreibbare Laufwerk an Dateien
// umbenennt oder löscht, die schon auf dem NAS liegen. Von sich aus löscht hier
// nichts. Im Layer gilt es sofort, auf dem NAS wird er nachgeholt, sobald es
// an ist. Er steht als Backend vor dem echten: Bis dahin wird beim Lesen der
// neue Name in den alten übersetzt und beim Auflisten der alte in den neuen.
//
// Reihenfolge der Sperren: syncMu, neu.mu, mu.
type Renamer struct {
	Backend
	m *Manager

	mu       sync.Mutex
	list     []change // in dieser Reihenfolge auszuführen
	problems map[string]string
	pause    time.Duration // wächst, solange etwas klemmt: das NAS nicht wach halten
	next     time.Time
}

func (m *Manager) openRenamer(be Backend) (*Renamer, error) {
	r := &Renamer{Backend: be, m: m, problems: map[string]string{}}
	if err := m.st.readJSON("renames.json", &r.list); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("renames.json: %w", err)
	}
	return r, nil
}

func (r *Renamer) save() error { return r.m.st.writeAtomic("renames.json", r.list) } // Aufrufer hält mu

// onNAS liefert den Namen, unter dem p gerade auf dem NAS liegt.
func (r *Renamer) onNAS(p string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.list {
		if c.To == p {
			return c.From
		}
	}
	return p
}

func (r *Renamer) ReadAt(ctx context.Context, fi FileInfo, p []byte, off int64) error {
	for {
		x := fi
		x.Path = r.onNAS(fi.Path)
		err := r.Backend.ReadAt(ctx, x, p, off)
		if errors.Is(err, ErrChanged) && r.onNAS(fi.Path) != x.Path {
			continue // wurde gerade auf dem NAS umbenannt
		}
		return err
	}
}

func (r *Renamer) List(ctx context.Context) ([]FileInfo, error) {
	idx, err := r.Backend.List(ctx)
	if err != nil {
		return nil, err
	}
	return r.apply(idx, false), nil
}

// apply zeigt eine Dateiliste so, wie sie nach allen Änderungen aussieht. Was
// schon ausgeführt ist oder nicht mehr passt, bleibt unverändert. saved: idx ist
// die gespeicherte Liste, in der höchstens die letzte Änderung noch fehlt.
func (r *Renamer) apply(idx []FileInfo, saved bool) []FileInfo {
	r.mu.Lock()
	list := slices.Clone(r.list)
	r.mu.Unlock()
	if saved {
		list = slices.DeleteFunc(list, r.reused)
	}
	if len(list) == 0 {
		return idx
	}
	have := make(map[string]FileInfo, len(idx))
	for _, fi := range idx {
		have[fi.Path] = fi
	}
	try := func(c change) bool {
		fi, ok := have[c.From]
		if c.Delete {
			if ok && c.is(fi) {
				delete(have, c.From)
				return true
			}
			return false
		}
		if c.To == "" {
			if ok && fi.Dir && !slices.ContainsFunc(idx, func(x FileInfo) bool {
				_, still := have[x.Path]
				return still && strings.HasPrefix(x.Path, c.From+"/")
			}) {
				delete(have, c.From)
				return true
			}
			return false
		}
		if _, taken := have[c.To]; !ok || taken || !c.is(fi) {
			return false
		}
		delete(have, c.From)
		fi.Path = c.To
		have[c.To] = fi
		for d := path.Dir(c.To); d != "."; d = path.Dir(d) {
			if _, ok := have[d]; !ok {
				have[d] = FileInfo{Path: d, MTime: fi.MTime, Dir: true}
			}
		}
		return true
	}
	for more := true; more; { // eine Änderung kann der nächsten erst Platz machen
		more = false
		list = slices.DeleteFunc(list, func(c change) bool {
			done := try(c)
			more = more || done
			return done
		})
	}
	out := make([]FileInfo, 0, len(have))
	for _, fi := range have {
		out = append(out, fi)
	}
	slices.SortFunc(out, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// reused: Das Gelöschte ist im Layer sicher schon ausgetragen, denn unter seinem
// Namen steht dort inzwischen eine umbenannte Datei.
func (r *Renamer) reused(c change) bool {
	return c.Delete && slices.ContainsFunc(r.list, func(x change) bool { return x.To == c.From })
}

func (c *change) is(fi FileInfo) bool { return !fi.Dir && fi.Size == c.Size && fi.MTime == c.MTime }

// restore gleicht nach einem Absturz die Cache-Kopien an.
func (r *Renamer) restore(have map[string]*file) {
	for _, c := range r.list {
		f := have[c.From]
		if r.reused(c) {
			continue
		}
		if c.Delete && f != nil && c.is(f.info()) {
			r.m.st.drop(f)
			delete(have, c.From)
			continue
		}
		if c.To == "" || f == nil || have[c.To] != nil || !c.is(f.info()) {
			continue
		}
		if r.m.setPath(f, c.To) == nil {
			delete(have, c.From)
			have[c.To] = f
		}
	}
}

// setPath gibt einer Cache-Kopie einen neuen Namen, die Daten bleiben liegen.
func (m *Manager) setPath(f *file, p string) error {
	if err := m.st.acquire(f); err != nil {
		return err
	}
	f.mu.Lock()
	f.e.Path = p
	f.dirty++
	f.mu.Unlock()
	m.st.release(f)
	return nil
}

// unlist nimmt p aus der Dateiliste, ohne die Cache-Kopie anzufassen.
func (m *Manager) unlist(p string) {
	d, n := path.Split(p)
	d = strings.TrimSuffix(d, "/")
	m.mu.Lock()
	defer m.mu.Unlock()
	files, dirs, infos := maps.Clone(m.files), maps.Clone(m.dirs), maps.Clone(m.infos) // andere lesen die alten weiter
	delete(files, p)
	delete(dirs, p)
	delete(infos, p)
	dirs[d] = slices.DeleteFunc(slices.Clone(dirs[d]), func(x string) bool { return x == n })
	m.files, m.dirs, m.infos = files, dirs, infos
}

// rename benennt eine Datei um, die auf dem NAS liegt. Ersetzt nie etwas.
func (r *Renamer) rename(from, to string) error {
	m, u := r.m, r.m.neu
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := m.look(from)
	if !ok {
		return syscall.ENOENT
	}
	if e.f == nil || !u.covers(from) { // ganze Ordner nicht, Shoko verschiebt einzeln
		return syscall.EROFS
	}
	if err := u.place(to); err != nil {
		return err
	}
	defer prune(u.root, path.Dir(to)) // place legt den Ordner auch hier an
	fi := e.f.info()

	r.mu.Lock()
	old := slices.Clone(r.list)
	i := slices.IndexFunc(r.list, func(c change) bool { return c.To == from })
	switch busy := slices.ContainsFunc(r.list, func(c change) bool { return c.From == to && c.To != "" }); {
	case i >= 0 && r.list[i].From == to: // wieder wie auf dem NAS
		r.list = slices.Delete(r.list, i, i+1)
	case i >= 0 && busy: // ginge auf dem NAS nur im Kreis
		r.mu.Unlock()
		return syscall.EBUSY
	case i >= 0:
		r.list[i].To = to
	default:
		r.list = append(r.list, change{From: from, To: to, Size: fi.Size, MTime: fi.MTime})
	}
	err := r.save()
	if err != nil {
		r.list = old
	}
	r.pause, r.next = 0, time.Time{}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.setPath(e.f, to); err != nil {
		log.Printf("Cache-Kopie von %q: %v", to, err)
	}
	m.unlist(from)
	if err := m.adopt(e.f); err != nil {
		log.Printf("Dateiliste speichern: %v", err)
	}
	if m.imp != nil {
		m.imp.renamed(from, to)
	}
	return nil
}

// unlink löscht eine Datei, die auf dem NAS liegt, weil ein Programm es über das
// beschreibbare Laufwerk verlangt.
func (r *Renamer) unlink(p string) error {
	m, u := r.m, r.m.neu
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := m.look(p)
	if !ok {
		return syscall.ENOENT
	}
	if e.Dir {
		return syscall.EISDIR
	}
	if m.cfg.NoDelete {
		return syscall.EPERM
	}
	if e.f == nil || !u.covers(p) {
		return syscall.EROFS
	}
	fi := e.f.info()
	c := change{From: p, Delete: true, Size: fi.Size, MTime: fi.MTime}
	r.mu.Lock()
	old := slices.Clone(r.list)
	if i := slices.IndexFunc(r.list, func(x change) bool { return x.To == p }); i >= 0 {
		c.From = r.list[i].From // auf dem NAS noch unter dem alten Namen
		r.list[i] = c
	} else {
		r.list = append(r.list, c)
	}
	err := r.save()
	if err != nil {
		r.list = old
	}
	r.pause, r.next = 0, time.Time{}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("Über das Laufwerk gelöscht: %q", p)
	m.unlist(p)
	m.unreserve(m.st.drop(e.f))
	if err := m.saveIndex(); err != nil {
		log.Printf("Dateiliste speichern: %v", err)
	}
	return nil
}

// rmdir entfernt einen Ordner, der im Layer leer ist. Auf dem NAS verschwindet
// er nur, wenn er auch dort leer ist.
func (r *Renamer) rmdir(p string) error {
	m, u := r.m, r.m.neu
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.covers(p) || slices.Contains(u.dirs, p) {
		return syscall.EROFS
	}
	if e, ok := m.look(p); !ok {
		return syscall.ENOENT
	} else if !e.Dir {
		return syscall.ENOTDIR
	}
	if n, _ := m.names(p); len(n) > 0 {
		return syscall.ENOTEMPTY
	}
	r.mu.Lock()
	r.list = append(r.list, change{From: p})
	err := r.save()
	if err != nil {
		r.list = r.list[:len(r.list)-1]
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	u.root.Remove(p) // nur ein leerer Ordner
	m.unlist(p)
	if err := m.saveIndex(); err != nil {
		log.Printf("Dateiliste speichern: %v", err)
	}
	return nil
}

// blocks: Unter diesem Namen liegt auf dem NAS noch die alte Datei.
func (r *Renamer) blocks(p string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.list, func(c change) bool { return (c.To != "" || c.Delete) && strings.EqualFold(c.From, p) })
}

func (r *Renamer) due(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list) > 0 && !now.Before(r.next)
}

// run holt die Änderungen auf dem NAS nach.
func (r *Renamer) run(ctx context.Context, b *SMBBackend) error {
	defer b.Disconnect()
	sh, err := b.connect(ctx)
	if err != nil {
		return err
	}
	sh = sh.WithContext(ctx)
	refresh, stuck, moved := false, false, false
	for i := 0; ; {
		r.m.syncMu.Lock() // hält Abgleich und weitere Umbenennungen fern
		r.mu.Lock()
		if i >= len(r.list) && stuck && moved { // vielleicht ist jetzt Platz
			i, stuck, moved = 0, false, false
		}
		if i >= len(r.list) {
			r.mu.Unlock()
			r.m.syncMu.Unlock()
			break
		}
		c := r.list[i]
		r.mu.Unlock()
		done, err := r.do(sh, c)
		if errors.Is(err, ErrOffline) || ctx.Err() != nil {
			r.m.syncMu.Unlock()
			return ErrOffline
		}
		r.mu.Lock()
		if done {
			r.list = slices.Delete(r.list, i, i+1)
			if e := r.save(); e != nil {
				log.Printf("renames.json: %v", e)
			}
			delete(r.problems, c.From)
			refresh = refresh || err != nil
			moved = true
		} else {
			i++
			stuck = true
		}
		if err != nil {
			if r.problems[c.From] != err.Error() {
				log.Printf("Nachholen auf dem NAS, %q nach %q: %v", c.From, c.To, err)
			}
			r.problems[c.From] = err.Error()
		}
		r.mu.Unlock()
		r.m.syncMu.Unlock()
	}
	r.mu.Lock()
	if r.pause = min(max(2*r.pause, time.Minute), outboxRetry); !stuck {
		r.pause = 0
	}
	r.next = time.Now().Add(r.pause)
	r.mu.Unlock()
	if refresh { // zeigen, was wirklich auf dem NAS liegt
		return r.m.Sync(true)
	}
	return nil
}

// do führt eine Änderung aus. done: erledigt oder endgültig nicht möglich.
func (r *Renamer) do(sh *smb2.Share, c change) (done bool, err error) {
	win := func(p string) string { return strings.ReplaceAll(p, "/", `\`) }
	st, err := sh.Stat(win(c.From))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, offline(err)
	}
	if c.Delete {
		if err != nil {
			return true, nil // schon weg
		}
		if !c.is(FileInfo{Size: st.Size(), MTime: st.ModTime().UnixNano(), Dir: st.IsDir()}) {
			return true, errors.New("die Datei wurde inzwischen auf dem NAS verändert und deshalb nicht gelöscht")
		}
		if b, ok := r.Backend.(*SMBBackend); ok {
			b.letGo(c.From)
		}
		if err := sh.Remove(win(c.From)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, offline(err)
		}
		log.Printf("Auf dem NAS gelöscht: %q", c.From)
		return true, nil
	}
	if c.To == "" {
		if err == nil && st.IsDir() {
			if err := sh.Remove(win(c.From)); err != nil && offline(err) == ErrOffline {
				return false, ErrOffline
			}
		}
		return true, nil // nicht leer: bleibt einfach stehen
	}
	same := func(st fs.FileInfo) bool {
		return c.is(FileInfo{Size: st.Size(), MTime: st.ModTime().UnixNano(), Dir: st.IsDir()})
	}
	fold := strings.EqualFold(c.From, c.To) // nur Groß- und Kleinschreibung
	var at fs.FileInfo
	if !fold {
		var e error
		if at, e = sh.Stat(win(c.To)); e != nil && !errors.Is(e, fs.ErrNotExist) {
			return false, offline(e)
		} else if e != nil {
			at = nil
		}
	}
	if err != nil || !same(st) {
		if at != nil && same(at) {
			return true, nil // vor einem Absturz schon umbenannt
		}
		return true, errors.New("die Datei wurde inzwischen auf dem NAS verändert, der neue Name gilt nicht")
	}
	if at != nil { // Share.Rename würde ersetzen
		if r.blocks(c.To) {
			return false, nil // wird selbst noch umbenannt
		}
		return true, errors.New("unter dem neuen Namen liegt auf dem NAS schon etwas anderes")
	}
	if err := mkdirs(sh, path.Dir(c.To)); err != nil {
		return false, offline(err)
	}
	if b, ok := r.Backend.(*SMBBackend); ok {
		b.letGo(c.From)
	}
	if err := sh.Rename(win(c.From), win(c.To)); err != nil {
		return false, offline(err) // zum Beispiel gerade geöffnet
	}
	log.Printf("Auf dem NAS umbenannt: %q in %q", c.From, c.To)
	return true, nil
}

func (r *Renamer) status() (pending int, problems map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list), maps.Clone(r.problems)
}
