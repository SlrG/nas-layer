package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
}

func neuerShoko(t *testing.T) *falscherShoko {
	s := &falscherShoko{plan: map[string]string{}, antw: 200}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	e.problem("Serie 😀", "1 Folgen hat Shoko noch nicht einsortiert")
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
	e.m.imp.step(now.Add(4 * time.Hour))
	e.ist(e.nas, "Anime/Titel/Titel - 01.ger.ass", "ut 1")
	e.ist(e.nas, "Anime/Titel/Titel - 10.ass", "ut 10")
	e.ist(e.nas, "Anime/Titel/Fonts/Comic.ttf", "schrift")
	e.ist(si, "Serie 😀", "")
	e.ist(si, "Serie 😀.json", "")
	e.ist(si, "Andere/a.mkv", "andere serie")
	e.ist(f, "Serie 😀/cover.jpg", "bild") // im Eingang löscht nas-layer nichts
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
