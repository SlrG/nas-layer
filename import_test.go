package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// falscherShoko sortiert beim Anstoß alles ein, was in plan steht: kopieren
// aufs Laufwerk, dann im Eingang löschen, wie Shoko über zwei Freigaben.
type falscherShoko struct {
	e     *neuEnv
	plan  map[string]string
	scans int
	antw  int
	url   string
	kennt map[string]string // Pfad im Eingang oder in der Schnittstelle -> Antwort
}

func neuerShoko(t *testing.T) *falscherShoko {
	s := &falscherShoko{plan: map[string]string{}, antw: 200}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := s.kennt[r.URL.Query().Get("path")]; strings.HasSuffix(r.URL.Path, "/PathEndsWith") && a != "" {
			io.WriteString(w, a)
			return
		}
		if r.URL.Path == "/api/v3/Queue" && s.kennt[r.URL.Path] != "" {
			io.WriteString(w, s.kennt[r.URL.Path])
			return
		}
		if strings.HasSuffix(r.URL.Path, "/Hash/ED2K") && r.Header.Get("apikey") == "schluessel" {
			if a := s.kennt[r.URL.RawQuery]; a != "" {
				io.WriteString(w, a)
			} else {
				w.WriteHeader(404)
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v3/Episode/") {
			io.WriteString(w, s.kennt[r.URL.Path])
			return
		}
		if r.Header.Get("apikey") != "schluessel" || r.URL.Path != "/api/v3/ManagedFolder/7/Scan" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(s.antw)
		if s.antw == 200 {
			s.scans++
		}
	}))
	t.Cleanup(h.Close)
	s.url = h.URL
	return s
}

func (s *falscherShoko) sortiert() {
	s.e.t.Helper()
	for von, nach := range s.plan {
		b, err := os.ReadFile(filepath.Join(s.e.imp.From, von))
		if err != nil {
			s.e.t.Fatal(err)
		}
		s.e.legt(s.e.rw, nach, string(b))
		os.Remove(filepath.Join(s.e.imp.From, von))
	}
}

func importEnv(t *testing.T) (*neuEnv, *falscherShoko) {
	s := neuerShoko(t)
	s.e = neuesLaufwerk(t, &ImportConfig{ShokoURL: s.url, ShokoFolder: 7, SettleSeconds: -1})
	return s.e, s
}

func (e *neuEnv) problem(name, want string) {
	e.t.Helper()
	for _, s := range e.m.Status().Import {
		if s.Name == name {
			if (want == "") != (s.Problem == "") || !strings.Contains(s.Problem, want) {
				e.t.Errorf("%s: Problem %q statt %q", name, s.Problem, want)
			}
			return
		}
	}
	e.t.Errorf("%s fehlt im Status", name)
}

// umzug wartet, bis alles Übertragbare drüben ist.
func (e *neuEnv) umzug(rest int) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		if err := e.lauf(); err != nil {
			e.t.Fatal(err)
		}
		if e.a.scan(time.Now()); e.a.Status().Pending <= rest {
			return
		}
		if time.Now().After(end) {
			e.t.Fatalf("bleibt liegen: %+v", e.a.Status())
		}
	}
}

