package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ImportConfig: Serien aus from sichern, Shoko anstoßen, den Weg jeder Datei
// bis aufs NAS verfolgen und erst dann die Sicherung der ganzen Serie löschen.
type ImportConfig struct {
	From          string  `json:"from"`
	Backup        string  `json:"backup"` // am besten in derselben Freigabe wie from, dann kostet es bei Btrfs kaum Platz
	ShokoURL      string  `json:"shoko_url"`
	ShokoKeyFile  string  `json:"shoko_key_file"` // Datei, die nur den API-Schlüssel enthält
	ShokoFolder   int     `json:"shoko_folder"`   // Nummer des Eingangs in Shoko
	SettleSeconds float64 `json:"settle_seconds"`
	WarnHours     float64 `json:"warn_hours"` // so lange darf Shoko höchstens an einer Folge arbeiten, dann wird sie gemeldet
}

func (i *ImportConfig) check(c *Config, need func(bool, string)) {
	need(c.Write != nil, "import braucht write")
	need(i.From != "" && i.Backup != "", "import braucht from und backup")
	need(i.ShokoURL != "" && i.ShokoKeyFile != "" && i.ShokoFolder > 0, "import braucht shoko_url, shoko_key_file und shoko_folder")
	dirs := []string{i.From, i.Backup, c.Cache, c.Mount}
	if c.Write != nil {
		dirs = append(dirs, c.Write.Mount, c.Write.New)
	}
	for k, x := range dirs[:2] {
		for _, y := range dirs[k+1:] {
			if x != "" && y != "" {
				a, _ := filepath.Abs(x)
				b, _ := filepath.Abs(y)
				need(!inside(a, b) && !inside(b, a), "import.from und import.backup dürfen weder ineinander noch in cache, mount oder write liegen")
			}
		}
	}
}

// item ist eine gesicherte Datei. Dest ist ihr neuer Platz auf dem Laufwerk.
type item struct {
	Path   string // in der Sicherung, relativ zur Serie
	Size   int64
	MTime  int64
	SHA256 string
	ED2K   string `json:",omitempty"` // daran erkennt Shoko Dateien, nur bei Bedarf berechnet
	Dest   string
}

type batch struct {
	Name     string // Ordner in der Sicherung
	Top      string // Eintrag in from
	Single   bool   // Top ist selbst die Datei, kein Ordner
	Created  time.Time
	Scanned  time.Time // Shoko erfolgreich angestoßen
	Items    []*item
	Decision string // Antwort des Nutzers zu den Resten: delete oder keep
	Kept     bool   // Sicherung ist weg, die Reste im Eingang bleiben auf Wunsch
	Gone     bool   // manche Folgen gibt es nur noch in der Sicherung

	problem string
	rests   []string  // darüber muss der Nutzer entscheiden
	why     []string  // warum Folgen nicht in der Sammlung sind
	sig     string    // zuletzt festgestellte Ursachen
	since   time.Time // seitdem unverändert
	idle    time.Time // seitdem hat Shoko außerdem nichts mehr zu tun
	looked  time.Time
	settled bool
	tryAt   time.Time
}

type Import struct {
	m            *Manager
	c            ImportConfig
	from, backup *os.Root
	key          string

	mu       sync.Mutex
	batches  []*batch
	problems map[string]string // je Eintrag in from oder backup
	seen     map[string]seenTop
	ready    bool // seit dem Start einmal alles angesehen
}

type seenTop struct {
	sig   string
	since time.Time
}

var fontExt = set("ttf otf ttc woff woff2")
var subExt = set("srt ass ssa sub idx sup vtt smi mks mka")

