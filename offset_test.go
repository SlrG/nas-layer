package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Echte Dateien von ffmpeg mit teurem Anfang, verglichen mit ffprobe.
func TestVorlaufGenauAVI(t *testing.T) {
	vorlaufGenau(t, "a.avi", "-c:a", "ac3", "-c:v", "mpeg4", "-q:v", "4")
}
func TestVorlaufGenauMP4(t *testing.T) { vorlaufGenau(t, "b.mp4", x264...) }
func TestVorlaufGenauMP4Vorn(t *testing.T) {
	vorlaufGenau(t, "c.mp4", append([]string{"-movflags", "+faststart"}, x264...)...)
}
func TestVorlaufGenauMKV(t *testing.T) { vorlaufGenau(t, "d.mkv", x264...) }

var x264 = []string{"-c:a", "aac", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p"}

func vorlaufGenau(t *testing.T, name string, enc ...string) {
	run := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Skipf("%s: %v %s", args[0], err, out)
		}
		return string(out)
	}
	p := filepath.Join(t.TempDir(), name)
	args := []string{"ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=24:d=60,noise=alls=60:allf=t:enable='lt(t,20)'",
		"-f", "lavfi", "-i", "sine=d=60", "-g", "24"}
	run(append(append(args, enc...), p)...)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	size, f := int64(len(b)), bytes.NewReader(b)
	probe := run("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "packet=dts_time,pos", "-of", "csv=p=0", p)
	for _, at := range []float64{5, 15, 40} {
		need := int64(0)
		for _, l := range strings.Fields(probe) {
			c := strings.Split(l, ",")
			if s, err := strconv.ParseFloat(c[0], 64); err == nil && s < at-0.1 {
				o, _ := strconv.ParseInt(c[1], 10, 64)
				need = max(need, o)
			}
		}
		if need == 0 {
			t.Fatal("ffprobe liefert keine Positionen")
		}
		dt := time.Duration(at * 1e9)
		got := headOffset(f, size, time.Minute, dt)
		if strings.HasSuffix(name, ".mkv") {
			got = mkvClusterAt(f, size, dt) // so, als gäbe es kein Verzeichnis
		}
		if got < need || got > need+need/3+64<<10 {
			t.Errorf("bei %v s: Vorlauf %d, gebraucht %d von %d", at, got, need, size)
		}
	}
	if got := headOffset(f, size, time.Minute, 3*time.Minute); got != size {
		t.Errorf("kürzer als der Vorlauf: %d statt %d", got, size)
	}
	// Abgeschnitten oder beschädigt: nur kein Absturz und keine Endlosschleife
	try := func(n int64) {
		if o := headOffset(bytes.NewReader(b[:n]), n, 0, 15*time.Second); o < 0 || o > n {
			t.Fatalf("Vorlauf %d bei Größe %d", o, n)
		}
	}
	for n := int64(0); n < size; n += size/60 + 1 {
		try(n)
	}
	for n := 0; n < min(len(b), 3000); n += 7 {
		b[n] ^= 0xFF
		try(size)
		b[n] ^= 0xFF
	}
}
