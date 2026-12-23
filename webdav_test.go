package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebDAV(t *testing.T) {
	e := newEnv(t, nil, series(t, 2))
	e.prime()
	os.WriteFile(filepath.Join(filepath.Dir(e.mnt), "geheim.txt"), []byte("draußen"), 0o600)
	srv := httptest.NewServer(DAVHandler(e.mnt, "kodi", "pw"))
	defer srv.Close()
	do := func(m, p, user string, h map[string]string) (int, []byte) {
		t.Helper()
		r, _ := http.NewRequest(m, srv.URL+p, nil)
		if user != "" {
			r.SetBasicAuth(user, "pw")
		}
		for k, v := range h {
			r.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(m, p, err)
		}
		return res.StatusCode, b
	}
	const rel = "Anime/Serie/Folge 1.mkv"
	p := "/" + (&url.URL{Path: rel}).EscapedPath()
	for _, u := range []string{"", "falsch"} {
		if c, _ := do("GET", p, u, nil); c != 401 {
			t.Errorf("Nutzer %q: %d", u, c)
		}
	}
	// Auflisten weckt nicht.
	c, b := do("PROPFIND", "/Anime/Serie/", "kodi", map[string]string{"Depth": "1"})
	if c != 207 || strings.Count(string(b), "video/x-matroska") != 2 {
		t.Errorf("PROPFIND: %d %s", c, b)
	}
	if n := e.wakes(); n != 0 {
		t.Errorf("Auflisten hat %d mal geweckt", n)
	}
	if c, _ := do("PROPFIND", "/", "kodi", nil); c != 403 {
		t.Errorf("ganzer Baum: %d", c)
	}
	// Mitte der Datei: NAS_MOff_Store wird geweckt, die Antwort wartet darauf.
	want, _ := os.ReadFile(filepath.Join(e.src, rel))
	off := len(want) / 2
	c, b = do("GET", p, "kodi", map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+99999)})
	if c != 206 || !bytes.Equal(b, want[off:off+100000]) {
		t.Errorf("Teilstück: %d, %d Bytes", c, len(b))
	}
	if e.wakes() == 0 {
		t.Error("nicht geweckt")
	}
	if c, b = do("GET", p, "kodi", nil); c != 200 || !bytes.Equal(b, want) {
		t.Errorf("ganze Datei: %d, %d Bytes", c, len(b))
	}
	for _, m := range []string{"PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK", "POST", "PATCH"} {
		if c, _ := do(m, p, "kodi", map[string]string{"Destination": srv.URL + "/neu.mkv"}); c != 405 {
			t.Errorf("%s: %d statt 405", m, c)
		}
	}
	if c, b := do("GET", "/%2e%2e/geheim.txt", "kodi", nil); c == 200 {
		t.Errorf("Ausbruch aus dem Ordner: %s", b)
	}
}
