package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Manager struct {
	outbox []*Ausgang // nur beim Start gesetzt
	tg     *Telegram  // ebenso
	imp    *Import    // ebenso
	neu    *Neu       // ebenso, nil ohne beschreibbares Laufwerk
	ren    *Renamer   // Umbenennen von Vorhandenem, nur mit neu
	cfg    Config
	st     *Store
	be     Backend
	pw     *Power
	q      *queue
	ctx    context.Context
	end    context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.RWMutex
	files map[string]*file
	dirs  map[string][]string // Ordner -> Namen
	infos map[string]FileInfo // nur Ordner

	spaceMu sync.Mutex
	used    int64
	limit   int64

	demand atomic.Int32 // Zuschauer, die gerade auf Daten warten

	waitMu  sync.Mutex
	waits   map[int64]time.Time
	waitSeq int64

	playMu sync.Mutex
	plays  map[*file]bool
	recent map[string]*file // Serie -> zuletzt geschaute Folge
	recAt  map[string]time.Time

	syncMu   sync.Mutex
	lastSync time.Time
}

func NewManager(cfg Config, be Backend) (*Manager, error) {
	st, err := OpenStore(cfg.Cache, cfg.Source)
	if err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, st: st, be: be, q: newQueue(), limit: int64(cfg.LimitGB * 1e9),
		files: map[string]*file{}, dirs: map[string][]string{"": nil}, infos: map[string]FileInfo{},
		waits: map[int64]time.Time{}, plays: map[*file]bool{}, recent: map[string]*file{}, recAt: map[string]time.Time{}}
	m.ctx, m.end = context.WithCancel(context.Background())
	m.pw = &Power{b: be, name: cfg.SourceName, timeout: dur(cfg.WakeTimeoutSecs), idle: dur(cfg.IdleSeconds),
		poll: min(time.Second, max(dur(cfg.WakeTimeoutSecs)/200, 5*time.Millisecond)), onOnline: m.onOnline, bootEst: 2 * time.Minute}
	var boot float64
	if st.readJSON("boot.json", &boot) == nil && boot > 0 {
		m.pw.bootEst = dur(boot)
	}
	m.pw.onBoot = func(d time.Duration) {
		if err := st.writeAtomic("boot.json", d.Seconds()); err != nil {
			log.Printf("Hochfahrzeit speichern: %v", err)
		}
	}

	entries, err := st.loadEntries()
	if err != nil {
		return nil, err
	}
	if cfg.Write != nil {
		if m.ren, err = m.openRenamer(be); err != nil {
			return nil, err
		}
		m.be = m.ren
		m.ren.restore(entries)
	}
	var idx []FileInfo
	if err := st.readJSON("index.json", &idx); err == nil {
		if m.ren != nil {
			idx = m.ren.apply(idx, true)
		}
		m.setIndex(idx, entries)
	}
	for p, f := range entries {
		if m.files[p] != f {
			st.drop(f) // passt nicht mehr zur Dateiliste
		} else {
			m.used += f.bytes()
		}
	}
	for range max(1, cfg.Workers) {
		m.wg.Add(1)
		go m.worker()
	}
	go m.pw.idleLoop(m.ctx)
	go m.watchLoop()
	return m, nil
}

func (m *Manager) Close() {
	m.end()
	m.q.close()
	m.wg.Wait()
	m.mu.RLock()
	for _, f := range m.files { // noch offene Dateien, sonst sichert sie release
		f.mu.Lock()
		if err := m.st.saveLocked(f); err != nil {
			log.Printf("Cache-Kopie von %q: %v", f.e.Path, err)
		}
		f.mu.Unlock()
	}
	m.mu.RUnlock()
	m.be.Disconnect()
}

