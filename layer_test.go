package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ---- Testumgebung: echte Dateien, echtes FUSE-Laufwerk, simuliertes NAS_MOff_Store ----

type env struct {
	t        *testing.T
	src, mnt string
	cfg      Config
	be       *SimBackend
	m        *Manager
	unmount  func()
	before   map[string]string
}

func testConfig(src, cache, mnt string) Config {
	c := DefaultConfig()
	c.Source, c.Cache, c.Mount = src, cache, mnt
	c.LimitGB, c.SmallMB, c.PlayMB = 10, 1, 3
	c.SeriesSeconds, c.SessionSeconds, c.WakeTimeoutSecs = 3600, 5, 20
	c.IdleSeconds, c.SyncMinSeconds = 0.3, 0
	return c
}

func write(t *testing.T, p string, size int, seed int64) {
	t.Helper()
	b := make([]byte, size)
	rand.New(rand.NewSource(seed)).Read(b)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(1700000000+seed*1000, 0)
	os.Chtimes(p, mt, mt)
}

const big = 20<<20 + 12345 // 21 Blöcke; ohne Laufzeit gilt Kopf = ganze Datei, daher Head setzen

func snapshot(t *testing.T, dir string) map[string]string {
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		st, _ := d.Info()
		if d.IsDir() {
			out[p] = "dir"
			return nil
		}
		b, _ := os.ReadFile(p)
		out[p] = fmt.Sprintf("%x %v %v", sha256.Sum256(b), st.ModTime(), st.Mode())
		return nil
	})
	return out
}

func newEnv(t *testing.T, tweak func(*Config), fill func(src string)) *env {
	d := t.TempDir()
	e := &env{t: t, src: filepath.Join(d, "store"), mnt: filepath.Join(d, "mnt")}
	os.MkdirAll(e.src, 0o755)
	os.MkdirAll(e.mnt, 0o755)
	fill(e.src)
	e.cfg = testConfig(e.src, filepath.Join(d, "cache"), e.mnt)
	if tweak != nil {
		tweak(&e.cfg)
	}
	e.be = &SimBackend{Root: e.src, BootDelay: 700 * time.Millisecond}
	e.before = snapshot(t, e.src)
	e.start()
	t.Cleanup(func() {
		e.stop()
		// Wichtigste Regel: Die Quelle ist nach jedem Test unverändert.
		after := snapshot(t, e.src)
		for p, h := range e.before {
			if after[p] != h {
				t.Errorf("QUELLE VERÄNDERT: %s", p)
			}
		}
		if len(after) != len(e.before) {
			t.Errorf("QUELLE VERÄNDERT: %d statt %d Einträge", len(after), len(e.before))
		}
	})
	return e
}

func (e *env) start() {
	e.t.Helper()
	m, err := NewManager(e.cfg, e.be)
	if err != nil {
		e.t.Fatal(err)
	}
	srv, err := Mount(m, e.mnt)
	if err != nil {
		e.t.Fatal(err)
	}
	e.m = m
	e.unmount = func() {
		if err := srv.Unmount(); err != nil {
			e.t.Errorf("Aushängen: %v", err)
			exec.Command("fusermount3", "-uz", e.mnt).Run()
		}
		m.Close()
	}
}

func (e *env) stop() {
	if e.unmount != nil {
		e.unmount()
		e.unmount = nil
	}
}

func (e *env) wait(what string, f func() bool) {
	e.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	e.t.Fatalf("Zeit abgelaufen: %s (Status %+v)", what, e.m.Status())
}

// prime lädt die Grundausstattung und schaltet NAS_MOff_Store danach aus.
func (e *env) prime() {
	e.t.Helper()
	e.be.SetOnline(true)
	e.m.onOnline()
	e.wait("Grundausstattung", func() bool { return e.m.q.size() == 0 })
	e.off()
}

func (e *env) off() {
	e.t.Helper()
	e.wait("Verbindung getrennt", func() bool { return !e.m.pw.IsOnline() })
	e.be.SetOnline(false)
}

func (e *env) wakes() int { e.be.mu.Lock(); defer e.be.mu.Unlock(); return e.be.Wakes }