func (m *Manager) StartImport() error {
	if m.cfg.Import == nil {
		return nil
	}
	i := &Import{m: m, c: *m.cfg.Import, problems: map[string]string{}, seen: map[string]seenTop{}}
	if i.c.SettleSeconds == 0 {
		i.c.SettleSeconds = 60
	}
	if i.c.WarnHours == 0 {
		i.c.WarnHours = 2
	}
	b, err := os.ReadFile(i.c.ShokoKeyFile)
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	i.key = strings.TrimSpace(string(b))
	if i.from, err = os.OpenRoot(i.c.From); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	if i.backup, err = os.OpenRoot(i.c.Backup); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	ents, err := fs.ReadDir(i.backup.FS(), ".")
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	for _, e := range ents {
		switch {
		case strings.HasSuffix(e.Name(), ".tmp"):
			i.problems[e.Name()] = "unvollständige Sicherung nach einem Abbruch, bitte prüfen"
		case !e.IsDir() && strings.HasSuffix(e.Name(), ".json"):
			b, err := i.backup.ReadFile(e.Name())
			x := &batch{}
			if err == nil {
				err = json.Unmarshal(b, x)
			}
			if err != nil || x.Name+".json" != e.Name() || len(x.Items) == 0 {
				i.problems[e.Name()] = "Verzeichnis der Sicherung ist nicht lesbar, bitte prüfen"
				continue
			}
			i.batches = append(i.batches, x)
		}
	}
	m.imp = i
	return nil
}