// setIndex baut den Verzeichnisbaum neu; have liefert bereits bekannte Dateien.
func (m *Manager) setIndex(idx []FileInfo, have map[string]*file) {
	files, dirs, infos := map[string]*file{}, map[string][]string{"": nil}, map[string]FileInfo{}
	for _, fi := range idx {
		d, n := path.Split(fi.Path)
		d = strings.TrimSuffix(d, "/")
		dirs[d] = append(dirs[d], n)
		if fi.Dir {
			infos[fi.Path] = fi
			if _, ok := dirs[fi.Path]; !ok {
				dirs[fi.Path] = nil
			}
			continue
		}
		if f := have[fi.Path]; f != nil && f.info().Size == fi.Size && f.info().MTime == fi.MTime {
			files[fi.Path] = f
		} else {
			files[fi.Path] = newFile(fi)
		}
	}
	for _, v := range dirs {
		sort.Strings(v)
	}
	m.mu.Lock()
	m.files, m.dirs, m.infos = files, dirs, infos
	m.mu.Unlock()
}

func (f *file) info() FileInfo { f.mu.Lock(); defer f.mu.Unlock(); return f.e.FileInfo }

func (m *Manager) onOnline() {
	if err := m.Sync(false); err != nil && !errors.Is(err, ErrOffline) {
		log.Printf("Abgleich: %v", err)
	}
	m.fillBase()
}

// Sync gleicht die Dateiliste ab. Weckt nie. Schlägt das Auflisten fehl,
// bleibt der alte Stand unverändert.
func (m *Manager) Sync(force bool) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	if !force && time.Since(m.lastSync) < dur(m.cfg.SyncMinSeconds) {
		return nil
	}
	if err := m.pw.Begin(m.ctx, false); err != nil {
		return err
	}
	idx, err := m.be.List(m.ctx)
	m.pw.End(err)
	if err != nil {
		return err
	}
	m.mu.RLock()
	old := make(map[string]*file, len(m.files))
	for p, f := range m.files {
		old[p] = f
	}
	m.mu.RUnlock()
	if len(idx) == 0 && len(old) > 0 {
		return errors.New("Quelle liefert eine leere Liste, behalte den alten Stand")
	}

	// Verschwundene und neue Dateien; Umbenanntes (Shoko) wird wiedererkannt.
	type ident struct{ size, mtime int64 }
	gone := map[string]*file{}
	for p, f := range old {
		gone[p] = f
	}
	fresh := map[ident][]FileInfo{}
	for _, fi := range idx {
		if fi.Dir {
			continue
		}
		if f := old[fi.Path]; f != nil && f.info() == fi {
			delete(gone, fi.Path)
		} else {
			k := ident{fi.Size, fi.MTime}
			fresh[k] = append(fresh[k], fi)
		}
	}
	lost := map[ident][]*file{}
	for _, f := range gone {
		i := f.info()
		lost[ident{i.Size, i.MTime}] = append(lost[ident{i.Size, i.MTime}], f)
	}
	moved := 0
	for k, fs := range lost {
		if len(fs) == 1 && len(fresh[k]) == 1 && m.sameContent(fs[0], fresh[k][0]) {
			f, from := fs[0], fs[0].info().Path
			if m.st.acquire(f) != nil {
				continue
			}
			f.mu.Lock()
			f.e.Path = fresh[k][0].Path
			f.dirty++
			f.mu.Unlock()
			m.st.release(f)
			old[fresh[k][0].Path] = f
			delete(gone, from)
			moved++
		}
	}
	m.setIndex(idx, old)
	if err := m.st.writeAtomic("index.json", idx); err != nil {
		return err
	}
	for _, f := range gone {
		m.unreserve(m.st.drop(f))
	}
	m.lastSync = time.Now()
	log.Printf("Dateiliste abgeglichen: %d Einträge, %d umbenannt, %d entfallen", len(idx), moved, len(gone))
	return nil
}

// sameContent vergleicht einen vorhandenen Block mit der Quelle.
func (m *Manager) sameContent(f *file, fi FileInfo) bool {
	f.mu.Lock()
	b := int64(-1)
	for i := range blocks(f.e.Size) {
		if f.has(i) {
			b = i
			break
		}
	}
	var n int64
	if b >= 0 {
		n = f.blockLen(b)
	}
	f.mu.Unlock()
	if b < 0 || m.st.acquire(f) != nil {
		return false
	}
	defer m.st.release(f)
	x, y := make([]byte, n), make([]byte, n)
	if _, err := f.data.ReadAt(x, b*blockSize); err != nil {
		return false
	}
	if m.pw.Begin(m.ctx, false) != nil {
		return false
	}
	err := m.be.ReadAt(m.ctx, fi, y, b*blockSize)
	m.pw.End(err)
	return err == nil && bytes.Equal(x, y)
}

