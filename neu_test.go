package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

type neuEnv struct {
	*ausgangEnv
	m        *Manager
	ro, rw   string // Laufwerke
	nas, neu string
	zu       func()
	imp      *ImportConfig
	tg       *TelegramConfig
	fest     bool // Löschen verboten
}

func neuesLaufwerk(t *testing.T, imp ...*ImportConfig) *neuEnv {
	d := t.TempDir()
	e := &neuEnv{ausgangEnv: &ausgangEnv{t: t, d: d, port: 20000 + os.Getpid()%20000},
		ro: d + "/ro", rw: d + "/rw", nas: d + "/ziel", neu: d + "/neu"}
	for _, p := range []string{e.ro, e.rw, e.neu, d + "/store"} {
		os.MkdirAll(p, 0o755)
	}
	for _, i := range imp {
		e.imp = i
		i.From, i.Backup, i.ShokoKeyFile = d+"/permanent", d+"/sicherung", d+"/key"
		os.Mkdir(i.From, 0o755)
		os.Mkdir(i.Backup, 0o755)
		e.legt(d, "key", "schluessel\n")
	}
	e.legt(e.nas, "Anime/Alt/1.mkv", "alt eins")
	e.legt(e.nas, "Filme/F/f.mkv", "film")
	e.an()
	e.start()
	t.Cleanup(func() { e.zu(); e.stop() })
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *neuEnv) start() {
	e.t.Helper()
	cfg := testConfig("", e.d+"/cache", e.ro)
	cfg.SMB = &SMBConfig{Host: "127.0.0.1", Port: e.port, Share: "ziel", Credentials: e.d + "/cred"}
	cfg.Write = &WriteConfig{Mount: e.rw, Dirs: []string{"Anime"}, New: e.neu, Credentials: e.d + "/cred", SettleSeconds: -1}
	cfg.Import, cfg.Telegram, cfg.NoDelete = e.imp, e.tg, e.fest
	if err := cfg.check(); err != nil {
		e.t.Fatal(err)
	}
	be, err := NewSMBBackend(cfg.SMB)
	if err != nil {
		e.t.Fatal(err)
	}
	if e.m, err = NewManager(cfg, be); err != nil {
		e.t.Fatal(err)
	}
	if err := e.m.StartWrite(); err != nil {
		e.t.Fatal(err)
	}
	if err := e.m.StartImport(); err != nil {
		e.t.Fatal(err)
	}
	var srvs []*fuse.Server
	for _, f := range []func() (*fuse.Server, error){
		func() (*fuse.Server, error) { return Mount(e.m, e.ro) },
		func() (*fuse.Server, error) { return MountWrite(e.m, e.rw) },
	} {
		s, err := f()
		if err != nil {
			e.t.Fatal(err)
		}
		srvs = append(srvs, s)
	}
	e.a = e.m.outbox[0]
	m := e.m
	e.zu = func() {
		for _, s := range srvs {
			if err := s.Unmount(); err != nil {
				e.t.Errorf("Aushängen: %v", err)
			}
		}
		m.Close()
	}
}

func (e *neuEnv) will(was string, err error, want error) {
	e.t.Helper()
	if !errors.Is(err, want) {
		e.t.Errorf("%s: %v statt %v", was, err, want)
	}
}

func (e *neuEnv) liste(root, d string, want ...string) {
	e.t.Helper()
	ents, err := os.ReadDir(filepath.Join(root, d))
	var got []string
	for _, x := range ents {
		got = append(got, x.Name())
	}
	if err != nil || !slices.Equal(got, want) {
		e.t.Errorf("%s: %q %v statt %q", d, got, err, want)
	}
}