func (e *env) file(p string) *file {
	e.t.Helper()
	_, f, _ := e.m.find(p)
	if f == nil {
		e.t.Fatalf("%s fehlt im Verzeichnis", p)
	}
	return f
}

func (e *env) same(p string) {
	e.t.Helper()
	a, err := os.ReadFile(filepath.Join(e.mnt, p))
	if err != nil {
		e.t.Fatalf("%s: %v", p, err)
	}
	b, _ := os.ReadFile(filepath.Join(e.src, p))
	if !bytes.Equal(a, b) {
		e.t.Fatalf("%s: Inhalt weicht ab", p)
	}
}

// Künstliche Folgen mit echtem MKV-Kopf, damit die Laufzeit erkannt wird.
func fakeMKV(t *testing.T, p string, size int, seconds float64, seed int64) {
	t.Helper()
	write(t, p, size, seed)
	info := append([]byte{0x2A, 0xD7, 0xB1, 0x83, 0x0F, 0x42, 0x40, 0x44, 0x89, 0x84}, f32(float32(seconds*1000))...)
	h := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 255, 255, 255, 255, 255, 255, 255,
		0x15, 0x49, 0xA9, 0x66, 0x80 | byte(len(info))}
	h = append(append(h, info...), 0x1F, 0x43, 0xB6, 0x75, 0x01, 255, 255, 255, 255, 255, 255, 255)
	f, _ := os.OpenFile(p, os.O_WRONLY, 0)
	f.WriteAt(h, 0)
	f.Close()
	mt := time.Unix(1700000000+seed*1000, 0)
	os.Chtimes(p, mt, mt)
}

func series(t *testing.T, n int) func(string) {
	return func(src string) {
		for i := 1; i <= n; i++ {
			fakeMKV(t, filepath.Join(src, "Anime/Serie", fmt.Sprintf("Folge %d.mkv", i)), big, 1440, int64(i))
		}
		write(t, filepath.Join(src, "Anime/Serie/poster.jpg"), 2<<20, 900)
		fakeMKV(t, filepath.Join(src, "Filme/Film (2020)/Film.mkv"), big, 6600, 901)
	}
}

// ---- Tests ----

func TestStoebernUndStartOhneStore(t *testing.T) {
	e := newEnv(t, nil, series(t, 2))
	e.prime()
	st, err := os.Stat(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
	if err != nil || st.Size() != big {
		t.Fatalf("Größe falsch: %v %v", st, err)
	}
	e.same("Anime/Serie/poster.jpg") // größer als SmallMB, aber Bild
	f, _ := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
	defer f.Close()
	b := make([]byte, 1<<20)
	t0 := time.Now()
	if _, err := f.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadAt(b, big-1<<20); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 300*time.Millisecond {
		t.Errorf("Anfang und Ende brauchten %v", d)
	}
	if e.wakes() != 0 {
		t.Error("Stöbern hat NAS_MOff_Store geweckt")
	}
}

func TestAbspielenWecktUndLiefertAllesRichtig(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.prime()
	e.same("Filme/Film (2020)/Film.mkv")
	if e.wakes() == 0 {
		t.Error("NAS_MOff_Store wurde nicht geweckt")
	}
	e.wait("Film ganz da", e.file("Filme/Film (2020)/Film.mkv").complete)
	e.off()
	w := e.wakes()
	e.same("Filme/Film (2020)/Film.mkv")
	if e.wakes() != w {
		t.Error("vollständiger Film hat NAS_MOff_Store erneut geweckt")
	}
}

func TestVorspulenWartetStattAbzubrechen(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.prime()
	f, _ := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
	defer f.Close()
	got, want := make([]byte, 100000), make([]byte, 100000)
	t0 := time.Now()
	if _, err := f.ReadAt(got, 10<<20+77); err != nil {
		t.Fatalf("Vorspulen brach ab: %v", err)
	}
	if d := time.Since(t0); d < 600*time.Millisecond {
		t.Errorf("zu schnell (%v), NAS_MOff_Store war doch aus", d)
	}
	s, _ := os.Open(filepath.Join(e.src, "Anime/Serie/Folge 1.mkv"))
	defer s.Close()
	s.ReadAt(want, 10<<20+77)
	if !bytes.Equal(got, want) {
		t.Error("falsche Daten")
	}
}

func TestStoreFaelltBeimSchauenAus(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.prime()
	e.be.mu.Lock()
	e.be.failNext = 3 // mehrfach, denn einen einzelnen Fehler verdeckt der Kernel
	e.be.mu.Unlock()
	f, _ := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
	b := make([]byte, 1000)
	if _, err := f.ReadAt(b, 9<<20); err != nil {
		t.Errorf("Lesen brach ab: %v", err)
	}
	f.Close()
	if w := e.wakes(); w != 4 {
		t.Errorf("%d Wecksignale statt 4", w)
	}
	e.be.mu.Lock()
	e.be.failNext = 1 // und noch einmal beim Laden im Hintergrund
	e.be.mu.Unlock()
	e.same("Anime/Serie/Folge 1.mkv")
}

func TestSchreibenIstUnmoeglich(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.prime()
	p := filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv")
	_, errOpen := os.OpenFile(p, os.O_RDWR, 0)
	for n, err := range map[string]error{
		"löschen": os.Remove(p), "Ordner löschen": os.RemoveAll(filepath.Join(e.mnt, "Anime")),
		"umbenennen": os.Rename(p, p+"x"), "kürzen": os.Truncate(p, 1), "öffnen": errOpen,
		"anlegen": os.WriteFile(p+".neu", nil, 0o644), "Rechte": os.Chmod(p, 0o777),
		"Ordner anlegen": os.Mkdir(filepath.Join(e.mnt, "neu"), 0o755),
	} {
		if err == nil {
			t.Errorf("%s war möglich", n)
		} else if !strings.Contains(err.Error(), "read-only") && !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: unerwarteter Fehler %v", n, err)
		}
	}
}