// fillBase plant alles ein, was dauerhaft im Cache liegen soll und noch fehlt.
func (m *Manager) fillBase() {
	m.mu.RLock()
	paths := make([]string, 0, len(m.files))
	for p := range m.files {
		paths = append(paths, p)
	}
	fs := m.files
	m.mu.RUnlock()
	sort.Slice(paths, func(i, j int) bool { return naturalLess(paths[i], paths[j]) })
	now := time.Now()
	for _, p := range paths {
		f := fs[p]
		fi := f.info()
		if m.cfg.keepWhole(fi) {
			if !f.complete() {
				m.q.add(&job{kind: jobSmall, f: f, before: now})
			}
		} else if isVideo(p) && !m.baseDone(f) {
			m.q.add(&job{kind: jobHead, f: f, before: now})
		}
	}
}

// baseRange: Blöcke [0,h) und [t,n) bleiben immer.
func (m *Manager) baseRange(e *Entry) (h, t, n int64) {
	n = blocks(e.Size)
	if m.cfg.keepWhole(e.FileInfo) {
		return n, n, n
	}
	if !isVideo(e.Path) {
		return 0, n, n
	}
	head := e.Head
	if head == 0 {
		head = m.cfg.headBytes(e.Size, 0)
	}
	return blocks(head), (e.Size - tailBytes(e.Size)) / blockSize, n
}

func (m *Manager) baseDone(f *file) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, t, n := m.baseRange(&f.e)
	return f.e.Head > 0 && f.e.HeadV == headVersion && !f.missing(0, h) && !f.missing(t, n)
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		j := m.q.next()
		if j == nil {
			return
		}
		again, err := m.run(j)
		m.q.done(j, again)
		if err != nil && m.ctx.Err() == nil {
			if j.kind >= jobSmall && (errors.Is(err, ErrOffline) || errors.Is(err, ErrFull)) {
				m.q.clear(jobSmall) // weiter, wenn NAS_MOff_Store das nächste Mal läuft
			}
			if !errors.Is(err, ErrOffline) {
				log.Printf("Laden von %s: %v", j.f.info().Path, err)
			}
		}
	}
}

func (m *Manager) run(j *job) (again bool, err error) {
	f := j.f
	if err := m.st.acquire(f); err != nil {
		return false, err
	}
	defer m.st.release(f)
	wake := j.kind <= jobSeries
	f.mu.Lock()
	n := blocks(f.e.Size)
	if wake {
		f.e.LastUse = time.Now().UnixNano()
		f.dirty++
	}
	f.mu.Unlock()

	fetch := func(from, to int64) (bool, error) {
		for b := from; b < to; b++ {
			for m.demand.Load() > 0 && m.ctx.Err() == nil && m.pw.IsOnline() {
				time.Sleep(2 * time.Millisecond) // Zuschauer zuerst
			}
			if m.q.higher(j.kind) {
				return true, nil
			}
			if err := m.fetchBlock(m.ctx, f, b, wake, j.before); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	type span struct{ a, b int64 }
	spans := []span{{j.from, n}, {0, j.from}}
	if j.kind == jobHead {
		if err := m.learnHead(f, j.before); err != nil {
			return false, err
		}
		f.mu.Lock()
		h, t, _ := m.baseRange(&f.e)
		f.mu.Unlock()
		spans = []span{{0, h}, {t, n}}
	}
	for _, s := range spans {
		if again, err := fetch(s.a, s.b); again || err != nil {
			return again, err
		}
	}
	return false, nil
}

// headVersion erhöhen, wenn sich die Berechnung ändert: Dann wird neu gerechnet.
const headVersion = 3

// learnHead bestimmt den Vorlauf aus der echten Laufzeit der Datei.
func (m *Manager) learnHead(f *file, before time.Time) error {
	f.mu.Lock()
	known, size := f.e.Head > 0 && f.e.HeadV == headVersion, f.e.Size
	f.mu.Unlock()
	if known {
		return nil
	}
	r := &srcReader{m: m, f: f, before: before}
	head, _ := m.cfg.headFor(r, size)
	if r.err != nil {
		return r.err
	}
	f.mu.Lock()
	f.e.Head, f.e.HeadV = head, headVersion
	f.dirty++
	f.mu.Unlock()
	return nil
}

type srcReader struct {
	m      *Manager
	f      *file
	before time.Time
	err    error
}

func (r *srcReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.m.readAt(r.m.ctx, r.f, p, off, false, r.before)
	if err != nil {
		r.err = err
	} else if n < len(p) {
		err = io.EOF
	}
	return n, err
}

// fetchBlock sorgt dafür, dass Block b im Cache liegt. Aufrufer hält acquire.
func (m *Manager) fetchBlock(ctx context.Context, f *file, b int64, wake bool, before time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f.mu.Lock()
		if f.has(b) {
			f.mu.Unlock()
			return nil
		}
		if ch := f.inflight[b]; ch != nil {
			f.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
			}
			continue
		}
		ch := make(chan struct{})
		f.inflight[b] = ch
		f.mu.Unlock()
		err := m.download(ctx, f, b, wake, before)
		f.mu.Lock()
		delete(f.inflight, b)
		f.mu.Unlock()
		close(ch)
		return err
	}
}

