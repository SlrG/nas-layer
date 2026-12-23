package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// samba startet einen echten SMB-Server nur für diesen Test, auf 127.0.0.1.
func samba(t *testing.T, src string, port int) (stop func()) {
	t.Helper()
	bin := "/usr/sbin/smbd"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("samba fehlt")
	}
	d := filepath.Dir(src)
	u, _ := user.Current()
	conf := filepath.Join(d, "smb.conf")
	var b strings.Builder
	fmt.Fprintf(&b, "[global]\nsmb ports = %d\nbind interfaces only = yes\ninterfaces = 127.0.0.1\nserver role = standalone\nload printers = no\ndisable spoolss = yes\npassdb backend = smbpasswd:%s/pw\n", port, d)
	for _, k := range []string{"pid directory", "lock directory", "state directory", "cache directory", "private dir", "ncalrpc dir"} {
		p := filepath.Join(d, "s", strings.ReplaceAll(k, " ", ""))
		os.MkdirAll(p, 0o755)
		fmt.Fprintf(&b, "%s = %s\n", k, p)
	}
	fmt.Fprintf(&b, "log file = %s/log\n[video]\npath = %s\nread only = yes\nvalid users = %s\n", d, src, u.Username)
	if up := filepath.Join(d, "ziel"); isDir(up) { // nur für den Ausgang beschreibbar
		fmt.Fprintf(&b, "[ziel]\npath = %s\nread only = no\nvalid users = %s\n", up, u.Username)
	}
	os.WriteFile(conf, []byte(b.String()), 0o600)
	c := exec.Command("pdbedit", "-s", conf, "-a", "-u", u.Username, "-t")
	c.Stdin = strings.NewReader("geheim\ngeheim\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("pdbedit: %v %s", err, out)
	}
	os.WriteFile(filepath.Join(d, "cred"), []byte("username="+u.Username+"\npassword=geheim\n"), 0o600)
	srv := exec.Command(bin, "-F", "--no-process-group", "-s", conf)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		if i > 100 {
			l, _ := os.ReadFile(d + "/log")
			t.Fatalf("smbd startet nicht: %s", l)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() { // samt Kindprozessen, wie ein ausgeschaltetes NAS
		exec.Command("pkill", "-KILL", "-f", conf).Run()
		srv.Wait()
	}
}

