package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func (e *neuEnv) nachholen() {
	e.t.Helper()
	if err := e.m.ren.run(context.Background(), e.a.b); err != nil {
		e.t.Fatal(err)
	}
}

func (e *neuEnv) kennung(p string) string {
	if _, f, ok := e.m.find(p); ok && f != nil {
		return f.e.ID // ändert sich nie
	}
	return "fehlt"
}

func (e *neuEnv) offen(n, probleme int) {
	e.t.Helper()
	if s := e.m.Status(); s.Renames != n || len(s.RenameProblems) != probleme {
		e.t.Errorf("%d Umbenennungen offen, Probleme %q; erwartet %d und %d", s.Renames, s.RenameProblems, n, probleme)
	}
}

// Umbenennen bei ausgeschaltetem NAS, Neustart dazwischen, dann nachholen.
func TestUmbenennen(t *testing.T) {
	e := neuesLaufwerk(t)
	gross := strings.Repeat("0123456789abcdef", 300_000)
	e.legt(e.nas, "Anime/Alt/2.mkv", gross)
	e.legt(e.nas, "Anime/Alt/3.mkv", "drei")
	e.legt(e.nas, "Anime/Weg/x.mkv", "x")
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	w := e.rw + "/"
	e.ist(e.ro, "Anime/Alt/2.mkv", gross) // danach im Cache
	e.ist(e.ro, "Anime/Alt/3.mkv", "drei")
	e.ist(e.ro, "Anime/Weg/x.mkv", "x")
	id := e.kennung("Anime/Alt/2.mkv")
	offen, err := os.Open(e.ro + "/Anime/Alt/2.mkv")
	if err != nil {
		t.Fatal(err)
	}
	e.stop()

	e.will("Kette 1", os.Rename(w+"Anime/Alt/3.mkv", w+"Anime/Alt/4.mkv"), nil)
	e.will("Kette 2", os.Rename(w+"Anime/Alt/2.mkv", w+"Anime/Alt/3.mkv"), nil)
	e.will("neuer Ordner", os.Mkdir(w+"Anime/Schön 😀", 0o755), nil)
	e.will("verschieben", os.Rename(w+"Anime/Weg/x.mkv", w+"Anime/Schön 😀/falsch.mkv"), nil)
	e.will("noch einmal", os.Rename(w+"Anime/Schön 😀/falsch.mkv", w+"Anime/Schön 😀/1.mkv"), nil)
	e.will("leerer Ordner", os.Remove(w+"Anime/Weg"), nil)
	e.will("voller Ordner", os.Remove(w+"Anime/Alt"), syscall.ENOTEMPTY)
	e.will("Wurzel", os.Remove(w+"Anime"), syscall.EROFS)
	e.will("hin", os.Rename(w+"Anime/Alt/1.mkv", w+"Anime/Alt/9.mkv"), nil)
	e.will("und zurück", os.Rename(w+"Anime/Alt/9.mkv", w+"Anime/Alt/1.mkv"), nil)
	e.will("ersetzen", os.Rename(w+"Anime/Alt/1.mkv", w+"Anime/Alt/4.mkv"), syscall.EEXIST)
	e.offen(4, 0)
	b := make([]byte, 16)
	if _, err := offen.ReadAt(b, 4<<20); err != nil || string(b) != gross[:16] {
		t.Errorf("offene Datei: %q %v", b, err)
	}
	offen.Close()
	sicht := func(was string) {
		t.Helper()
		for _, d := range []string{e.ro, e.rw} {
			e.liste(d, "Anime", "Alt", "Schön 😀")
			e.liste(d, "Anime/Alt", "1.mkv", "3.mkv", "4.mkv")
			e.ist(d, "Anime/Alt/3.mkv", gross)
			e.ist(d, "Anime/Alt/4.mkv", "drei")
			e.ist(d, "Anime/Schön 😀/1.mkv", "x")
		}
		if err := e.m.checkUsed(); err != nil {
			t.Errorf("%s: %v", was, err)
		}
		if e.kennung("Anime/Alt/3.mkv") != id {
			t.Errorf("%s: Cache-Kopie verloren", was)
		}
	}
	time.Sleep(1100 * time.Millisecond)
	sicht("NAS aus")
	e.zu()
	e.start()
	sicht("Neustart, NAS aus")
	e.ist(e.nas, "Anime/Alt/2.mkv", gross)

	e.an()
	e.will("Abgleich", e.m.Sync(true), nil)
	sicht("Abgleich vor dem Nachholen")
	// Ungelesenes kommt unter dem alten Namen vom NAS.
	fi, _, _ := e.m.find("Anime/Alt/3.mkv")
	p := make([]byte, 16)
	if err := e.m.be.ReadAt(context.Background(), fi, p, 0); err != nil || string(p) != gross[:16] {
		t.Errorf("Lesen vom NAS: %q %v", p, err)
	}
	e.m.be.Disconnect()
	e.nachholen()
	e.offen(0, 0)
	e.liste(e.nas, "Anime", "Alt", "Schön 😀")
	e.liste(e.nas, "Anime/Alt", "1.mkv", "3.mkv", "4.mkv")
	e.ist(e.nas, "Anime/Alt/3.mkv", gross)
	e.ist(e.nas, "Anime/Alt/4.mkv", "drei")
	e.ist(e.nas, "Anime/Schön 😀/1.mkv", "x")
	e.liste(e.neu, "")
	e.will("Abgleich", e.m.Sync(true), nil)
	sicht("danach")
	e.zu()
	e.start()
	sicht("Neustart danach")
}