var bufs = sync.Pool{New: func() any { b := make([]byte, blockSize); return &b }}

func (m *Manager) download(ctx context.Context, f *file, b int64, wake bool, before time.Time) error {
	n := f.blockLen(b)
	if err := m.reserve(n, before); err != nil {
		return err
	}
	bp := bufs.Get().(*[]byte)
	defer bufs.Put(bp)
	buf := (*bp)[:n]
	err := m.fromSource(ctx, f, buf, b*blockSize, wake)
	if err == nil {
		if _, err = f.data.WriteAt(buf, b*blockSize); errors.Is(err, syscall.ENOSPC) {
			err = ErrFull
		}
	}
	if err == nil {
		f.mu.Lock()
		if f.dropped {
			err = ErrChanged
		} else {
			f.e.Have[b/8] |= 1 << (b % 8)
			if f.dirty++; f.dirty >= 64 {
				if e := m.st.saveLocked(f); e != nil {
					log.Printf("Cache-Karte speichern: %v", e)
				}
			}
		}
		f.mu.Unlock()
	}
	if err != nil {
		m.unreserve(n)
	}
	return err
}

// fromSource liest von NAS_MOff_Store und weckt es nötigenfalls, auch mitten im Lesen.
func (m *Manager) fromSource(ctx context.Context, f *file, p []byte, off int64, wake bool) error {
	for {
		if err := m.pw.Begin(ctx, wake); err != nil {
			return err
		}
		err := m.be.ReadAt(ctx, f.info(), p, off)
		m.pw.End(err)
		if errors.Is(err, ErrOffline) && wake {
			continue
		}
		if errors.Is(err, ErrChanged) {
			go m.Sync(true)
		}
		return err
	}
}

func (m *Manager) readAt(ctx context.Context, f *file, p []byte, off int64, wake bool, before time.Time) (int, error) {
	size := f.e.Size // unveränderlich
	if off >= size {
		return 0, nil
	}
	p = p[:min(int64(len(p)), size-off)]
	for b := off / blockSize; b*blockSize < off+int64(len(p)); b++ {
		err := m.fetchBlock(ctx, f, b, wake, before)
		if errors.Is(err, ErrFull) { // kein Platz: am Cache vorbei liefern
			return len(p), m.fromSource(ctx, f, p, off, wake)
		}
		if err != nil {
			return 0, err
		}
	}
	return f.data.ReadAt(p, off)
}

func (m *Manager) reserve(n int64, before time.Time) error {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()
	for m.used+n > m.limit {
		freed := m.evictOne(before)
		if freed == 0 {
			return ErrFull
		}
		m.used -= freed
	}
	m.used += n
	return nil
}

func (m *Manager) unreserve(n int64) { m.spaceMu.Lock(); m.used -= n; m.spaceMu.Unlock() }

