package main

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
)

// seltsameNamen liefert Namen mit jedem vergebenen Unicode-Zeichen (samt
// Steuerzeichen und privaten Zeichen) und bekannte Problemfälle. Der Schrägstrich
// und NUL können in keinem Dateinamen stehen.
func seltsameNamen(maxBytes int) []string {
	out := []string{
		strings.Repeat("a", 255), strings.Repeat("ä", 127), strings.Repeat("漢", 85), strings.Repeat("😀", 63),
		"Ä composed", "A\u0308 zerlegt", "👨‍👩‍👧‍👦 Familie", "🇩🇪", "\u202eltr.mkv", "\u200b", "e\u0301\u0301\u0301\u0301",
		"%41%2F%2e%2e", "100% #1 & <b>;+ =?.mkv", "a b", " vorn", "-rf", "~", "$(x) `y` 'z'", "[1080p] {x} (y)!", "...", "Zeile\nneu\tTab\r",
		"日本語 アニメ 第１話「始まり」.mkv", "한국어 드라마", "עברית", "العربية", "ภาษาไทย", "Привет", "Folge ① – ½ … “x”",
	}
	var b strings.Builder
	for r := rune(1); r <= unicode.MaxRune; r++ {
		private := r >= 0xE000 && r <= 0xF8FF || r >= 0xF0000 && r <= 0xF0100
		if r == '/' || !(private || unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z, unicode.Cc, unicode.Cf)) {
			continue
		}
		if b.Len()+len(string(r))+1 > maxBytes {
			out = append(out, b.String()+"x")
			b.Reset()
		}
		if b.Len() == 0 {
			b.WriteByte('x') // Rand gesondert geprüft, siehe oben
		}
		b.WriteRune(r)
	}
	return append(out, b.String()+"x")
}

// memBackend hält kleine Dateien im Speicher, der Inhalt ist der eigene Pfad.
type memBackend struct{ files []FileInfo }

func (b *memBackend) Online(context.Context) bool              { return true }
func (b *memBackend) Wake() error                              { return nil }
func (b *memBackend) Disconnect()                              {}
func (b *memBackend) List(context.Context) ([]FileInfo, error) { return b.files, nil }
func (b *memBackend) ReadAt(_ context.Context, fi FileInfo, p []byte, off int64) error {
	copy(p, fi.Path[off:])
	return nil
}

// pruefeNamen liest alles über Laufwerk und WebDAV. want: Pfad -> Inhalt,
// leer = nur auflisten.
func pruefeNamen(t *testing.T, mnt string, want map[string]string) {
	t.Helper()
	srv := httptest.NewServer(DAVHandler(mnt, "", ""))
	defer srv.Close()
	dirs, bad := map[string][]string{}, 0
	fail := func(f string, a ...any) {
		if bad++; bad <= 10 {
			t.Errorf(f, a...)
		}
	}
	for p, w := range want {
		dirs[path.Dir(p)] = append(dirs[path.Dir(p)], path.Base(p))
		if w == "" {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(mnt, p)); err != nil || string(b) != w {
			fail("Laufwerk %q: %v, %d Bytes", p, err, len(b))
		}
		res, err := http.Get(srv.URL + (&url.URL{Path: "/" + p}).EscapedPath())
		if err != nil {
			fail("WebDAV %q: %v", p, err)
			continue
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(b) != w {
			fail("WebDAV %q: %d, %d Bytes", p, res.StatusCode, len(b))
		}
	}
	for d, names := range dirs {
		sort.Strings(names)
		ents, err := os.ReadDir(filepath.Join(mnt, d))
		var got []string
		for _, e := range ents {
			got = append(got, e.Name())
		}
		sort.Strings(got)
		if err != nil || strings.Join(got, "/") != strings.Join(names, "/") {
			fail("Ordner %q: %v, %d statt %d Namen", d, err, len(got), len(names))
		}
		r, _ := http.NewRequest("PROPFIND", srv.URL+(&url.URL{Path: "/" + d + "/"}).EscapedPath(), nil)
		r.Header.Set("Depth", "1")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var ms struct {
			Href []string `xml:"response>href"`
		}
		err = xml.NewDecoder(res.Body).Decode(&ms)
		res.Body.Close()
		got = nil
		for _, h := range ms.Href {
			u, e := url.Parse(h)
			if e != nil {
				fail("Verweis %q: %v", h, e)
			} else if !strings.HasSuffix(u.Path, "/") {
				got = append(got, path.Base(u.Path))
			}
		}
		sort.Strings(got)
		if err != nil || strings.Join(got, "/") != strings.Join(names, "/") {
			fail("WebDAV-Liste %q: %v, %d statt %d Namen", d, err, len(got), len(names))
		}
	}
	if bad > 10 {
		t.Errorf("insgesamt %d Fehler", bad)
	}
}

func mitLayer(t *testing.T, be Backend, d string, f func(m *Manager, mnt string)) {
	t.Helper()
	mnt := filepath.Join(d, "mnt")
	os.MkdirAll(mnt, 0o755)
	cfg := testConfig("", filepath.Join(d, "cache"), mnt)
	cfg.Workers = 8
	m, err := NewManager(cfg, be)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Mount(m, mnt)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	defer srv.Unmount()
	f(m, mnt)
}

func fuellen(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.Sync(true); err != nil {
		t.Fatal(err)
	}
	m.fillBase()
	for end := time.Now().Add(35 * time.Second); m.q.size() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("noch %d Aufträge", m.q.size())
		}
	}
}