// Auf dem NAS ist inzwischen etwas anders: Nichts wird ersetzt, der wahre
// Stand wird wieder sichtbar, und der Nutzer erfährt davon.
func TestUmbenennenKollision(t *testing.T) {
	e := neuesLaufwerk(t)
	e.legt(e.nas, "Anime/Alt/2.mkv", "zwei")
	e.legt(e.nas, "Anime/Alt/5.mkv", "fünf")
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	w := e.rw + "/Anime/Alt/"
	e.will("1", os.Rename(w+"1.mkv", w+"neu.mkv"), nil)
	e.will("2", os.Rename(w+"2.mkv", w+"zwei.mkv"), nil)
	e.will("3", os.Rename(w+"5.mkv", w+"6.mkv"), nil)
	e.legt(e.nas, "Anime/Alt/neu.mkv", "fremd") // kam dazwischen
	e.legt(e.nas, "Anime/Alt/2.mkv", "verändert")
	e.legt(e.nas, "Anime/Alt/6.mkv", "")
	os.Remove(e.nas + "/Anime/Alt/6.mkv")
	// Abgebrochen nach dem Umbenennen auf dem NAS, vor dem Austragen.
	if err := os.Rename(e.nas+"/Anime/Alt/5.mkv", e.nas+"/Anime/Alt/6.mkv"); err != nil {
		t.Fatal(err)
	}
	e.m.be.Disconnect()
	e.nachholen()
	e.offen(0, 2)
	time.Sleep(1100 * time.Millisecond)
	for _, d := range []string{e.nas, e.ro} {
		e.liste(d, "Anime/Alt", "1.mkv", "2.mkv", "6.mkv", "neu.mkv")
		e.ist(d, "Anime/Alt/1.mkv", "alt eins")
		e.ist(d, "Anime/Alt/2.mkv", "verändert")
		e.ist(d, "Anime/Alt/6.mkv", "fünf")
		e.ist(d, "Anime/Alt/neu.mkv", "fremd")
	}
}

// Neues bekommt den Namen einer umbenannten Datei: erst zieht die alte um.
func TestUmbenennenUndNeues(t *testing.T) {
	e := neuesLaufwerk(t)
	w := e.rw + "/Anime/Alt/"
	e.will("umbenennen", os.Rename(w+"1.mkv", w+"1 alt.mkv"), nil)
	e.legt(e.rw, "Anime/Alt/1.mkv", "neue Fassung")
	time.Sleep(50 * time.Millisecond)
	e.will("Lauf", e.lauf(), nil)
	e.ist(e.nas, "Anime/Alt/1.mkv", "alt eins")
	e.will("Kreis", errors.Join(os.Rename(w+"1 alt.mkv", w+"x.mkv"), os.Rename(w+"x.mkv", w+"1 alt.mkv")), nil)
	e.nachholen()
	for end := time.Now().Add(5 * time.Second); e.a.Status().Pending > 0 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		e.will("Lauf", e.lauf(), nil)
	}
	for _, d := range []string{e.nas, e.ro, e.rw} {
		e.liste(d, "Anime/Alt", "1 alt.mkv", "1.mkv")
		e.ist(d, "Anime/Alt/1 alt.mkv", "alt eins")
		e.ist(d, "Anime/Alt/1.mkv", "neue Fassung")
	}
	e.will("Groß", os.Rename(w+"1 alt.mkv", w+"1 ALT.mkv"), nil)
	e.nachholen()
	e.offen(0, 0)
	e.liste(e.nas, "Anime/Alt", "1 ALT.mkv", "1.mkv")
	e.liste(e.neu, "")
}