// evictOne stutzt die am längsten nicht genutzte ganze Datei auf ihren Vorlauf.
// Es werden ausschließlich Blöcke von Cache-Kopien freigegeben.
func (m *Manager) evictOne(before time.Time) int64 {
	type cand struct {
		f *file
		t int64
	}
	var cs []cand
	m.mu.RLock()
	for _, f := range m.files {
		f.mu.Lock()
		if t := f.e.LastUse; t > 0 && t < before.UnixNano() && f.refs == 0 && !m.cfg.keepWhole(f.e.FileInfo) {
			cs = append(cs, cand{f, t})
		}
		f.mu.Unlock()
	}
	m.mu.RUnlock()
	sort.Slice(cs, func(i, j int) bool { return cs[i].t < cs[j].t })
	for _, c := range cs {
		f := c.f
		f.mu.Lock()
		if f.refs > 0 || f.dropped {
			f.mu.Unlock()
			continue
		}
		h, t, _ := m.baseRange(&f.e)
		freed, err := m.st.punchLocked(f, func(b int64) bool { return b < h || b >= t })
		p := f.e.Path
		f.mu.Unlock()
		if err != nil {
			log.Printf("Platz schaffen bei %s: %v", p, err)
		}
		if freed > 0 {
			log.Printf("Cache-Kopie auf Vorlauf gekürzt: %s (%d MB frei)", p, freed/MB)
			return freed
		}
	}
	return 0
}

// noteRead erkennt am Leseverhalten, ob jemand schaut oder nur hineinsieht.
func (m *Manager) noteRead(f *file, off, n int64) {
	now := time.Now()
	f.mu.Lock()
	if now.Sub(f.lastRead) > dur(m.cfg.SessionSeconds) {
		f.watchBytes, f.playing, f.seriesAsked = 0, false, false
	}
	f.lastRead = now
	f.watchBytes += n
	f.e.LastUse = now.UnixNano()
	f.dirty++
	fi := f.e.FileInfo
	start := !f.playing && isVideo(fi.Path) && f.watchBytes >= min(int64(m.cfg.PlayMB*1e6), fi.Size/4)
	if start {
		f.playing, f.watchStart = true, now
	}
	f.mu.Unlock()
	if !start {
		return
	}
	log.Printf("Wiedergabe: %s", fi.Path)
	if !f.complete() {
		m.q.add(&job{kind: jobPlay, f: f, from: off / blockSize, before: now})
	}
	m.playMu.Lock()
	m.plays[f] = true
	key, second := m.cfg.seriesKey(fi.Path), false
	if key != "" {
		second = m.recent[key] != nil && m.recent[key] != f && now.Sub(m.recAt[key]) < 24*time.Hour
		m.recent[key], m.recAt[key] = f, now
	}
	m.playMu.Unlock()
	if second { // zweite Folge derselben Serie: nicht mehr abwarten
		m.askSeries(f)
	}
}

func (m *Manager) watchLoop() {
	t := time.NewTicker(min(time.Second, max(dur(m.cfg.SeriesSeconds)/10, 10*time.Millisecond)))
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		m.playMu.Lock()
		var ask []*file
		for f := range m.plays {
			f.mu.Lock()
			if f.handles == 0 && time.Since(f.lastRead) > dur(m.cfg.SessionSeconds) {
				f.playing = false
				delete(m.plays, f)
			} else if !f.seriesAsked && time.Since(f.watchStart) >= dur(m.cfg.SeriesSeconds) {
				ask = append(ask, f)
			}
			f.mu.Unlock()
		}
		m.playMu.Unlock()
		for _, f := range ask {
			m.askSeries(f)
		}
	}
}

// askSeries plant den Rest der Serie: erst die folgenden, dann die früheren Folgen.
func (m *Manager) askSeries(f *file) {
	f.mu.Lock()
	asked := f.seriesAsked
	f.seriesAsked = true
	cur := f.e.Path
	f.mu.Unlock()
	key := m.cfg.seriesKey(cur)
	if asked || key == "" {
		return
	}
	var eps []string
	m.mu.RLock()
	fs := m.files
	for p := range fs {
		if strings.HasPrefix(p, key+"/") && isVideo(p) {
			eps = append(eps, p)
		}
	}
	m.mu.RUnlock()
	sort.Slice(eps, func(i, j int) bool { return naturalLess(eps[i], eps[j]) })
	i := sort.Search(len(eps), func(i int) bool { return !naturalLess(eps[i], cur) })
	now, n := time.Now(), 0
	for _, p := range append(append([]string{}, eps[i:]...), eps[:i]...) {
		if p != cur && !fs[p].complete() {
			m.q.add(&job{kind: jobSeries, f: fs[p], before: now})
			n++
		}
	}
	log.Printf("Rest der Serie %s: %d Folgen werden geladen", key, n)
}

