package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ausgangEnv struct {
	t        *testing.T
	d        string
	from, to string
	stop     func()
	port     int
	a        *Ausgang
}

func neuerAusgang(t *testing.T) *ausgangEnv {
	d := t.TempDir()
	e := &ausgangEnv{t: t, d: d, from: filepath.Join(d, "raus"), to: filepath.Join(d, "ziel/download"), port: 20000 + os.Getpid()%20000}
	for _, p := range []string{e.from, e.to, filepath.Join(d, "store")} {
		os.MkdirAll(p, 0o755)
	}
	e.an()
	t.Cleanup(func() { e.stop() })
	a, err := NewAusgang(OutboxConfig{From: e.from, To: "/download/", SettleSeconds: -1,
		SMB: &SMBConfig{Host: "127.0.0.1", Port: e.port, Share: "ziel", Credentials: d + "/cred"}})
	if err != nil {
		t.Fatal(err)
	}
	e.a = a
	return e
}

func (e *ausgangEnv) an() { e.stop = samba(e.t, filepath.Join(e.d, "store"), e.port) }

func (e *ausgangEnv) lauf() error {
	e.t.Helper()
	r, err := e.a.scan(time.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return e.a.Run(context.Background(), r)
}

func (e *ausgangEnv) legt(root, p, inhalt string) {
	e.t.Helper()
	p = filepath.Join(root, p)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(inhalt), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ausgangEnv) ist(root, p, want string) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if want == "" {
		if !os.IsNotExist(err) {
			e.t.Errorf("%s ist noch da", p)
		}
	} else if err != nil || string(b) != want {
		e.t.Errorf("%s: %v, %d statt %d Bytes oder anderer Inhalt", p, err, len(b), len(want))
	}
}

func TestAusgang(t *testing.T) {
	e := neuerAusgang(t)
	gross := strings.Repeat("0123456789abcdef", 700_000) // 11 MB, mehrere Stücke
	e.legt(e.from, "Serie 😀/Folge 1.mkv", gross)
	e.legt(e.from, "Serie 😀/Extras/leer.nfo", "")
	e.legt(e.from, "Gleich/x.mkv", "gleich")
	e.legt(e.to, "Gleich/x.mkv", "gleich")
	e.legt(e.from, "Teil/x.mkv", gross)
	e.legt(e.to, "Teil/x.mkv", gross[:5_000_001])
	for p, c := range map[string]string{"kurz": "anders!", "lang": "eigenes und länger", "lang2": "x"} {
		e.legt(e.from, "Konflikt/"+p, "eigenes")
		e.legt(e.to, "Konflikt/"+p, c)
	}
	e.legt(e.from, "Ordner", "Datei hier, Ordner dort")
	e.legt(e.to, "Ordner/bleibt", "da")
	e.legt(e.from, "Datei/x", "Ordner hier, Datei dort")
	e.legt(e.to, "Datei", "bleibt")
	e.legt(e.from, `a\b`, "Trenner")
	e.legt(e.from, "wer?.mkv", "Platzhalter")
	e.legt(e.d, "fremd/geheim", "nicht anfassen")
	os.Symlink(filepath.Join(e.d, "fremd"), filepath.Join(e.from, "link"))
	mt := time.Unix(1600000000, 0)
	os.Chtimes(filepath.Join(e.from, "Serie 😀/Folge 1.mkv"), mt, mt)

	if err := e.lauf(); err != nil {
		t.Fatal(err)
	}
	e.ist(e.to, "Serie 😀/Folge 1.mkv", gross)
	if st, err := os.Stat(filepath.Join(e.to, "Serie 😀/Folge 1.mkv")); err != nil || !st.ModTime().Equal(mt) {
		t.Errorf("Änderungszeit: %v %v", st, err)
	}
	if st, err := os.Stat(filepath.Join(e.to, "Serie 😀/Extras/leer.nfo")); err != nil || st.Size() != 0 {
		t.Error("leere Datei fehlt", err)
	}
	e.ist(e.to, "Teil/x.mkv", gross)
	for _, p := range []string{"Serie 😀", "Gleich", "Teil"} {
		e.ist(e.from, p, "")
	}
	// Alles Unklare bleibt auf beiden Seiten, wie es war.
	e.ist(e.to, "Gleich/x.mkv", "gleich")
	e.ist(e.to, "Konflikt/kurz", "anders!")
	e.ist(e.to, "Konflikt/lang", "eigenes und länger")
	e.ist(e.to, "Konflikt/lang2", "x")
	e.ist(e.to, "Ordner/bleibt", "da")
	e.ist(e.to, "Datei", "bleibt")
	for _, p := range []string{"kurz", "lang", "lang2"} {
		e.ist(e.from, "Konflikt/"+p, "eigenes")
	}
	e.ist(e.from, "Ordner", "Datei hier, Ordner dort")
	e.ist(e.from, "Datei/x", "Ordner hier, Datei dort")
	e.ist(e.from, `a\b`, "Trenner")
	e.ist(e.from, "wer?.mkv", "Platzhalter")
	e.ist(e.d, "fremd/geheim", "nicht anfassen")
	if s := e.a.Status(); s.Pending != 8 || len(s.Problems) != 8 {
		t.Errorf("Status: %+v", s)
	}
	// Konflikte werden nicht ständig neu geprüft, das hielte das NAS wach.
	if r, _ := e.a.scan(time.Now()); len(r) != 0 {
		t.Errorf("sofort wieder versucht: %q", r)
	}
	if r, _ := e.a.scan(time.Now().Add(outboxRetry + time.Minute)); len(r) != 5 {
		t.Errorf("später wieder versucht: %q", r)
	}
}