// Was ein Programm löscht, ist im Layer sofort weg und auf dem NAS, sobald es an ist.
func TestLoeschen(t *testing.T) {
	e := neuesLaufwerk(t)
	for _, n := range []string{"2", "3", "4", "5"} {
		e.legt(e.nas, "Anime/Alt/"+n+".mkv", "alt "+n)
	}
	e.legt(e.nas, "Anime/Weg/x.mkv", "x")
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	e.ist(e.ro, "Anime/Alt/2.mkv", "alt 2") // im Cache
	w := e.rw + "/Anime/"
	e.zu()
	e.fest = true
	e.start()
	e.will("Schalter", os.Remove(w+"Alt/2.mkv"), syscall.EPERM)
	e.legt(e.rw, "Anime/Alt/neu.mkv", "neu")
	e.will("Schalter, Neues", os.Remove(w+"Alt/neu.mkv"), syscall.EPERM)
	e.will("Ordner bleibt nutzbar", os.Rename(w+"Alt/neu.mkv", w+"Alt/neu 2.mkv"), nil)
	e.zu()
	e.fest = false
	e.start()
	e.will("Neues", os.Remove(w+"Alt/neu 2.mkv"), nil)
	e.stop()
	e.will("nur lesen", os.Remove(e.ro+"/Anime/Alt/2.mkv"), syscall.EROFS)
	e.will("fremder Ordner", os.Remove(e.rw+"/Filme/F/f.mkv"), syscall.EROFS)
	e.will("löschen", os.Remove(w+"Alt/2.mkv"), nil)
	e.will("noch einmal", os.Remove(w+"Alt/2.mkv"), syscall.ENOENT)
	e.will("umbenennen", os.Rename(w+"Alt/3.mkv", w+"Alt/drei.mkv"), nil)
	e.will("dann löschen", os.Remove(w+"Alt/drei.mkv"), nil)
	e.will("Platz nehmen", os.Rename(w+"Alt/4.mkv", w+"Alt/2.mkv"), nil)
	e.will("Ordner leeren", errors.Join(os.Remove(w+"Weg/x.mkv"), os.Remove(w+"Weg")), nil)
	e.will("geändert", os.Remove(w+"Alt/5.mkv"), nil)
	e.legt(e.rw, "Anime/Alt/3.mkv", "neue Fassung")
	sicht := func(d string, namen ...string) {
		t.Helper()
		e.liste(d, "Anime", "Alt")
		e.liste(d, "Anime/Alt", namen...)
		e.ist(d, "Anime/Alt/2.mkv", "alt 4")
		e.ist(d, "Anime/Alt/3.mkv", "neue Fassung")
	}
	time.Sleep(1100 * time.Millisecond)
	sicht(e.ro, "1.mkv", "2.mkv", "3.mkv")
	e.zu()
	e.start()
	sicht(e.rw, "1.mkv", "2.mkv", "3.mkv")
	e.ist(e.nas, "Anime/Alt/2.mkv", "alt 2")
	e.legt(e.nas, "Anime/Alt/5.mkv", "auf dem NAS geändert")

	e.an()
	e.m.be.Disconnect()
	e.nachholen()
	e.offen(0, 1)
	e.umzug(0)
	time.Sleep(1100 * time.Millisecond)
	for _, d := range []string{e.nas, e.ro, e.rw} {
		sicht(d, "1.mkv", "2.mkv", "3.mkv", "5.mkv")
		e.ist(d, "Anime/Alt/5.mkv", "auf dem NAS geändert")
	}
	if err := e.m.checkUsed(); err != nil {
		t.Error(err)
	}
}