func (i *Import) loop(every time.Duration) {
	defer i.m.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		i.step(time.Now())
		select {
		case <-i.m.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (i *Import) step(now time.Time) {
	i.collect(now)
	i.mu.Lock()
	bs := slices.Clone(i.batches)
	i.mu.Unlock()
	for _, b := range bs {
		if i.m.ctx.Err() != nil {
			return
		}
		if b.Kept {
			if len(i.restsOf(b, b.Items)) == 0 { // inzwischen von Hand aufgeräumt
				if err := i.backup.Remove(b.Name + ".json"); err != nil {
					log.Printf("Import %q: %v", b.Name, err)
				} else {
					i.forget(b)
				}
			}
			continue
		}
		p := i.advance(b, now)
		i.mu.Lock()
		if p != b.problem && p != "" {
			log.Printf("Import %q: %s", b.Name, p)
		}
		b.problem = p
		i.mu.Unlock()
	}
	i.mu.Lock()
	i.ready = true
	i.mu.Unlock()
}

// collect sichert, was neu in from liegt und zur Ruhe gekommen ist.
func (i *Import) collect(now time.Time) {
	tops, err := fs.ReadDir(i.from.FS(), ".")
	i.mu.Lock()
	delete(i.problems, "")
	if err != nil {
		i.problems[""] = err.Error()
	}
	covered := map[string]bool{}
	for _, b := range i.batches {
		for _, x := range b.Items {
			covered[fmt.Sprint(b.Top, "\x00", x.Path, "\x00", x.Size, "\x00", x.MTime)] = true
		}
	}
	i.mu.Unlock()
	next := map[string]seenTop{}
	for _, t := range tops {
		top := t.Name()
		if skipName(top) {
			continue
		}
		var items []*item
		var sig strings.Builder
		video := false
		err := fs.WalkDir(i.from.FS(), top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && skipName(d.Name()) {
				return fs.SkipDir
			}
			if !d.Type().IsRegular() || skipName(d.Name()) {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			rel := path.Base(p)
			if p != top {
				rel = strings.TrimPrefix(p, top+"/")
			}
			x := &item{Path: rel, Size: st.Size(), MTime: st.ModTime().UnixNano()}
			k := fmt.Sprint(top, "\x00", x.Path, "\x00", x.Size, "\x00", x.MTime)
			if !covered[k] {
				items = append(items, x)
				video = video || isVideo(p)
				sig.WriteString(k + "\x01")
			}
			return nil
		})
		if err != nil || !video { // ohne Video: Reste einer importierten Serie
			continue
		}
		s := i.seen[top]
		if s.sig != sig.String() {
			s = seenTop{sig.String(), now}
		}
		next[top] = s
		if now.Sub(s.since) < dur(i.c.SettleSeconds) {
			continue
		}
		b, err := i.save(top, t.IsDir(), items, now)
		i.mu.Lock()
		if err != nil {
			if i.problems[top] == "" {
				log.Printf("Sicherung von %q: %v", top, err)
			}
			i.problems[top] = "Sicherung fehlgeschlagen: " + err.Error()
			next[top] = seenTop{s.sig, now} // später noch einmal
		} else {
			delete(i.problems, top)
			i.batches = append(i.batches, b)
			log.Printf("Import %q: %d Dateien gesichert", b.Name, len(b.Items))
		}
		i.mu.Unlock()
	}
	i.seen = next
}

// save kopiert die Dateien, liest beide Seiten zurück und vergleicht sie. Erst
// die vollständige Sicherung bekommt ihren endgültigen Namen.
func (i *Import) save(top string, dir bool, items []*item, now time.Time) (b *batch, err error) {
	name := top
	for n := 2; ; n++ {
		free := true
		for _, s := range []string{name, name + ".json", name + ".tmp"} {
			if _, err := i.backup.Lstat(s); err == nil {
				free = false
			}
		}
		if free {
			break
		}
		name = fmt.Sprintf("%s (%d)", top, n)
	}
	tmp := name + ".tmp"
	if err := i.backup.Mkdir(tmp, 0o755); err != nil {
		return nil, err
	}
	src := func(x *item) string {
		if dir {
			return top + "/" + x.Path
		}
		return top
	}
	var made []string
	defer func() {
		if err == nil {
			return
		}
		for _, x := range items { // fehlt ein Original, ist die Kopie womöglich die einzige
			if st, e := i.from.Lstat(src(x)); e != nil || st.Size() != x.Size {
				return
			}
		}
		for _, p := range made {
			i.backup.Remove(p)
			prune(i.backup, path.Dir(p))
		}
		i.backup.Remove(tmp)
	}()
	for _, x := range items {
		if err := i.m.ctx.Err(); err != nil {
			return nil, err
		}
		p := tmp + "/" + x.Path
		if err := i.backup.MkdirAll(path.Dir(p), 0o755); err != nil {
			return nil, err
		}
		made = append(made, p)
		if x.SHA256, err = copyChecked(i.from, src(x), i.backup, p, x); err != nil {
			return nil, fmt.Errorf("%s: %w", x.Path, err)
		}
	}
	if err := i.backup.Rename(tmp, name); err != nil {
		return nil, err
	}
	made = nil // ab hier nie mehr aufräumen
	b = &batch{Name: name, Top: top, Single: !dir, Created: now, Items: items}
	return b, i.store(b)
}

func hashFile(r *os.Root, p string) (string, error) {
	f, err := r.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyChecked(from *os.Root, p string, to *os.Root, q string, x *item) (string, error) {
	f, err := from.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	w, err := to.OpenFile(q, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(w, f) // teilt sich bei Btrfs die Daten, siehe copy_file_range
	if err = errors.Join(err, w.Sync(), w.Close()); err != nil {
		return "", err
	}
	t := time.Unix(0, x.MTime)
	if err := to.Chtimes(q, t, t); err != nil {
		return "", err
	}
	a, err := hashFile(from, p)
	if err != nil {
		return "", err
	}
	b, err := hashFile(to, q)
	if err != nil {
		return "", err
	}
	st, err := from.Lstat(p)
	if err != nil {
		return "", err
	}
	if a != b || st.Size() != x.Size || st.ModTime().UnixNano() != x.MTime {
		return "", errors.New("hat sich beim Sichern verändert")
	}
	return a, nil
}

// store schreibt das Verzeichnis einer Sicherung neben sie.
func (i *Import) store(b *batch) error {
	j, err := json.MarshalIndent(b, "", " ")
	if err != nil {
		return err
	}
	tmp := ".nas-layer-schreibt" // nur hier benutzt, wird ersetzt
	f, err := i.backup.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(j)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return i.backup.Rename(tmp, b.Name+".json")
}

func prune(r *os.Root, d string) {
	for ; d != "." && r.Remove(d) == nil; d = path.Dir(d) { // nur leere Ordner
	}
}

// arrived: liegt x geprüft auf dem NAS? Aus dem Bereich für Neues verschwindet
// eine Datei nur nach bestätigter Prüfsumme (Neu.finish).
func (i *Import) arrived(x *item) bool {
	if x.Dest == "" {
		return false
	}
	e, ok := i.m.look(x.Dest)
	return ok && e.f != nil && e.Size == x.Size
}

// allow entscheidet vor der Übertragung, ob eine neue Datei vollständig ist:
// Sie muss einer gesicherten gleichen. Halbe Kopien bleiben so liegen.
func (i *Import) allow(p string, f *os.File, size int64) error {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, size)); err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, b := range i.batches {
		for _, x := range b.Items {
			if x.SHA256 != sum || x.Size != size {
				continue
			}
			if x.Dest == p {
				return nil
			}
			if x.Dest != "" {
				if _, ok := i.m.look(x.Dest); ok {
					continue // gleicher Inhalt, aber schon vergeben
				}
			}
			old := x.Dest
			x.Dest = p
			if err := i.store(b); err != nil {
				x.Dest = old
				return err
			}
			return nil
		}
	}
	return errors.New("gleicht keiner gesicherten Datei, vielleicht unvollständig kopiert")
}

func (i *Import) scanShoko() error {
	ctx, cancel := context.WithTimeout(i.m.ctx, 20*time.Second)
	defer cancel()
	u := fmt.Sprintf("%s/api/v3/ManagedFolder/%d/Scan", strings.TrimRight(i.c.ShokoURL, "/"), i.c.ShokoFolder)
	r, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	r.Header.Set("apikey", i.key)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return fmt.Errorf("Shoko ist nicht erreichbar: %w", err)
	}
	res.Body.Close()
	switch res.StatusCode {
	case 200, 204:
		return nil
	case 401, 403:
		return errors.New("Shoko lehnt den API-Schlüssel ab")
	case 404:
		return fmt.Errorf("Shoko kennt den Ordner %d nicht", i.c.ShokoFolder)
	}
	return fmt.Errorf("Shoko antwortet mit %s", res.Status)
}

// advance bringt eine Serie weiter und liefert das Problem, das der Nutzer
// ansehen sollte. Warten auf das ausgeschaltete NAS ist keines.
func (i *Import) advance(b *batch, now time.Time) string {
	if b.Scanned.IsZero() {
		if now.Before(b.tryAt) {
			return b.problem
		}
		if err := i.scanShoko(); err != nil {
			b.tryAt = now.Add(5 * time.Minute)
			return err.Error()
		}
		i.mu.Lock()
		b.Scanned = now
		err := i.store(b)
		i.mu.Unlock()
		if err != nil {
			return err.Error()
		}
		return ""
	}
	i.mu.Lock()
	items := make([]item, len(b.Items))
	for k, x := range b.Items {
		items[k] = *x
	}
	i.mu.Unlock()
	if b.Decision == "" {
		if p, wait := i.waitFor(b, items, now); wait {
			return p
		}
	}
	waiting := 0
	// Alle Folgen sind da: Untertitel und Schriften nachziehen.
	var trouble []string
	for k := range items {
		x := &items[k]
		if isVideo(x.Path) || !(subExt[ext(x.Path)] || fontExt[ext(x.Path)]) || i.arrived(x) {
			continue
		}
		waiting++
		if x.Dest != "" {
			continue // unterwegs
		}
		dest, err := i.destFor(x, items)
		if err == nil && dest == "" { // die Folge selbst wurde nicht übernommen
			waiting--
			continue
		}
		if err == nil {
			err = i.bring(b, k, dest)
		}
		if err != nil {
			trouble = append(trouble, fmt.Sprintf("%s: %v", x.Path, err))
		}
	}
	if len(trouble) > 0 {
		return strings.Join(trouble, "; ")
	}
	if waiting > 0 {
		return ""
	}
	rests := i.restsOf(b, b.Items)
	i.mu.Lock()
	if b.Gone { // nur noch in der Sicherung: nie ungefragt löschen
		for k := range items {
			if x := &items[k]; isVideo(x.Path) && !i.arrived(x) && !slices.Contains(rests, x.Path) {
				rests = append(rests, x.Path)
			}
		}
	}
	if i.m.cfg.NoDelete && b.Decision == "" { // nichts zu fragen, alles bleibt
		b.Decision = "keep"
		if len(rests) > 0 {
			log.Printf("Import %q: Übrig im Eingang, Löschen ist abgeschaltet: %q", b.Name, rests)
		}
	}
	ask := len(rests) > 0 && b.Decision == ""
	if ask && b.rests == nil {
		log.Printf("Import %q fertig, bitte entscheiden: %q %s", b.Name, rests, strings.Join(b.why, " "))
	}
	if b.rests = nil; ask {
		b.rests = rests
	}
	do := b.Decision
	i.mu.Unlock()
	if ask {
		return ""
	}
	if i.m.cfg.NoDelete || do == "keep" && b.Gone { // die Sicherung bleibt ebenfalls
		i.mu.Lock()
		defer i.mu.Unlock()
		b.Kept = true
		if err := i.store(b); err != nil {
			b.Kept = false
			return err.Error()
		}
		log.Printf("Import %q abgeschlossen, die Sicherung bleibt liegen", b.Name)
		return ""
	}
	if do == "delete" {
		if err := i.clearRests(b, items); err != nil {
			return "Eingang nicht aufgeräumt: " + err.Error()
		}
	}
	if err := i.discard(b, items); err != nil {
		return "Sicherung bleibt liegen: " + err.Error()
	}
	return ""
}

// waitFor klärt, ob noch Folgen fehlen. wait: Es geht noch nicht weiter.
func (i *Import) waitFor(b *batch, items []item, now time.Time) (problem string, wait bool) {
	all := true
	for k := range items {
		if x := &items[k]; isVideo(x.Path) && !i.arrived(x) {
			all = false
		}
	}
	if all {
		b.settled = false
		i.mu.Lock()
		b.why = nil
		i.mu.Unlock()
		return "", false
	}
	late := now.Sub(b.Scanned) > dur(i.c.WarnHours*3600)
	pause := dur(i.c.SettleSeconds)
	if !b.looked.IsZero() && now.Sub(b.looked) < min(pause, 30*time.Second) {
		return b.problem, !b.settled
	}
	b.looked = now
	why, ask, gone := i.missing(b, items, now)
	if sig := strings.Join(why, "\n"); sig != b.sig || b.since.IsZero() {
		b.sig, b.since, b.idle = sig, now, time.Time{}
	}
	// Ist Shokos Warteschlange eine Weile leer, kommt nichts mehr nach. Sonst
	// kann es dauern: AniDB lässt nur wenige Abfragen zu und sperrt auch mal.
	if !late {
		if !i.shokoIdle() {
			b.idle = time.Time{}
		} else if b.idle.IsZero() {
			b.idle = now
		}
		late = !b.idle.IsZero() && now.Sub(b.idle) >= shokoQuiet
	}
	// Shoko verschiebt kurz nach dem Zuordnen. Nur ein Duplikat ist eindeutig,
	// alles andere kann noch werden.
	sure := len(why) == 1 && strings.Contains(why[0], "schon genau so")
	b.settled = ask && len(why) > 0 && (late || sure && now.Sub(b.since) >= 2*pause)
	if !b.settled {
		if late && !ask {
			return strings.Join(why, ". "), true
		}
		return "", true
	}
	i.mu.Lock()
	b.why = why
	if b.Gone != gone {
		b.Gone = gone
		if err := i.store(b); err != nil {
			log.Printf("Import %q: %v", b.Name, err)
		}
	}
	i.mu.Unlock()
	return "", false
}

func stem(p string) string { b := path.Base(p); return strings.TrimSuffix(b, path.Ext(b)) }

// destFor: Untertitel bekommen den neuen Namen ihrer Folge, Schriften den
// Ordner Fonts in der Serie.
func (i *Import) destFor(x *item, items []item) (string, error) {
	base := path.Base(x.Path)
	var hit *item
	n, best := 0, -1
	for k := range items {
		v := &items[k]
		if !isVideo(v.Path) {
			continue
		}
		if fontExt[ext(x.Path)] {
			if v.Dest == "" {
				continue
			}
			return join(i.seriesDir(v.Dest), "Fonts/"+base), nil
		}
		s := stem(v.Path)
		if !strings.HasPrefix(base, s+".") {
			continue
		}
		score := 2 * len(s)
		if path.Dir(v.Path) == path.Dir(x.Path) {
			score++
		}
		if score > best {
			hit, best, n = v, score, 1
		} else if score == best {
			n++
		}
	}
	if fontExt[ext(x.Path)] || n == 1 && hit.Dest == "" {
		return "", nil
	}
	if n != 1 {
		return "", errors.New("Untertitel passt zu keiner Folge eindeutig")
	}
	return join(path.Dir(hit.Dest), stem(hit.Dest)+strings.TrimPrefix(base, stem(hit.Path))), nil
}

// seriesDir liefert den Ordner direkt unter dem beschreibbaren Bereich.
func (i *Import) seriesDir(p string) string {
	for _, d := range i.m.cfg.Write.Dirs {
		if within(p, d) {
			first, _, deeper := strings.Cut(strings.TrimPrefix(p, d+"/"), "/")
			if deeper {
				return d + "/" + first
			}
		}
	}
	return path.Dir(p)
}

// bring legt eine Beigabe aus der Sicherung aufs Laufwerk.
func (i *Import) bring(b *batch, k int, dest string) error {
	i.mu.Lock()
	x := b.Items[k]
	i.mu.Unlock()
	u := i.m.neu
	if _, ok := i.m.look(dest); ok {
		sum, err := i.hashShown(dest)
		if err != nil {
			return err
		}
		if sum != x.SHA256 {
			return errors.New("am Ziel liegt schon etwas anderes")
		}
	} else {
		if err := u.mkdir(path.Dir(dest)); err != nil && !errors.Is(err, syscall.EEXIST) {
			return err
		}
		f, err := i.backup.Open(b.Name + "/" + x.Path)
		if err != nil {
			return err
		}
		defer f.Close()
		h, err := u.create(dest)
		if err != nil {
			return err
		}
		_, err = io.Copy(h.f, f)
		err = errors.Join(err, h.f.Sync())
		if e := h.Release(context.Background()); e != 0 {
			err = errors.Join(err, e)
		}
		if err != nil {
			return err
		}
		t := time.Unix(0, x.MTime)
		if err := u.setattr(dest, nil, &t); err != nil {
			return err
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	x.Dest = dest
	return i.store(b)
}

// hashShown liest eine Datei so, wie das Laufwerk sie zeigt, ohne zu wecken.
func (i *Import) hashShown(p string) (string, error) {
	e, ok := i.m.look(p)
	if !ok {
		return "", fs.ErrNotExist
	}
	if e.ino != 0 {
		return hashFile(i.m.neu.root, p)
	}
	if e.f == nil {
		return "", errors.New("dort ist ein Ordner")
	}
	if err := i.m.st.acquire(e.f); err != nil {
		return "", err
	}
	defer i.m.st.release(e.f)
	r := &srcReader{m: i.m, f: e.f, before: time.Now()}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(r, 0, e.Size)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (b *batch) source(x *item) string {
	if b.Single {
		return b.Top
	}
	return b.Top + "/" + x.Path
}

// restsOf nennt, was von der gesicherten Serie noch unverändert im Eingang liegt.
func (i *Import) restsOf(b *batch, items []*item) (out []string) {
	for _, x := range items {
		st, err := i.from.Lstat(b.source(x))
		if err == nil && st.Mode().IsRegular() && st.Size() == x.Size && st.ModTime().UnixNano() == x.MTime {
			out = append(out, x.Path)
		}
	}
	return out
}

// Decide nimmt die Antwort des Nutzers zu den Resten einer Serie entgegen.
// Sind rests angegeben, gilt die Antwort nur für genau diese.
func (i *Import) Decide(name, do string, rests []string) error {
	if do != "delete" && do != "keep" {
		return errors.New("möglich sind delete und keep")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, b := range i.batches {
		if b.Name == name && len(b.rests) > 0 {
			if rests != nil && !slices.Equal(rests, b.rests) {
				return errors.New("inzwischen liegt dort etwas anderes")
			}
			old := b.Decision
			b.Decision = do
			if err := i.store(b); err != nil {
				b.Decision = old
				return err
			}
			return nil
		}
	}
	return fmt.Errorf("für %q ist nichts zu entscheiden", name)
}

// renamed: Shoko hat eine schon übertragene Datei noch einmal umbenannt.
func (i *Import) renamed(from, to string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, b := range i.batches {
		for _, x := range b.Items {
			if x.Dest == from {
				x.Dest = to
				if err := i.store(b); err != nil {
					log.Printf("Import %q: %v", b.Name, err)
				}
			}
		}
	}
}

func (i *Import) forget(b *batch) {
	i.mu.Lock()
	i.batches = slices.DeleteFunc(i.batches, func(x *batch) bool { return x == b })
	i.mu.Unlock()
}

// clearRests entfernt auf Wunsch des Nutzers, was Shoko von einer vollständig
// importierten Serie im Eingang liegen ließ. Nur Dateien, die der Sicherung noch gleichen: Später
// Dazugelegtes oder Geändertes bleibt.
func (i *Import) clearRests(b *batch, items []item) error {
	for k := range items {
		x := &items[k]
		p := b.source(x)
		st, err := i.from.Lstat(p)
		if err == nil && st.Mode().IsRegular() && st.Size() == x.Size && st.ModTime().UnixNano() == x.MTime {
			sum, err := hashFile(i.from, p)
			if err != nil {
				return err
			}
			if sum == x.SHA256 {
				if err := i.from.Remove(p); err != nil {
					return err
				}
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		prune(i.from, path.Dir(p)) // nur leere Ordner
	}
	return nil
}

// discard löscht die Sicherung einer vollständig importierten Serie. Entfernt
// werden nur die eingetragenen, unveränderten Dateien.
func (i *Import) discard(b *batch, items []item) error {
	for k := range items {
		x := &items[k]
		st, err := i.backup.Lstat(b.Name + "/" + x.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // vom Nutzer oder beim letzten Versuch entfernt
		} else if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() != x.Size || st.ModTime().UnixNano() != x.MTime {
			return fmt.Errorf("%s wurde verändert", x.Path)
		}
	}
	for k := range items {
		p := b.Name + "/" + items[k].Path
		if err := i.backup.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		prune(i.backup, path.Dir(p))
	}
	if _, err := i.backup.Lstat(b.Name); err == nil {
		return errors.New("darin liegen noch andere Dateien")
	}
	if b.Decision == "keep" { // Verzeichnis behalten, sonst gälten die Reste als neue Serie
		i.mu.Lock()
		defer i.mu.Unlock()
		b.Kept = true
		if err := i.store(b); err != nil {
			b.Kept = false
			return err
		}
	} else {
		if err := i.backup.Remove(b.Name + ".json"); err != nil {
			return err
		}
		i.forget(b)
	}
	log.Print(strings.TrimSpace(fmt.Sprintf("Import %q vollständig, Sicherung entfernt. %s", b.Name, strings.Join(b.why, " "))))
	return nil
}

// ImportStatus für die Statusseite.
type ImportStatus struct {
	Name    string   `json:"name"`
	Files   int      `json:"files"`
	Arrived int      `json:"arrived"`
	Problem string   `json:"problem,omitempty"`
	Rests   []string `json:"rests,omitempty"` // fertig, wartet auf die Entscheidung des Nutzers
	Why     []string `json:"why,omitempty"`   // warum Folgen nicht übernommen wurden
}

func (i *Import) Status() []ImportStatus {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := []ImportStatus{}
	for _, b := range i.batches {
		if b.Kept {
			continue
		}
		s := ImportStatus{Name: b.Name, Files: len(b.Items), Problem: b.problem, Rests: b.rests, Why: b.why}
		for _, x := range b.Items {
			if i.arrived(x) {
				s.Arrived++
			}
		}
		out = append(out, s)
	}
	for n, p := range i.problems {
		out = append(out, ImportStatus{Name: n, Problem: p})
	}
	slices.SortFunc(out, func(a, b ImportStatus) int { return strings.Compare(a.Name, b.Name) })
	return out
}