func TestImport(t *testing.T) {
	e, s := importEnv(t)
	film := strings.Repeat("0123456789abcdef", 100_000)
	f := e.imp.From
	e.legt(f, "Serie 😀/Folge 1.mkv", film+"1")
	e.legt(f, "Serie 😀/Folge 10.mkv", film+"10")
	e.legt(f, "Serie 😀/Folge 1.ger.ass", "ut 1")
	e.legt(f, "Serie 😀/Subs/Folge 10.ass", "ut 10")
	e.legt(f, "Serie 😀/fonts/Comic.ttf", "schrift")
	e.legt(f, "Serie 😀/cover.jpg", "bild")
	e.legt(f, "Andere/a.mkv", "andere serie")
	si := e.imp.Backup
	s.antw = 401
	now := time.Now()
	e.m.imp.step(now)
	e.ist(si, "Serie 😀/Folge 1.mkv", film+"1")
	e.ist(si, "Serie 😀/Subs/Folge 10.ass", "ut 10")
	e.problem("Serie 😀", "API-Schlüssel")
	s.antw = 200
	e.m.imp.step(now.Add(6 * time.Minute))
	if s.scans != 2 {
		t.Fatalf("%d Anstöße", s.scans)
	}
	e.problem("Serie 😀", "")

	// Shoko erkennt nur eine Folge.
	s.plan = map[string]string{"Serie 😀/Folge 1.mkv": "Anime/Titel/Titel - 01.mkv"}
	s.sortiert()
	e.umzug(0)
	e.ist(e.nas, "Anime/Titel/Titel - 01.mkv", film+"1")
	e.m.imp.step(now.Add(10 * time.Minute))
	e.problem("Serie 😀", "")
	e.m.imp.step(now.Add(3 * time.Hour))
	e.problem("Serie 😀", "Eine Folge hat Shoko noch nicht einsortiert")
	e.ist(si, "Serie 😀/Folge 1.mkv", film+"1") // alles bleibt, auch das Übertragene

	// Neustart dazwischen, dann die zweite Folge.
	e.zu()
	e.start()
	s.plan = map[string]string{"Serie 😀/Folge 10.mkv": "Anime/Titel/Titel - 10.mkv"}
	s.sortiert()
	e.m.imp.step(now.Add(4 * time.Hour))
	e.ist(si, "Serie 😀/Folge 10.mkv", film+"10") // noch nicht auf dem NAS
	e.umzug(0)
	e.m.imp.step(now.Add(4 * time.Hour)) // zieht die Beigaben nach
	e.ist(si, "Serie 😀/Folge 1.ger.ass", "ut 1")
	e.umzug(0)
	e.ist(f, "Serie 😀/cover.jpg", "bild") // bis zuletzt
	e.legt(f, "Serie 😀/spaeter.txt", "dazugelegt")
	e.legt(f, "Serie 😀/fonts/Comic.ttf", "Schrift") // gleich lang, anderer Inhalt
	if err := e.m.imp.Decide("Serie 😀", "delete", nil); err == nil {
		t.Error("Entscheidung vor der Frage angenommen")
	}
	e.m.imp.step(now.Add(4 * time.Hour)) // fragt nur
	e.ist(f, "Serie 😀/cover.jpg", "bild")
	e.ist(si, "Serie 😀/Folge 1.mkv", film+"1")
	for _, s := range e.m.Status().Import {
		if s.Name == "Serie 😀" && !slices.Equal(s.Rests, []string{"Folge 1.ger.ass", "Subs/Folge 10.ass", "cover.jpg"}) {
			t.Errorf("Reste: %q", s.Rests)
		}
	}
	if err := e.m.imp.Decide("Serie 😀", "delete", nil); err != nil {
		t.Fatal(err)
	}
	e.m.imp.step(now.Add(4 * time.Hour))
	e.ist(e.nas, "Anime/Titel/Titel - 01.ger.ass", "ut 1")
	e.ist(e.nas, "Anime/Titel/Titel - 10.ass", "ut 10")
	e.ist(e.nas, "Anime/Titel/Fonts/Comic.ttf", "schrift")
	e.ist(si, "Serie 😀", "")
	e.ist(si, "Serie 😀.json", "")
	e.ist(si, "Andere/a.mkv", "andere serie")
	for _, p := range []string{"cover.jpg", "Folge 1.ger.ass", "Subs"} {
		e.ist(f, "Serie 😀/"+p, "")
	}
	e.ist(f, "Serie 😀/spaeter.txt", "dazugelegt")
	e.ist(f, "Serie 😀/fonts/Comic.ttf", "Schrift")
	e.ist(f, "Andere/a.mkv", "andere serie")
	n := len(e.m.imp.batches)
	e.m.imp.step(now.Add(5 * time.Hour))
	if len(e.m.imp.batches) != n {
		t.Error("Reste wurden als neue Serie behandelt")
	}
	if err := e.m.checkUsed(); err != nil {
		t.Error(err)
	}
}