// WaitInfo sagt einem Abspielgerät, ob und worauf der Layer gerade wartet.
// Enthält bewusst keine Dateinamen.
type WaitInfo struct {
	Waiting   bool    `json:"waiting"`
	State     string  `json:"state,omitempty"` // starting: Quelle fährt hoch, loading: Daten kommen
	Name      string  `json:"name"`
	Elapsed   float64 `json:"elapsed"`
	Remaining float64 `json:"remaining"` // geschätzt, 0 = unbekannt
}

// beginWait merkt sich einen wartenden Lesezugriff; das Ergebnis beendet ihn.
func (m *Manager) beginWait() func() {
	m.demand.Add(1)
	m.waitMu.Lock()
	m.waitSeq++
	id := m.waitSeq
	m.waits[id] = time.Now()
	m.waitMu.Unlock()
	return func() {
		m.demand.Add(-1)
		m.waitMu.Lock()
		delete(m.waits, id)
		m.waitMu.Unlock()
	}
}

func (m *Manager) WaitInfo() WaitInfo {
	w := WaitInfo{Name: m.cfg.SourceName}
	m.waitMu.Lock()
	for _, t := range m.waits {
		w.Elapsed = max(w.Elapsed, time.Since(t).Seconds())
	}
	m.waitMu.Unlock()
	if w.Elapsed < 1 { // normales Nachladen ist keine Meldung wert
		w.Elapsed = 0
		return w
	}
	w.Waiting, w.State = true, "loading"
	if since, est, ok := m.pw.Waking(); ok {
		w.State, w.Remaining = "starting", max(0, (est-since).Seconds())
	}
	return w
}

type Status struct {
	Online   bool           `json:"online"`
	UsedGB   float64        `json:"used_gb"`
	LimitGB  float64        `json:"limit_gb"`
	Files    int            `json:"files"`
	Jobs     int            `json:"jobs"`
	Watching []string       `json:"watching"`
	Outbox   []OutboxStatus `json:"outbox,omitempty"`
	Import   []ImportStatus `json:"import,omitempty"`
	Telegram string         `json:"telegram,omitempty"` // Störung beim Melden

	Renames        int               `json:"renames,omitempty"` // stehen auf dem NAS noch aus
	RenameProblems map[string]string `json:"rename_problems,omitempty"`
}

func (m *Manager) Status() Status {
	m.spaceMu.Lock()
	u := m.used
	m.spaceMu.Unlock()
	m.mu.RLock()
	n := len(m.files)
	m.mu.RUnlock()
	s := Status{m.pw.IsOnline(), float64(u) / 1e9, float64(m.limit) / 1e9, n, m.q.size(), []string{}, nil, nil, "", 0, nil}
	if m.ren != nil {
		s.Renames, s.RenameProblems = m.ren.status()
	}
	if m.tg != nil {
		s.Telegram = m.tg.Problem()
	}
	if m.imp != nil {
		s.Import = m.imp.Status()
	}
	for _, a := range m.outbox {
		s.Outbox = append(s.Outbox, a.Status())
	}
	m.playMu.Lock()
	for f := range m.plays {
		s.Watching = append(s.Watching, f.info().Path)
	}
	m.playMu.Unlock()
	return s
}

// checkUsed zählt nach, ob die Buchführung stimmt (für Tests).
func (m *Manager) checkUsed() error {
	var n int64
	m.mu.RLock()
	for _, f := range m.files {
		f.mu.Lock()
		n += f.bytes()
		f.mu.Unlock()
	}
	m.mu.RUnlock()
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()
	if n != m.used {
		return fmt.Errorf("gebucht %d, vorhanden %d", m.used, n)
	}
	return nil
}