func TestRestDerSerie(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.SeriesSeconds = 1.5; c.Workers = 1 }, series(t, 11))
	e.prime()
	e.be.mu.Lock()
	e.be.Reads, e.be.seen = nil, nil
	e.be.mu.Unlock()
	f, _ := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 9.mkv"))
	defer f.Close()
	if _, err := io.CopyN(io.Discard, f, 5<<20); err != nil {
		t.Fatal(err)
	}
	e.wait("laufende Folge ganz", e.file("Anime/Serie/Folge 9.mkv").complete)
	if e.file("Anime/Serie/Folge 10.mkv").complete() {
		t.Error("Serie wurde vor Ablauf der Frist geladen")
	}
	e.wait("Serie ganz", func() bool {
		for i := 1; i <= 11; i++ {
			if !e.file(fmt.Sprintf("Anime/Serie/Folge %d.mkv", i)).complete() {
				return false
			}
		}
		return true
	})
	e.be.mu.Lock()
	order := strings.Join(e.be.Reads, "|")
	e.be.mu.Unlock()
	if want := "Anime/Serie/Folge 9.mkv|Anime/Serie/Folge 10.mkv|Anime/Serie/Folge 11.mkv|Anime/Serie/Folge 1.mkv|Anime/Serie/Folge 2.mkv"; !strings.HasPrefix(order, want) {
		t.Errorf("Reihenfolge: %s", order)
	}
	if e.file("Filme/Film (2020)/Film.mkv").complete() {
		t.Error("unbeteiligter Film wurde geladen")
	}
	e.off()
	w := e.wakes()
	e.same("Anime/Serie/Folge 10.mkv")
	e.same("Anime/Serie/Folge 3.mkv")
	if e.wakes() != w {
		t.Error("geladene Serie hat NAS_MOff_Store wieder geweckt")
	}
}

func TestZweiteFolgeLaedtSerieSofort(t *testing.T) {
	e := newEnv(t, nil, series(t, 4)) // Frist: 1 Stunde
	e.prime()
	e.same("Anime/Serie/Folge 1.mkv")
	e.same("Anime/Serie/Folge 2.mkv")
	e.wait("Folge 4", e.file("Anime/Serie/Folge 4.mkv").complete)
}