func TestAusgangWartetAufRuhe(t *testing.T) {
	e := neuerAusgang(t)
	e.a.settle = time.Minute
	e.legt(e.from, "x.mkv", "eins")
	now := time.Now()
	for _, x := range []struct {
		nach  time.Duration
		neu   string
		ready int
	}{{0, "", 0}, {30 * time.Second, "", 0}, {61 * time.Second, "wächst noch", 0}, {90 * time.Second, "", 0}, {122 * time.Second, "", 1}} {
		if x.neu != "" {
			e.legt(e.from, "x.mkv", x.neu)
		}
		if r, _ := e.a.scan(now.Add(x.nach)); len(r) != x.ready {
			t.Errorf("nach %v: %q", x.nach, r)
		}
	}
}

func TestAusgangUnterbrochen(t *testing.T) {
	e := neuerAusgang(t)
	gross := strings.Repeat("fedcba9876543210", 12<<20/16*10) // 120 MB
	e.legt(e.from, "S/gross.mkv", gross)
	ziel := filepath.Join(e.to, "S/gross.mkv")
	fertig := make(chan error, 1)
	go func() { fertig <- e.lauf() }()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if st, err := os.Stat(ziel); err == nil && st.Size() > 8<<20 {
			break
		}
	}
	e.stop() // NAS geht mittendrin aus
	if err := <-fertig; err == nil {
		t.Skip("Übertragung war schneller als das Ausschalten")
	}
	e.ist(e.from, "S/gross.mkv", gross)
	if err := e.lauf(); err != ErrOffline {
		t.Errorf("ausgeschaltet: %v", err)
	}
	e.ist(e.from, "S/gross.mkv", gross)
	e.an()
	if err := e.lauf(); err != nil {
		t.Fatal(err)
	}
	e.ist(e.to, "S/gross.mkv", gross)
	e.ist(e.from, "S", "")
}

// Im laufenden Betrieb: weckt nie, überträgt sobald das NAS an ist.
func TestAusgangImBetrieb(t *testing.T) {
	e := neuerAusgang(t)
	sim := &SimBackend{Root: filepath.Join(e.d, "store")}
	cfg := testConfig("", filepath.Join(e.d, "cache"), filepath.Join(e.d, "mnt"))
	cfg.Outbox = []OutboxConfig{{From: e.from, To: "download", SettleSeconds: -1,
		SMB: &SMBConfig{Host: "127.0.0.1", Port: e.port, Share: "ziel", Credentials: e.d + "/cred"}}}
	m, err := NewManager(cfg, sim)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.StartOutbox(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.legt(e.from, "S/1.mkv", "eins")
	time.Sleep(400 * time.Millisecond)
	e.ist(e.from, "S/1.mkv", "eins")
	if sim.Wakes != 0 {
		t.Error("Ausgang hat geweckt")
	}
	sim.SetOnline(true)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && m.Status().Outbox[0].Pending > 0; {
		time.Sleep(20 * time.Millisecond)
	}
	e.ist(e.to, "S/1.mkv", "eins")
	e.ist(e.from, "S", "")
}