func TestImportUnklar(t *testing.T) {
	e, s := importEnv(t)
	film := strings.Repeat("fedcba9876543210", 100_000)
	f, si := e.imp.From, e.imp.Backup
	e.legt(f, "S/1.mkv", film)
	e.legt(f, "S/fremd.srt", "passt zu nichts")
	e.legt(f, "S/1.srt", "meiner")
	now := time.Now()
	e.m.imp.step(now)

	// Abgebrochene Kopie und Untergeschobenes werden nicht übertragen.
	e.legt(e.rw, "Anime/T/01.mkv", film[:500_000])
	e.legt(e.rw, "Anime/T/anders.mkv", "nie gesichert")
	time.Sleep(200 * time.Millisecond)
	e.lauf()
	e.ist(e.nas, "Anime/T", "")
	if st := e.a.Status(); len(st.Problems) != 2 {
		t.Errorf("%+v", st)
	}
	// Shoko holt es unter anderem Namen nach.
	s.plan = map[string]string{"S/1.mkv": "Anime/T/02.mkv"}
	s.sortiert()
	e.legt(e.nas, "Anime/T/02.srt", "liegt schon da")
	e.umzug(2)
	e.ist(e.nas, "Anime/T/02.mkv", film)
	if err := e.m.Sync(true); err != nil {
		t.Fatal(err)
	}
	e.m.imp.step(now.Add(time.Minute))
	e.problem("S", "fremd.srt: Untertitel passt zu keiner Folge")
	e.problem("S", "1.srt: am Ziel liegt schon etwas anderes")
	e.ist(e.nas, "Anime/T/02.srt", "liegt schon da")
	for p, c := range map[string]string{"S/1.mkv": film, "S/fremd.srt": "passt zu nichts", "S/1.srt": "meiner"} {
		e.ist(si, p, c)
	}
	// Dieselbe Serie noch einmal, während die alte Sicherung noch liegt.
	e.legt(f, "S/2.mkv", "zweite")
	e.m.imp.step(now.Add(2 * time.Minute))
	e.ist(si, "S (2)/2.mkv", "zweite")
	e.ist(si, "S/1.mkv", film)
	// Abbruch mitten im Sichern wird nach dem Neustart gemeldet, nicht gelöscht.
	e.legt(si, "Halb.tmp/x.mkv", "halb")
	e.zu()
	e.start()
	e.problem("Halb.tmp", "unvollständige Sicherung")
	e.ist(si, "Halb.tmp/x.mkv", "halb")
}