func TestVerdraengenBehaeltVorlauf(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.LimitGB = 0.085; c.SessionSeconds = 0.2 }, series(t, 4))
	e.prime()
	e.same("Anime/Serie/poster.jpg") // am längsten nicht genutzt, muss trotzdem bleiben
	for i := 1; i <= 4; i++ {
		e.same(fmt.Sprintf("Anime/Serie/Folge %d.mkv", i))
		time.Sleep(300 * time.Millisecond)
	}
	e.wait("Ruhe", func() bool { return e.m.q.size() == 0 })
	e.off()
	if err := e.m.checkUsed(); err != nil {
		t.Error(err)
	}
	if u := e.m.Status().UsedGB; u > 0.085 {
		t.Errorf("Grenze überschritten: %.3f GB", u)
	}
	short := 0
	for i := 1; i <= 4; i++ {
		f := e.file(fmt.Sprintf("Anime/Serie/Folge %d.mkv", i))
		if !e.m.baseDone(f) {
			t.Errorf("Folge %d hat ihren Vorlauf verloren", i)
		}
		if !f.complete() {
			short++
		}
	}
	if short == 0 {
		t.Error("es wurde nichts verdrängt")
	}
	// Platz muss wirklich freigegeben sein, nicht nur ausgetragen.
	var disk int64
	filepath.WalkDir(filepath.Join(e.cfg.Cache, "data"), func(p string, d fs.DirEntry, _ error) error {
		var st syscall.Stat_t
		if !d.IsDir() && syscall.Stat(p, &st) == nil {
			disk += st.Blocks * 512
		}
		return nil
	})
	if disk > 87e6 {
		t.Errorf("Cache belegt %d Bytes auf der Platte", disk)
	}
	w := e.wakes()
	e.same("Anime/Serie/poster.jpg")
	if e.wakes() != w {
		t.Error("Bild wurde verdrängt")
	}
	e.same("Anime/Serie/Folge 1.mkv") // nach dem Verdrängen weiter korrekt
}

func TestNeustartOhneStore(t *testing.T) {
	e := newEnv(t, nil, series(t, 2))
	e.prime()
	used := e.m.Status().UsedGB
	e.stop()
	e.start()
	if u := e.m.Status().UsedGB; u != used {
		t.Errorf("belegt %v statt %v", u, used)
	}
	e.same("Anime/Serie/poster.jpg")
	b := make([]byte, 1<<20)
	f, err := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 2.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	if e.wakes() != 0 {
		t.Error("Neustart hat NAS_MOff_Store geweckt")
	}
}