func isDir(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

func TestSMBEchterServer(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "store")
	const size = 5*int(MB) + 777
	for i := range 40 {
		write(t, filepath.Join(src, "Anime", fmt.Sprintf("Serie %d։ Ä", i%4), fmt.Sprintf("Folge %d.mkv", i)), size/10, int64(i))
	}
	write(t, filepath.Join(src, "Filme/groß.mkv"), size, 99)
	write(t, filepath.Join(src, "Filme/@eaDir/x.jpg"), 10, 98)
	before := snapshot(t, src)
	port := 20000 + os.Getpid()%20000
	stop := samba(t, src, port)
	defer func() { stop() }()
	b, err := NewSMBBackend(&SMBConfig{Host: "127.0.0.1", Port: port, Share: "video", Credentials: d + "/cred"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Disconnect()
	ctx := context.Background()
	if !b.Online(ctx) {
		t.Fatal("nicht erreichbar")
	}
	ls, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]FileInfo{}
	for _, fi := range ls {
		if !fi.Dir {
			files[fi.Path] = fi
		}
		if strings.Contains(fi.Path, "@eaDir") {
			t.Error("Synology-Verwaltungsordner in der Liste")
		}
	}
	if len(files) != 41 {
		t.Fatalf("%d Dateien statt 41", len(files))
	}
	fi := files["Filme/groß.mkv"]
	want, _ := os.ReadFile(filepath.Join(src, fi.Path))
	read := func() error { // viele Lesezugriffe auf dieselbe offene Datei
		for off := 0; off < size; off += int(MB) {
			p := make([]byte, min(int(MB), size-off))
			if err := b.ReadAt(ctx, fi, p, int64(off)); err != nil {
				return fmt.Errorf("@%d: %w", off, err)
			}
			if !bytes.Equal(p, want[off:off+len(p)]) {
				return fmt.Errorf("@%d: falsche Daten", off)
			}
		}
		return nil
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	wrong := fi
	wrong.MTime++
	if err := b.ReadAt(ctx, wrong, make([]byte, 10), 0); !errors.Is(err, ErrChanged) {
		t.Errorf("geänderte Datei: %v", err)
	}
	wrong.Path = "Filme/fehlt.mkv"
	if err := b.ReadAt(ctx, wrong, make([]byte, 10), 0); !errors.Is(err, ErrChanged) {
		t.Errorf("fehlende Datei: %v", err)
	}

	stop() // NAS geht aus
	t0 := time.Now()
	if err := read(); !errors.Is(err, ErrOffline) {
		t.Errorf("ausgeschaltet: %v", err)
	}
	if _, err := b.List(ctx); !errors.Is(err, ErrOffline) {
		t.Errorf("Liste ausgeschaltet: %v", err)
	}
	if b.Online(ctx) || time.Since(t0) > 10*time.Second {
		t.Errorf("Ausfall schlecht erkannt nach %v", time.Since(t0))
	}
	stop = samba(t, src, port) // und wieder an
	if !b.Online(ctx) {
		t.Fatal("nach dem Einschalten nicht erreichbar")
	}
	if err := read(); err != nil {
		t.Error(err)
	}
	after := snapshot(t, src)
	for p, h := range before {
		if after[p] != h {
			t.Errorf("QUELLE VERÄNDERT: %s", p)
		}
	}
}

// Die ganze Kette: Laufwerk des Layers per Samba freigegeben, wie später auf NAS_AON_Cache.
func TestFreigabePerSamba(t *testing.T) {
	e := newEnv(t, nil, series(t, 2))
	e.prime()
	port := 20000 + (os.Getpid()+7)%20000
	stop := samba(t, e.mnt, port)
	defer stop()
	b, err := NewSMBBackend(&SMBConfig{Host: "127.0.0.1", Port: port, Share: "video", Credentials: filepath.Dir(e.mnt) + "/cred"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Disconnect()
	ctx := context.Background()
	ls, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, fi := range ls {
		if fi.Dir {
			continue
		}
		n++
		p := make([]byte, 100000)
		off := fi.Size/2 - 5 // Mitte: NAS_MOff_Store muss erst geweckt werden
		if err := b.ReadAt(ctx, fi, p, off); err != nil {
			t.Errorf("%s: %v", fi.Path, err)
			continue
		}
		want, _ := os.ReadFile(filepath.Join(e.src, fi.Path))
		if !bytes.Equal(p, want[off:off+100000]) {
			t.Errorf("%s: falsche Daten", fi.Path)
		}
	}
	if n != 4 {
		t.Errorf("%d Dateien statt 4", n)
	}
	if out, _ := exec.Command("smbclient", "//127.0.0.1/video", "-p", fmt.Sprint(port), "-A", filepath.Dir(e.mnt)+"/cred", "-c", `del Filme\*; rmdir Anime; mkdir neu`).CombinedOutput(); !strings.Contains(string(out), "NT_STATUS") {
		t.Errorf("Schreiben über Samba: %s", out)
	}
}

func TestAuswahl(t *testing.T) {
	b := &SMBBackend{Include: []string{"SerienAlt", "AnimeAlt/Usagi [720p]"}}
	for p, want := range map[string]bool{
		"SerienAlt": true, "SerienAlt/X/1.mkv": true, "SerienAlt2": false, "Serien": false,
		"AnimeAlt": true, "AnimeAlt/Usagi [720p]": true, "AnimeAlt/Usagi [720p]/1.mkv": true,
		"AnimeAlt/Usagi": false, "AnimeAlt/Andere": false, "AnimeAlt/lose.mkv": false,
	} {
		if b.included(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
	if !(&SMBBackend{}).included("alles") {
		t.Error("ohne Auswahl fehlt etwas")
	}
}

// Viele Dateien gleichzeitig: Die Bibliothek darf dabei keine Fehler liefern
// (File.Stat fordert mehr an, als bei knappen Credits erlaubt ist).
func TestSMBVieleGleichzeitig(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "store")
	for i := range 300 {
		write(t, filepath.Join(src, fmt.Sprintf("Ordner %d/%d.mkv", i, i)), 200000, int64(i))
	}
	port := 20000 + (os.Getpid()+13)%20000
	defer samba(t, src, port)()
	b, err := NewSMBBackend(&SMBConfig{Host: "127.0.0.1", Port: port, Share: "video", Credentials: d + "/cred"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Disconnect()
	ls, err := b.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ch, errs := make(chan FileInfo), make(chan error, 1000)
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fi := range ch {
				if err := b.ReadAt(context.Background(), fi, make([]byte, 150000), 1000); err != nil {
					errs <- err
				}
			}
		}()
	}
	n := 0
	for _, fi := range ls {
		if !fi.Dir {
			n++
			ch <- fi
		}
	}
	if n != 300 {
		t.Errorf("%d Dateien aufgelistet statt 300", n)
	}
	close(ch)
	wg.Wait()
	if n := len(errs); n > 0 {
		t.Errorf("%d von %d Zugriffen gescheitert, z. B. %v", n, len(ls), <-errs)
	}
}