func TestImportBehalten(t *testing.T) {
	e, s := importEnv(t)
	f, si := e.imp.From, e.imp.Backup
	e.legt(f, "S/1.mkv", "eins")
	e.legt(f, "S/2.mkv", "zwei")
	now := time.Now()
	e.m.imp.step(now)
	s.plan = map[string]string{"S/1.mkv": "Anime/T/1.mkv", "S/2.mkv": "Anime/T/2.mkv"}
	s.sortiert()
	e.legt(f, "S/2.mkv", "zwei") // Shoko hat die Folge kopiert, aber liegen lassen
	var mt time.Time
	for _, x := range e.m.imp.batches[0].Items {
		mt = time.Unix(0, x.MTime)
		os.Chtimes(filepath.Join(f, "S", x.Path), mt, mt)
	}
	e.umzug(0)
	e.m.imp.step(now)
	e.ist(si, "S/2.mkv", "zwei")
	if err := e.m.imp.Decide("S", "keep", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 { // auch nach einem Neustart keine neue Serie daraus machen
		e.m.imp.step(now)
		e.m.imp.step(now)
		e.ist(f, "S/2.mkv", "zwei")
		e.ist(si, "S", "")
		if n := len(e.m.Status().Import); n != 0 || s.scans != 1 {
			t.Errorf("%d Einträge, %d Anstöße", n, s.scans)
		}
		e.zu()
		e.start()
	}
	os.Remove(f + "/S/2.mkv")
	e.m.imp.step(now)
	e.ist(si, "S.json", "")
}

// Shoko lässt liegen, was es schon hat. Dann fragt nas-layer mit Begründung.
func TestImportDuplikate(t *testing.T) {
	e, s := importEnv(t)
	f, si := e.imp.From, e.imp.Backup
	now := time.Now()
	spaet := now.Add(3 * time.Hour)
	hat := func(src string, size, folder int, rel, serien string) string {
		return fmt.Sprintf(`[{"ID":1,"Size":%d,"SeriesIDs":[%s],"Locations":[{"ManagedFolderID":7,"RelativePath":"/%s","IsAccessible":true},{"ManagedFolderID":%d,"RelativePath":"/%s","IsAccessible":true}]}]`, size, serien, src, folder, rel)
	}
	const folge = `{"EpisodeIDs":[{"ID":5}]}`
	s.kennt = map[string]string{
		"Dup/1.mkv":              hat("Dup/1.mkv", 8, 8, "Alt/1.mkv", folge), // wie in neuesLaufwerk
		"Lügt/1.mkv":             hat("Lügt/1.mkv", 8, 8, "Alt/gibtsnicht.mkv", `{"EpisodeIDs":[{"ID":6}]}`),
		"Fremd/1.mkv":            hat("Fremd/1.mkv", 8, 7, "Fremd/1.mkv", ""),
		"Fassung/1.mkv":          hat("Fassung/1.mkv", 9, 7, "Fassung/1.mkv", folge),
		"/api/v3/Episode/5/File": `{"List":[{"ID":2,"Size":8,"Locations":[{"ManagedFolderID":8,"RelativePath":"/Alt/1.mkv","IsAccessible":true}]}]}`,
	}
	e.legt(f, "Dup/1.mkv", "alt eins")
	e.legt(f, "Dup/1.ass", "ut")
	e.legt(f, "Dup/x.ttf", "schrift")
	e.legt(f, "Lügt/1.mkv", "alt eins")
	e.legt(f, "Fremd/1.mkv", "alt eins")
	e.legt(f, "Fassung/1.mkv", "alt eins!")
	e.legt(f, "Weg/1.mkv", "nur hier")
	e.legt(f, "Bleibt/1.mkv", "nur hier 2")
	stand := func(name string) ImportStatus {
		for _, x := range e.m.Status().Import {
			if x.Name == name {
				return x
			}
		}
		return ImportStatus{}
	}
	fragt := func(name, why string, rests ...string) {
		t.Helper()
		x := stand(name)
		if !slices.Equal(x.Rests, rests) || !strings.Contains(strings.Join(x.Why, " "), why) || x.Problem != "" {
			t.Errorf("%s: %+v", name, x)
		}
	}
	for range 3 {
		e.m.imp.step(now)
	}
	fragt("Dup", "Eine Folge ist schon genau so in der Sammlung", "1.ass", "1.mkv", "x.ttf")
	for _, n := range []string{"Lügt", "Fremd", "Fassung"} { // kann noch werden
		if x := stand(n); x.Rests != nil || x.Problem != "" {
			t.Errorf("%s zu früh: %+v", n, x)
		}
	}
	os.Remove(f + "/Weg/1.mkv")
	os.Remove(f + "/Bleibt/1.mkv")
	// Solange Shoko etwas zu tun hat, wird gewartet.
	for k, q := range []string{`{"TotalCount":1,"ScheduledCount":0}`, `{"TotalCount":0,"ScheduledCount":1}`, `{"TotalCount":0,"ScheduledCount":0}`} {
		s.kennt["/api/v3/Queue"] = q
		e.m.imp.step(now.Add(time.Duration(15*k+1) * time.Minute))
		if x := stand("Fremd"); x.Problem != "" {
			t.Errorf("%s zu früh: %+v", q, x)
		}
	}
	spaet = now.Add(42 * time.Minute) // seit 11 Minuten nichts mehr zu tun
	e.m.imp.step(spaet)
	e.problem("Lügt", "erkannt, aber nicht einsortiert")
	e.problem("Fremd", "nicht zuordnen")
	fragt("Fassung", "Von einer Folge gibt es schon eine andere Fassung", "1.mkv")
	fragt("Weg", "nur noch die Sicherung", "1.mkv")
	for n, do := range map[string]string{"Dup": "delete", "Weg": "delete", "Bleibt": "keep", "Fassung": "keep"} {
		if err := e.m.imp.Decide(n, do, nil); err != nil {
			t.Error(err)
		}
	}
	if e.m.imp.Decide("Fremd", "delete", nil) == nil {
		t.Error("Unbekanntes darf nicht zum Löschen angeboten werden")
	}
	e.ist(f, "Dup/1.mkv", "alt eins")
	e.m.imp.step(spaet)
	e.liste(f, "", "Bleibt", "Fassung", "Fremd", "Lügt")
	e.ist(f, "Fassung/1.mkv", "alt eins!")
	e.ist(si, "Dup", "")
	e.ist(si, "Weg", "")
	e.ist(si, "Fassung", "")
	e.ist(si, "Bleibt/1.mkv", "nur hier 2")
	e.ist(si, "Fremd/1.mkv", "alt eins")
	e.ist(e.nas, "Anime/Alt/1.mkv", "alt eins")

	// Shoko löscht das Duplikat selbst: Die Sicherung ist überflüssig.
	kennung, _ := ed2k(strings.NewReader("alt eins"))
	s.kennt["hash="+kennung+"&size=8"] = `{"ID":1,"Size":8,"Locations":[{"ManagedFolderID":8,"RelativePath":"/Alt/1.mkv","IsAccessible":true}]}`
	e.legt(f, "Selbst/1.mkv", "alt eins")
	e.legt(f, "Selbst/2.mkv", "alt eins")
	e.legt(f, "Selbst/1.ass", "ut")
	e.m.imp.step(spaet)
	os.Remove(f + "/Selbst/1.mkv")
	os.Remove(f + "/Selbst/2.mkv")
	for range 3 {
		e.m.imp.step(spaet)
	}
	fragt("Selbst", "2 Folgen sind schon genau so in der Sammlung", "1.ass")
	os.Remove(f + "/Selbst/1.ass")
	for range 2 {
		e.m.imp.step(spaet)
	}
	e.ist(si, "Selbst", "")
	e.ist(si, "Selbst.json", "")

	// Mit dem Schalter wird nicht gefragt und nichts gelöscht.
	e.zu()
	e.fest = true
	e.start()
	e.legt(f, "Dup/1.mkv", "alt eins")
	for range 4 {
		e.m.imp.step(spaet)
	}
	if x := stand("Dup"); x.Name != "" {
		t.Errorf("%+v", x)
	}
	e.ist(f, "Dup/1.mkv", "alt eins")
	e.ist(si, "Dup/1.mkv", "alt eins")
}

func TestED2K(t *testing.T) {
	for in, want := range map[string]string{
		"":    "31D6CFE0D16AE931B73C59D7E0C089C0",
		"abc": "A448017AAF21D8525FC10AE87AA6729D",
	} {
		if got, err := ed2k(strings.NewReader(in)); err != nil || got != want {
			t.Errorf("%q: %s %v", in, got, err)
		}
	}
}