func TestWartehinweis(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.be.BootDelay = 2500 * time.Millisecond
	e.prime()
	if e.m.WaitInfo().Waiting {
		t.Error("meldet Warten ohne Grund")
	}
	read := func(off int64) {
		f, _ := os.Open(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
		defer f.Close()
		f.ReadAt(make([]byte, 10), off)
	}
	go read(10 << 20)
	e.wait("Hinweis", func() bool { return e.m.WaitInfo().Waiting })
	if w := e.m.WaitInfo(); w.State != "starting" || w.Remaining < 60 || w.Remaining > 120 {
		t.Errorf("ohne Messung gelten 2 Minuten: %+v", w)
	}
	e.wait("Hinweis weg", func() bool { return !e.m.WaitInfo().Waiting })
	e.off()
	e.stop()
	e.start() // die gemessene Zeit übersteht einen Neustart
	go read(8 << 20)
	e.wait("Hinweis", func() bool { return e.m.WaitInfo().Waiting })
	if w := e.m.WaitInfo(); w.Remaining > 3 {
		t.Errorf("gemessene Hochfahrzeit nicht genutzt: %+v", w)
	}
	e.wait("Hinweis weg", func() bool { return !e.m.WaitInfo().Waiting })
}

func TestAuffuellenWecktNicht(t *testing.T) {
	e := newEnv(t, nil, series(t, 6))
	e.be.BytesPerS = 20e6
	e.be.SetOnline(true)
	go e.m.onOnline()
	e.wait("angefangen", func() bool { return e.m.Status().UsedGB > 0.003 })
	e.be.SetOnline(false) // NAS_MOff_Store geht mittendrin aus
	e.wait("aufgehört", func() bool { return e.m.q.size() == 0 })
	time.Sleep(time.Second)
	if e.wakes() != 0 {
		t.Error("Auffüllen hat NAS_MOff_Store geweckt")
	}
	e.prime() // beim nächsten Mal geht es weiter
	if !e.m.baseDone(e.file("Anime/Serie/Folge 6.mkv")) {
		t.Error("Vorlauf fehlt")
	}
}

func TestShokoBenenntUmUndErsetzt(t *testing.T) {
	e := newEnv(t, nil, series(t, 3))
	e.prime()
	old := filepath.Join(e.src, "Anime/Serie/Folge 1.mkv")
	os.Rename(old, filepath.Join(e.src, "Anime/Serie/Serie - 01.mkv")) // durch den Test, nicht durch den Layer
	fakeMKV(t, filepath.Join(e.src, "Anime/Serie/Folge 2.mkv"), big+5000, 1440, 77)
	e.before = snapshot(t, e.src)
	e.be.mu.Lock()
	e.be.ReadBytes = 0
	e.be.mu.Unlock()
	id := e.file("Anime/Serie/Folge 1.mkv").e.ID
	e.prime()
	if _, _, ok := e.m.find("Anime/Serie/Folge 1.mkv"); ok {
		t.Error("alter Name noch da")
	}
	if e.file("Anime/Serie/Serie - 01.mkv").e.ID != id {
		t.Error("umbenannte Folge wurde neu geladen")
	}
	if err := e.m.checkUsed(); err != nil {
		t.Error(err)
	}
	e.same("Anime/Serie/Serie - 01.mkv")
	e.same("Anime/Serie/Folge 2.mkv")
}

func TestGeaenderteDateiWirdNieGemischt(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.SyncMinSeconds = 3600 }, series(t, 1)) // kein Abgleich beim Wecken
	e.prime()
	p := filepath.Join(e.src, "Anime/Serie/Folge 1.mkv")
	fakeMKV(t, p, big, 1440, 55) // gleiche Größe, anderer Inhalt, Layer weiß noch nichts
	e.before = snapshot(t, e.src)
	if a, err := os.ReadFile(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv")); err == nil {
		if b, _ := os.ReadFile(p); !bytes.Equal(a, b) {
			t.Fatal("alter Anfang mit neuem Rest gemischt")
		}
	}
	e.wait("neuer Stand", func() bool {
		a, err := os.ReadFile(filepath.Join(e.mnt, "Anime/Serie/Folge 1.mkv"))
		b, _ := os.ReadFile(p)
		return err == nil && bytes.Equal(a, b)
	})
}

func TestLeereListeLoeschtNichts(t *testing.T) {
	e := newEnv(t, nil, series(t, 1))
	e.prime()
	root := e.be.Root
	e.be.Root = t.TempDir() // Freigabe wirkt leer, z. B. nicht eingehängt
	e.be.SetOnline(true)
	if err := e.m.Sync(true); err == nil {
		t.Error("leere Liste wurde übernommen")
	}
	e.off()
	e.be.Root = root
	e.same("Anime/Serie/poster.jpg")
}

func TestCacheOrdnerSchutz(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "medien/film.mkv"), 1000, 1)
	if _, err := OpenStore(filepath.Join(d, "medien"), ""); err == nil {
		t.Error("Ordner mit fremden Dateien wurde als Cache angenommen")
	}
	if _, err := OpenStore(filepath.Join(d, "medien/cache"), filepath.Join(d, "medien")); err == nil {
		t.Error("Cache in der Quelle wurde angenommen")
	}
	s, err := OpenStore(filepath.Join(d, "cache"), filepath.Join(d, "medien"))
	if err != nil {
		t.Fatal(err)
	}
	if s.root.Remove("../medien/film.mkv") == nil {
		t.Error("Löschen außerhalb des Caches war möglich")
	}
	os.Symlink(filepath.Join(d, "medien"), filepath.Join(d, "cache", "link"))
	if s.root.Remove("link/film.mkv") == nil {
		t.Error("Löschen über einen Symlink war möglich")
	}
}

