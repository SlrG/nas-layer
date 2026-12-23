package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Eine echte MKV-Datei mit teurem Anfang: Der Vorlauf muss aus dem
// Inhaltsverzeichnis kommen, der Durchschnitt wäre viel zu klein.
func TestVorlaufAusCues(t *testing.T) {
	d := t.TempDir()
	run := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Skipf("%s: %v %s", args[0], err, out)
		}
		return string(out)
	}
	ff := []string{"ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i"}
	enc := []string{"-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-pix_fmt", "yuv420p"}
	run(append(append(append([]string{}, ff...), "testsrc2=s=320x180:r=24:d=20,noise=alls=60:allf=t"), append(enc, d+"/a.mkv")...)...)
	run(append(append(append([]string{}, ff...), "color=s=320x180:r=24:d=100"), append(enc, d+"/b.mkv")...)...)
	os.WriteFile(d+"/l.txt", []byte("file a.mkv\nfile b.mkv\n"), 0o600)
	p := filepath.Join(d, "c.mkv")
	run("ffmpeg", "-y", "-v", "error", "-f", "concat", "-i", d+"/l.txt", "-c", "copy", p)
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	const at = 15.0
	need := int64(0) // letztes Paket vor Sekunde 15, von ffprobe
	for _, l := range strings.Fields(run("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "packet=pts_time,pos", "-of", "csv=p=0", p)) {
		c := strings.Split(l, ",")
		if s, err := strconv.ParseFloat(c[0], 64); err == nil && s < at {
			o, _ := strconv.ParseInt(c[1], 10, 64)
			need = max(need, o)
		}
	}
	got := mkvOffsetAt(f, st.Size(), time.Duration(at*1e9))
	if got < need || got > need+need/5 {
		t.Errorf("Vorlauf %d, gebraucht %d", got, need)
	}
	if avg := st.Size() * 15 / 120; avg*2 > need {
		t.Fatalf("Testfilm taugt nichts: Schnitt %d, gebraucht %d", avg, need)
	}
	if o := mkvOffsetAt(f, st.Size(), time.Hour); o != 0 {
		t.Errorf("hinter dem Ende: %d", o)
	}
	b, _ := os.ReadFile(p)
	for n := 0; n < len(b); n += len(b)/200 + 1 { // abgeschnitten: nur kein Absturz
		mkvOffsetAt(strings.NewReader(string(b[:n])), int64(n), time.Duration(at*1e9))
	}
}

// Für Dateien von Hand: NAS_MKV=/pfad go test -run TestEineDatei -v
func TestEineDatei(t *testing.T) {
	p := os.Getenv("NAS_MKV")
	if p == "" {
		t.Skip()
	}
	f, _ := os.Open(p)
	st, _ := f.Stat()
	for _, s := range []int{60, 120, 180} {
		t.Logf("%d s: %.1f MB", s, float64(mkvOffsetAt(f, st.Size(), time.Duration(s)*time.Second))/1e6)
	}
}