func TestNamenAlleZeichen(t *testing.T) {
	be, want, dirs := &memBackend{}, map[string]string{}, map[string]bool{}
	add := func(p string) {
		if want[p] == "" {
			want[p] = p
			for d := path.Dir(p); !dirs[d] && d != "."; d = path.Dir(d) {
				dirs[d] = true
				be.files = append(be.files, FileInfo{Path: d, Dir: true})
			}
			be.files = append(be.files, FileInfo{Path: p, Size: int64(len(p)), MTime: int64(len(want))})
		}
	}
	names := seltsameNamen(250)
	for i, n := range names {
		add("Anime/" + n)
		if i < 40 { // auch als Ordner, und tief verschachtelt
			add("Ordner " + string(rune('a'+i%26)) + "/" + n + "/" + n)
		}
	}
	tief := "tief"
	for len(tief) < 3500 {
		tief += "/" + strings.Repeat("深", 80)
	}
	add(tief + "/Folge 1.mkv")
	d := t.TempDir()
	mitLayer(t, be, d, func(m *Manager, mnt string) { fuellen(t, m); pruefeNamen(t, mnt, want) })
	// Neustart ohne Quelle: Namen müssen das Speichern überstehen
	off := &SimBackend{Root: filepath.Join(d, "leer")}
	mitLayer(t, off, d, func(m *Manager, mnt string) { pruefeNamen(t, mnt, want) })
	if off.Wakes != 0 {
		t.Error("Neustart hat geweckt")
	}
}

func TestNamenPerSMB(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "store")
	os.MkdirAll(filepath.Join(src, "Anime"), 0o755)
	want, kurz, gesperrt := map[string]string{}, map[string]bool{}, 0
	for _, n := range seltsameNamen(250) {
		p := "Anime/" + n
		if err := os.WriteFile(filepath.Join(src, p), []byte(p), 0o644); err != nil {
			t.Fatalf("%q: %v", n, err)
		}
		// Was SMB nicht erlaubt, zeigt der Server unter einem Kurznamen.
		if strings.ContainsAny(n, "\\:*?\"<>|") || strings.ContainsFunc(n, func(r rune) bool { return r < 32 }) || strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") {
			kurz[p] = true
			if strings.ContainsAny(n, "?*<>\"") {
				gesperrt++
			}
		} else {
			want[p] = p
		}
	}
	port := 20000 + os.Getpid()%20000
	defer samba(t, src, port)()
	b, err := NewSMBBackend(&SMBConfig{Host: "127.0.0.1", Port: port, Share: "video", Credentials: d + "/cred"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Disconnect()
	mitLayer(t, b, d, func(m *Manager, mnt string) {
		fuellen(t, m)
		ents, _ := os.ReadDir(filepath.Join(mnt, "Anime"))
		for _, e := range ents { // Kurznamen: anderer Name, richtiger Inhalt
			p := "Anime/" + e.Name()
			if want[p] == "" {
				c, err := os.ReadFile(filepath.Join(mnt, p))
				if err != nil { // Samba listet Namen mit ? * < > ", öffnet sie aber nicht
					gesperrt--
					want[p] = ""
					continue
				}
				if !kurz[string(c)] {
					t.Errorf("%q: falscher Inhalt %q", p, c)
				}
				if strings.ContainsAny(string(c), "?*<>\"") {
					gesperrt--
				}
				delete(kurz, string(c))
				want[p] = string(c)
			}
		}
		if gesperrt != 0 {
			t.Errorf("Namen mit Platzhaltern: %d nicht aufgelistet oder unerwartet unlesbar", gesperrt)
		}
		for p := range kurz {
			if !strings.ContainsAny(p, "?*<>\"") {
				t.Errorf("fehlt ganz: %q", p)
			}
		}
		t.Logf("%d Dateien", len(want))
		pruefeNamen(t, mnt, want)
	})
}