func TestVieleGleichzeitig(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.LimitGB = 0.1; c.SessionSeconds = 0.05 }, series(t, 6))
	e.prime()
	errs := make(chan error, 12)
	for w := range 12 {
		go func() {
			r := rand.New(rand.NewSource(int64(w)))
			p := fmt.Sprintf("Anime/Serie/Folge %d.mkv", w%6+1)
			a, err := os.Open(filepath.Join(e.mnt, p))
			if err != nil {
				errs <- err
				return
			}
			defer a.Close()
			b, _ := os.Open(filepath.Join(e.src, p))
			defer b.Close()
			x, y := make([]byte, 300000), make([]byte, 300000)
			for range 40 {
				off := r.Int63n(big - 300000)
				if _, err := a.ReadAt(x, off); err != nil {
					errs <- fmt.Errorf("%s @%d: %w", p, off, err)
					return
				}
				b.ReadAt(y, off)
				if !bytes.Equal(x, y) {
					errs <- fmt.Errorf("%s @%d: falsche Daten", p, off)
					return
				}
			}
			errs <- nil
		}()
	}
	for range 12 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	e.wait("Ruhe", func() bool { return e.m.q.size() == 0 })
	// Der Kernel liest im Hintergrund voraus, das darf erst auslaufen.
	var err error
	for range 100 {
		if err = e.m.checkUsed(); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Errorf("Platzbuchung stimmt dauerhaft nicht: %v", err)
	}
}

// Echte Container von ffmpeg: Laufzeit richtig, und ffprobe kommt ohne NAS_MOff_Store aus.
func TestEchteVideosMitFFprobe(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg fehlt")
	}
	e := newEnv(t, func(c *Config) { c.PlayMB = 12; c.HeadSeconds = 15 }, func(src string) {
		os.MkdirAll(filepath.Join(src, "Filme"), 0o755)
		for _, x := range []string{"mkv", "avi", "mp4"} {
			a := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=10:d=90", "-c:v", "rawvideo", "-pix_fmt", "yuv420p"}
			if x == "mp4" {
				a = []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=25:d=90", "-c:v", "mpeg4", "-b:v", "8M", "-minrate", "8M", "-maxrate", "8M", "-bufsize", "8M"}
			}
			if out, err := exec.Command("ffmpeg", append(a, filepath.Join(src, "Filme", "v."+x))...).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	})
	for _, x := range []string{"mkv", "avi", "mp4"} {
		f, _ := os.Open(filepath.Join(e.src, "Filme", "v."+x))
		st, _ := f.Stat()
		if d := mediaDuration(f, st.Size()); d < 89*time.Second || d > 91*time.Second {
			t.Errorf("%s: Laufzeit %v statt 90 s", x, d)
		}
		f.Close()
	}
	e.prime()
	for _, x := range []string{"mkv", "avi", "mp4"} {
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", filepath.Join(e.mnt, "Filme", "v."+x)).CombinedOutput()
		if err != nil || !strings.HasPrefix(string(out), "90.") {
			t.Errorf("%s: ffprobe %v %s", x, err, out)
		}
		if w := e.wakes(); w != 0 {
			t.Errorf("%s: ffprobe hat NAS_MOff_Store geweckt", x)
			break
		}
	}
	// Ganzes Abspielen aus dem ausgeschalteten Zustand
	out, err := exec.CommandContext(context.Background(), "ffmpeg", "-v", "error", "-i", filepath.Join(e.mnt, "Filme/v.mkv"), "-f", "null", "-").CombinedOutput()
	if err != nil || len(out) > 0 {
		t.Errorf("Abspielen: %v %s", err, out)
	}
}

func TestNatuerlicheSortierung(t *testing.T) {
	if !naturalLess("Folge 2.mkv", "Folge 10.mkv") || naturalLess("Folge 10", "Folge 9") || naturalLess("a", "a") {
		t.Error("Sortierung falsch")
	}
}

func f32(v float32) []byte { return binary.BigEndian.AppendUint32(nil, math.Float32bits(v)) }
