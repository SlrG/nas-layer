package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMessen(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "store")
	series(t, 5)(src)
	write(t, filepath.Join(src, "Anime/Serie/bild.jpg"), 1000, 9)
	write(t, filepath.Join(src, "Anime/Serie/Zeile\nneu\tTab.jpg"), 500, 10)
	before := snapshot(t, src)
	be := &SimBackend{Root: src}
	be.SetOnline(true)
	cfg := testConfig(src, d, d)
	out := filepath.Join(d, "bedarf.tsv")
	lines := func() []string {
		b, _ := os.ReadFile(out)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	for range 2 { // der zweite Lauf darf nichts doppelt eintragen
		if err := Measure(context.Background(), &cfg, be, out, 3); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, l := range lines() {
			if strings.HasSuffix(l, "\tAnime/Serie/bild.jpg") {
				if c := strings.Split(l, "\t"); c[0] != "1000" || c[3] != "1000" {
					t.Errorf("Bild zählt nicht ganz: %q", l)
				}
				n++
			}
		}
		if n != 1 {
			t.Fatalf("Bild %d-mal erfasst: %q", n, lines())
		}
		if v := countVideos(before); v < 5 || len(lines()) != v+3 {
			t.Fatalf("%d Zeilen, %d Videos und 3 Bilder erwartet", len(lines()), v)
		}
	}
	os.Remove(out)
	be.SetOnline(false)
	if err := Measure(context.Background(), &cfg, be, out, 3); err == nil {
		t.Error("ausgeschaltet, aber kein Fehler")
	}
}

func countVideos(m map[string]string) (n int) {
	for p := range m {
		if isVideo(p) {
			n++
		}
	}
	return
}