func TestNeuSchreiben(t *testing.T) {
	e := neuesLaufwerk(t)
	gross := strings.Repeat("0123456789abcdef", 300_000) // 4,8 MB
	vorher := snapshot(t, e.nas)

	// Anlegen, umbenennen, verschieben wie ein Einsortierprogramm.
	e.legt(e.rw, "Anime/Neu 😀/roh.mkv", gross)
	mt := time.Unix(1600000000, 0)
	e.will("Zeit", os.Chtimes(e.rw+"/Anime/Neu 😀/roh.mkv", mt, mt), nil)
	sieht, err := os.Open(e.ro + "/Anime/Neu 😀/roh.mkv") // ein Player hat sie schon offen
	if err != nil {
		t.Fatal(err)
	}
	e.will("umbenennen", os.Rename(e.rw+"/Anime/Neu 😀/roh.mkv", e.rw+"/Anime/Neu 😀/01.mkv"), nil)
	e.ist(e.ro, "Anime/Neu 😀/01.mkv", gross)
	sieht.Close()
	e.will("Ordner umbenennen", os.Rename(e.rw+"/Anime/Neu 😀", e.rw+"/Anime/Serie"), nil)
	e.ist(e.rw, "Anime/Serie/01.mkv", gross)
	e.legt(e.rw, "Anime/Neu 😀/roh.mkv", "ganz andere") // alter Name, neue Datei
	e.ist(e.rw, "Anime/Neu 😀/roh.mkv", "ganz andere")
	e.ist(e.rw, "Anime/Serie/01.mkv", gross)
	e.legt(e.rw, "Anime/Alt/2.mkv", "neu in alter Serie")
	e.liste(e.rw, "Anime/Alt", "1.mkv", "2.mkv")
	e.liste(e.ro, "Anime", "Alt", "Neu 😀", "Serie") // auch im normalen Laufwerk sofort da
	e.ist(e.ro, "Anime/Serie/01.mkv", gross)

	// Was auf dem NAS liegt, und alles außerhalb, ist unantastbar.
	w := e.rw + "/"
	e.will("überschreiben", os.WriteFile(w+"Anime/Alt/1.mkv", []byte("x"), 0o644), syscall.EROFS)
	e.will("kürzen", os.Truncate(w+"Anime/Alt/1.mkv", 0), syscall.EROFS)
	e.will("löschen", os.Remove(e.ro+"/Anime/Alt/1.mkv"), syscall.EROFS)
	e.legt(e.rw, "Anime/Alt/weg.mkv", "weg")
	e.will("Neues löschen", os.Remove(w+"Anime/Alt/weg.mkv"), nil)
	e.ist(e.neu, "Anime/Alt/weg.mkv", "")
	e.will("Filme umbenennen", os.Rename(w+"Filme/F/f.mkv", w+"Filme/F/g.mkv"), syscall.EROFS)
	e.will("Altes hinausschieben", os.Rename(w+"Anime/Alt/1.mkv", w+"Filme/F/1.mkv"), syscall.EROFS)
	e.will("Altes auf Neues", os.Rename(w+"Anime/Alt/1.mkv", w+"Anime/Alt/2.mkv"), syscall.EEXIST)
	e.will("alten Ordner umbenennen", os.Rename(w+"Anime/Alt", w+"Anime/Alt2"), syscall.EROFS)
	e.will("Wurzel umbenennen", os.Rename(w+"Anime", w+"Anime2"), syscall.EROFS)
	e.will("ersetzen", os.Rename(w+"Anime/Alt/2.mkv", w+"Anime/Alt/1.mkv"), syscall.EEXIST)
	e.will("Neues ersetzen", os.Rename(w+"Anime/Alt/2.mkv", w+"Anime/Serie/01.mkv"), syscall.EEXIST)
	e.will("anderswo anlegen", os.WriteFile(w+"Filme/F/x", nil, 0o644), syscall.EROFS)
	e.will("oben anlegen", os.WriteFile(w+"x", nil, 0o644), syscall.EROFS)
	e.will("hinausschieben", os.Rename(w+"Anime/Alt/2.mkv", w+"Filme/F/2.mkv"), syscall.EROFS)
	e.will("unmöglicher Name", os.WriteFile(w+"Anime/Alt/was?.mkv", nil, 0o644), syscall.EINVAL)
	for _, p := range []string{"Anime/Alt/3.mkv", "Anime/Alt/2.mkv"} {
		e.will("normales Laufwerk "+p, os.WriteFile(e.ro+"/"+p, []byte("x"), 0o644), syscall.EROFS)
	}
	e.will("leerer Ordner", errors.Join(os.Mkdir(w+"Anime/Leer", 0o755), os.Remove(w+"Anime/Leer")), nil)
	if n := snapshot(t, e.nas); len(n) != len(vorher) {
		t.Error("schon vor der Übertragung auf dem NAS")
	}

	// Offene Dateien bleiben liegen, der Rest zieht um.
	f, err := os.OpenFile(w+"Anime/Alt/2.mkv", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	lesend, err := os.Open(w + "Anime/Serie/01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	defer lesend.Close()
	if err := e.lauf(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.nas + "/Anime/Alt/2.mkv"); err == nil {
		t.Error("offene Datei übertragen")
	}
	f.WriteString("!")
	f.Close()
	e.ist(e.nas, "Anime/Serie/01.mkv", gross)
	b := make([]byte, 16)
	if _, err := lesend.ReadAt(b, 4<<20); err != nil || string(b) != gross[:16] {
		t.Errorf("Lesen über den Umzug hinweg: %q %v", b, err)
	}
	for end := time.Now().Add(5 * time.Second); e.m.outbox[0].Status().Pending > 0 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		e.lauf() // Schließen kommt beim Laufwerk etwas später an
	}
	e.ist(e.nas, "Anime/Alt/2.mkv", "neu in alter Serie!")
	e.liste(e.neu, "")
	e.liste(e.rw, "Anime/Alt", "1.mkv", "2.mkv")

	// Danach normale Dateien im Cache, auch nach Abgleich, Ausfall und Neustart.
	check := func(was string) {
		t.Helper()
		e.ist(e.ro, "Anime/Serie/01.mkv", gross)
		e.ist(e.rw, "Anime/Alt/2.mkv", "neu in alter Serie!")
		if err := e.m.checkUsed(); err != nil {
			t.Errorf("%s: %v", was, err)
		}
	}
	check("gleich")
	vor := e.m.files["Anime/Serie/01.mkv"]
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	if e.m.files["Anime/Serie/01.mkv"] != vor || !vor.complete() {
		t.Error("Abgleich hat die Cache-Kopie verworfen")
	}
	lesend.Close()
	e.stop()
	check("NAS aus")
	e.zu()
	e.start()
	check("Neustart")
	e.an()
	for p, x := range vorher {
		if snapshot(t, e.nas)[p] != x {
			t.Errorf("%s auf dem NAS verändert", p)
		}
	}
}

// Fremde Datei am Ziel, angefangene Übertragung, Neustart dazwischen.
func TestNeuUnterbrochen(t *testing.T) {
	e := neuesLaufwerk(t)
	gross := strings.Repeat("fedcba9876543210", 200_000)
	e.legt(e.rw, "Anime/S/1.mkv", gross)
	e.legt(e.rw, "Anime/S/2.mkv", "meins")
	e.legt(e.nas, "Anime/S/2.mkv", "von Hand dorthin gelegt")
	st, _ := os.Lstat(e.neu + "/Anime/S/1.mkv")
	if err := e.m.neu.begin("Anime/S/1.mkv", st); err != nil {
		t.Fatal(err)
	}
	e.legt(e.nas, "Anime/S/1.mkv", gross[:1_000_000]) // so weit kam die Übertragung
	e.m.Sync(true)
	e.ist(e.ro, "Anime/S/1.mkv", gross) // nie die halbe Datei zeigen
	e.zu()
	e.start()
	e.ist(e.ro, "Anime/S/1.mkv", gross)
	e.will("umbenennen", os.Rename(e.rw+"/Anime/S/1.mkv", e.rw+"/Anime/S/x.mkv"), syscall.EBUSY)
	e.will("Ordner umbenennen", os.Rename(e.rw+"/Anime/S", e.rw+"/Anime/T"), syscall.EROFS)
	e.will("schreiben", os.WriteFile(e.rw+"/Anime/S/1.mkv", nil, 0o644), syscall.EBUSY)
	if err := e.lauf(); err != nil {
		t.Fatal(err)
	}
	e.ist(e.nas, "Anime/S/1.mkv", gross)
	e.ist(e.neu, "Anime/S/1.mkv", "")
	e.ist(e.ro, "Anime/S/1.mkv", gross)
	e.ist(e.nas, "Anime/S/2.mkv", "von Hand dorthin gelegt")
	e.ist(e.rw, "Anime/S/2.mkv", "meins")
	if s := e.a.Status(); s.Pending != 1 || len(s.Problems) != 1 {
		t.Errorf("Status: %+v", s)
	}
	if err := e.m.checkUsed(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(e.rw + "/Anime/fehlt"); !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
}
