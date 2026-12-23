package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// WriteConfig: ein zweites, beschreibbares Laufwerk für Programme, die Dateien
// einsortieren (Shoko). Neues liegt zuerst in new und zieht dann aufs NAS um.
type WriteConfig struct {
	Mount         string   `json:"mount"`
	Dirs          []string `json:"dirs"`        // nur hier darf Neues entstehen, z. B. Anime
	New           string   `json:"new"`         // lokaler Ordner für noch nicht Übertragenes
	Credentials   string   `json:"credentials"` // Zugang mit Schreibrecht, gleiche Freigabe wie smb
	SettleSeconds float64  `json:"settle_seconds"`
}

func (w *WriteConfig) check(c *Config, need func(bool, string)) {
	need(c.SMB != nil, "write braucht smb")
	need(w.Mount != "" && w.New != "" && w.Credentials != "", "write braucht mount, new und credentials")
	need(len(w.Dirs) > 0, "write.dirs fehlt (Ordner, in denen Neues entstehen darf)")
	for _, d := range w.Dirs {
		ok := d != "" && d != "." && fs.ValidPath(d) && !strings.Contains(d, `\`)
		need(ok, fmt.Sprintf("write.dirs: %q bitte als Ordner in der Freigabe angeben, ohne / am Anfang und Ende", d))
		if c.SMB != nil && len(c.SMB.Include) > 0 {
			need(slices.ContainsFunc(c.SMB.Include, func(i string) bool { return within(d, strings.Trim(i, "/")) }),
				fmt.Sprintf("write.dirs: %q ist nicht in smb.include enthalten", d))
		}
	}
	dirs := []string{c.Cache, c.Mount, w.Mount, w.New}
	for i, x := range dirs {
		for _, y := range dirs[i+1:] {
			if x != "" && y != "" {
				a, _ := filepath.Abs(x)
				b, _ := filepath.Abs(y)
				need(!inside(a, b) && !inside(b, a), "cache, mount, write.mount und write.new dürfen nicht ineinander liegen")
			}
		}
	}
}

func within(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// Neu hält Dateien, die es nur hier gibt. Sie liegen als normale Dateien in
// einem eigenen Ordner, nie im Cache: Dort wird aufgeräumt, hier nicht.
// Einziger Weg hinaus ist finish nach bestätigter Prüfsumme.
type Neu struct {
	m    *Manager
	root *os.Root
	dir  string
	dirs []string

	mu      sync.Mutex      // hält Umbenennen, Öffnen und Abschließen auseinander
	begun   map[string]bool // auf dem NAS angefangen: Name und Inhalt stehen fest
	writers map[uint64]int  // Inode -> zum Schreiben offen

	paths sync.Map // Inode -> *atomic.Pointer[string], für die Knoten beider Laufwerke
}

func (u *Neu) pathOf(ino uint64) *atomic.Pointer[string] {
	p, _ := u.paths.LoadOrStore(ino, &atomic.Pointer[string]{})
	return p.(*atomic.Pointer[string])
}

var errBusy = errors.New("wird noch geschrieben")

func (m *Manager) openNeu(w *WriteConfig) (*Neu, error) {
	r, err := os.OpenRoot(w.New)
	if err != nil {
		return nil, err
	}
	u := &Neu{m: m, root: r, dir: w.New, dirs: w.Dirs, begun: map[string]bool{}, writers: map[uint64]int{}}
	if err := m.st.readJSON("begun.json", &u.begun); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("begun.json: %w", err)
	}
	for p := range u.begun {
		if _, err := r.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			delete(u.begun, p)
		}
	}
	return u, nil
}

func (u *Neu) covers(p string) bool {
	return slices.ContainsFunc(u.dirs, func(d string) bool { return within(p, d) })
}

func (u *Neu) lstat(p string) (fs.FileInfo, bool) {
	if u == nil || !u.covers(p) {
		return nil, false
	}
	st, err := u.root.Lstat(p)
	return st, err == nil && (st.IsDir() || st.Mode().IsRegular())
}

func inode(st fs.FileInfo) uint64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return s.Ino
	}
	return 0
}

// entry ist ein Eintrag, wie ihn das Laufwerk zeigt.
type entry struct {
	FileInfo
	f   *file  // im Cache bekannt
	ino uint64 // sonst: Inode der neuen Datei oder des neuen Ordners
}

// look sucht erst Neues, dann Bekanntes. Beim Abschließen entsteht erst der
// bekannte Eintrag, dann verschwindet der neue: Es gibt nie eine Lücke.
func (m *Manager) look(p string) (entry, bool) {
	st, isNew := m.neu.lstat(p)
	if isNew && !st.IsDir() {
		return entry{FileInfo{p, st.Size(), st.ModTime().UnixNano(), false}, nil, inode(st)}, true
	}
	if fi, f, ok := m.find(p); ok {
		return entry{fi, f, 0}, true
	}
	if isNew {
		return entry{FileInfo{p, 0, st.ModTime().UnixNano(), true}, nil, inode(st)}, true
	}
	return entry{}, false
}

// names listet einen Ordner, Bekanntes und Neues zusammen.
func (m *Manager) names(p string) ([]string, bool) {
	var local []string
	if st, ok := m.neu.lstat(p); ok && st.IsDir() { // vor dem Bekannten lesen, siehe look
		if d, err := m.neu.root.Open(p); err == nil {
			local, _ = d.Readdirnames(-1)
			d.Close()
		}
	}
	m.mu.RLock()
	known, ok := m.dirs[p]
	m.mu.RUnlock()
	if len(local) == 0 {
		_, isNew := m.neu.lstat(p)
		return known, ok || isNew
	}
	all := append(slices.Clone(known), local...)
	slices.Sort(all)
	return slices.Compact(all), true
}

func (u *Neu) begunBelow(p string) bool {
	for b := range u.begun {
		if within(b, p) {
			return true
		}
	}
	return false
}

// place prüft, ob p neu entstehen darf, und legt die Ordner darüber an.
func (u *Neu) place(p string) error {
	d, n := path.Split(p)
	d = strings.TrimSuffix(d, "/")
	if d == "" || !u.covers(d) {
		return syscall.EROFS
	}
	if len(n) > 255 {
		return syscall.ENAMETOOLONG
	}
	if !smbName(n) || skipName(n) {
		return syscall.EINVAL // käme auf dem NAS nicht unverändert an
	}
	if e, ok := u.m.look(d); !ok {
		return syscall.ENOENT
	} else if !e.Dir {
		return syscall.ENOTDIR
	}
	if _, ok := u.m.look(p); ok {
		return syscall.EEXIST
	}
	return u.root.MkdirAll(d, 0o755)
}

func (u *Neu) create(p string) (*newHandle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.place(p); err != nil {
		return nil, err
	}
	f, err := u.root.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	return u.handle(f, true)
}

func (u *Neu) handle(f *os.File, write bool) (*newHandle, error) {
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	h := &newHandle{u: u, f: f}
	if write {
		h.ino = inode(st)
		u.writers[h.ino]++
	}
	return h, nil
}

func (u *Neu) open(p string, write bool) (*newHandle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	flag := os.O_RDONLY
	if write {
		if flag = os.O_RDWR; u.begun[p] {
			return nil, syscall.EBUSY
		}
	}
	f, err := u.root.OpenFile(p, flag, 0)
	if err != nil {
		return nil, err
	}
	return u.handle(f, write)
}

func (u *Neu) mkdir(p string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.place(p); err != nil {
		return err
	}
	return u.root.Mkdir(p, 0o755)
}

// mine: gibt es p nur hier? Alles andere gehört dem NAS und bleibt unberührt.
func (u *Neu) mine(p string) error {
	if e, ok := u.m.look(p); !ok {
		return syscall.ENOENT
	} else if e.ino == 0 {
		return syscall.EROFS
	}
	return nil
}

// unlink löscht eine Datei, weil ein Programm es über das Laufwerk verlangt.
func (u *Neu) unlink(p string) error {
	if e, ok := u.m.look(p); ok && e.ino == 0 {
		return u.m.ren.unlink(p)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.mine(p); err != nil {
		return err
	}
	if st, ok := u.lstat(p); !ok || st.IsDir() {
		return syscall.EISDIR
	}
	if u.m.cfg.NoDelete {
		return syscall.EPERM
	}
	if u.begun[p] { // auf dem NAS liegt schon ein Teil
		return syscall.EBUSY
	}
	log.Printf("Über das Laufwerk gelöscht, noch nicht übertragen: %q", p)
	return u.root.Remove(p)
}

func (u *Neu) rmdir(p string) error {
	if e, ok := u.m.look(p); ok && e.ino == 0 && e.Dir {
		return u.m.ren.rmdir(p)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.mine(p); err != nil {
		return err
	}
	if st, ok := u.lstat(p); !ok || !st.IsDir() {
		return syscall.ENOTDIR
	}
	return u.root.Remove(p) // nur leere Ordner
}

// rename ersetzt nie etwas Vorhandenes.
func (u *Neu) rename(from, to string) error {
	if e, ok := u.m.look(from); ok && e.ino == 0 {
		return u.m.ren.rename(from, to)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.mine(from); err != nil {
		return err
	}
	if slices.Contains(u.dirs, from) {
		return syscall.EROFS
	}
	if u.begunBelow(from) {
		return syscall.EBUSY
	}
	if err := u.place(to); err != nil {
		return err
	}
	return u.root.Rename(from, to)
}

func (u *Neu) setattr(p string, size *uint64, mtime *time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.mine(p); err != nil {
		return err
	}
	if size == nil && mtime == nil {
		return nil // Rechte und Besitzer gibt es hier nicht
	}
	if u.begun[p] {
		return syscall.EBUSY
	}
	if size != nil {
		f, err := u.root.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(int64(*size)), f.Close()); err != nil {
			return err
		}
	}
	if mtime != nil {
		return u.root.Chtimes(p, *mtime, *mtime)
	}
	return nil
}

func (u *Neu) saveBegun() error { return u.m.st.writeAtomic("begun.json", u.begun) }

func unchanged(r *os.Root, p string, before fs.FileInfo) bool {
	st, err := r.Lstat(p)
	return err == nil && os.SameFile(before, st) && st.Size() == before.Size() && st.ModTime().Equal(before.ModTime())
}

// begin sperrt Schreiben und Umbenennen, bevor auf dem NAS etwas entsteht.
// Sonst bliebe dort eine Datei unter dem alten Namen zurück.
func (u *Neu) begin(p string, before fs.FileInfo) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.writers[inode(before)] > 0 || !unchanged(u.root, p, before) {
		return errBusy
	}
	if u.begun[p] {
		return nil
	}
	u.begun[p] = true
	if err := u.saveBegun(); err != nil {
		delete(u.begun, p)
		return err
	}
	return nil
}

// finish macht aus der übertragenen und geprüften Datei eine normale Datei im
// Cache und entfernt erst danach die neue Fassung.
func (u *Neu) finish(sh *smb2.Share, name, p string, f *os.File, before fs.FileInfo, remove func() error) error {
	st, err := sh.Stat(name)
	if err != nil {
		return offline(err)
	}
	m := u.m
	m.syncMu.Lock() // sonst könnte ein laufender Abgleich die Datei wieder austragen
	defer m.syncMu.Unlock()
	fi := FileInfo{p, st.Size(), st.ModTime().UnixNano(), false}
	m.mu.RLock()
	old := m.files[p]
	m.mu.RUnlock()
	x := old
	if old == nil || old.info() != fi {
		x = m.seed(fi, f)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !unchanged(u.root, p, before) {
		if x != old {
			m.unreserve(m.st.drop(x))
		}
		return errors.New("lokale Datei wurde währenddessen verändert")
	}
	if x != old {
		if err := m.adopt(x); err != nil {
			log.Printf("Dateiliste speichern: %v", err) // der nächste Abgleich holt es nach
		}
		if old != nil {
			m.unreserve(m.st.drop(old))
		}
	}
	if err := remove(); err != nil {
		return err
	}
	delete(u.begun, p)
	if err := u.saveBegun(); err != nil {
		log.Printf("begun.json: %v", err)
	}
	if isVideo(p) && !m.cfg.keepWhole(fi) {
		m.q.add(&job{kind: jobHead, f: x, before: time.Now()}) // Vorlauf bestimmen
	}
	return nil
}

// seed legt eine Cache-Kopie aus der lokalen Fassung an. Fehlt der Platz,
// bleibt sie leer und wird wie jede andere Datei geladen.
func (m *Manager) seed(fi FileInfo, src *os.File) *file {
	now := time.Now()
	if m.reserve(fi.Size, now) != nil {
		return newFile(fi)
	}
	x := newFile(fi)
	err := m.st.acquire(x)
	if err == nil {
		var n int64
		if n, err = io.Copy(x.data, io.NewSectionReader(src, 0, fi.Size)); err == nil && n != fi.Size {
			err = io.ErrUnexpectedEOF
		}
		if err == nil {
			x.mu.Lock()
			for b := range blocks(fi.Size) {
				x.e.Have[b/8] |= 1 << (b % 8)
			}
			x.e.LastUse = now.UnixNano()
			x.dirty++
			x.mu.Unlock()
		}
		m.st.release(x)
	}
	if err != nil {
		log.Printf("Cache-Kopie von %q: %v", fi.Path, err)
		m.st.drop(x)
		m.unreserve(fi.Size)
		return newFile(fi)
	}
	return x
}

// adopt nimmt eine Datei in die Dateiliste auf. Aufrufer hält syncMu.
func (m *Manager) adopt(x *file) error {
	p := x.info().Path
	m.mu.Lock()
	files, dirs, infos := maps.Clone(m.files), maps.Clone(m.dirs), maps.Clone(m.infos) // andere lesen die alten weiter
	files[p] = x
	for c := p; c != ""; {
		d, n := path.Split(c)
		d = strings.TrimSuffix(d, "/")
		if !slices.Contains(dirs[d], n) {
			s := append(slices.Clone(dirs[d]), n)
			slices.Sort(s)
			dirs[d] = s
		}
		if _, ok := infos[d]; d != "" && !ok {
			infos[d] = FileInfo{Path: d, MTime: time.Now().UnixNano(), Dir: true}
		}
		c = d
	}
	m.files, m.dirs, m.infos = files, dirs, infos
	m.mu.Unlock()
	return m.saveIndex()
}

func (m *Manager) saveIndex() error {
	m.mu.RLock()
	files, infos := m.files, m.infos // werden nie verändert, nur ausgetauscht
	m.mu.RUnlock()
	idx := make([]FileInfo, 0, len(files)+len(infos))
	for _, fi := range infos {
		idx = append(idx, fi)
	}
	for _, f := range files {
		idx = append(idx, f.info())
	}
	return m.st.writeAtomic("index.json", idx)
}

// StartWrite richtet den Bereich für Neues ein. Vor Mount aufrufen.
func (m *Manager) StartWrite() error {
	w := m.cfg.Write
	if w == nil {
		return nil
	}
	u, err := m.openNeu(w)
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	c := *m.cfg.SMB
	c.Credentials = w.Credentials
	s := w.SettleSeconds
	if s == 0 {
		s = 600 // Shoko benennt oft kurz nach dem Einsortieren noch um
	}
	a, err := NewAusgang(OutboxConfig{From: w.New, SMB: &c, SettleSeconds: s})
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	a.neu, m.neu = u, u
	m.outbox = append(m.outbox, a)
	return nil
}
