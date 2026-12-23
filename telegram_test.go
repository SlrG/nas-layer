package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// falschesTelegram gibt jede Antwort wie das echte nur einmal heraus.
type falschesTelegram struct {
	mu        sync.Mutex
	gesendet  []map[string]any
	geandert  []string
	bestatigt []string
	updates   []string
	abfragen  int
	konflikt  bool
}

func (f *falschesTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var a map[string]any
	json.NewDecoder(r.Body).Decode(&a)
	res := "true"
	switch r.URL.Path {
	case "/bot12:geheim/sendMessage":
		f.gesendet = append(f.gesendet, a)
		res = fmt.Sprintf(`{"message_id":%d}`, len(f.gesendet))
	case "/bot12:geheim/editMessageText":
		f.geandert = append(f.geandert, a["text"].(string))
	case "/bot12:geheim/answerCallbackQuery":
		f.bestatigt = append(f.bestatigt, a["text"].(string))
	case "/bot12:geheim/getUpdates":
		f.abfragen++
		if f.konflikt {
			w.WriteHeader(409)
			fmt.Fprint(w, `{"ok":false,"error_code":409,"description":"Conflict"}`)
			return
		}
		res = "[" + strings.Join(f.updates, ",") + "]"
		f.updates = nil
		time.Sleep(5 * time.Millisecond)
	default:
		w.WriteHeader(404)
		res = "false"
	}
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, res)
}

func (f *falschesTelegram) druckt(nr int, chat int64, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"c","data":%q,"message":{"chat":{"id":%d}}}}`, nr, data, chat))
}

func (f *falschesTelegram) bis(t *testing.T, was string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		x := ok()
		f.mu.Unlock()
		if x {
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Fatalf("%s: gesendet %v, geändert %q, bestätigt %q", was, f.gesendet, f.geandert, f.bestatigt)
}

func TestTelegram(t *testing.T) {
	var prot bytes.Buffer
	log.SetOutput(&prot)
	defer log.SetOutput(os.Stderr)
	e, s := importEnv(t)
	f := &falschesTelegram{}
	h := httptest.NewServer(f)
	defer h.Close()
	e.legt(e.d, "token", "12:geheim\n")
	os.Chmod(e.d+"/token", 0o600)
	e.tg = &TelegramConfig{TokenFile: e.d + "/token", ChatID: -100, APIURL: h.URL}
	start := func() {
		t.Helper()
		e.zu()
		e.start()
		if err := e.m.StartTelegram(20 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	start()

	// Fehler: eine Meldung ohne Knöpfe, und sie wiederholt sich nicht.
	in := e.imp.From
	e.legt(in, "S/1.mkv", "eins")
	e.legt(in, "S/bild.jpg", "bild")
	s.antw = 401
	now := time.Now()
	e.m.imp.step(now)
	e.a.scan(now)
	f.bis(t, "Fehlermeldung", func() bool { return len(f.gesendet) == 1 })
	if a := f.gesendet[0]; a["chat_id"] != -100.0 || !strings.Contains(a["text"].(string), "API-Schlüssel") || a["reply_markup"] != nil {
		t.Errorf("%v", a)
	}
	if f.abfragen != 0 {
		t.Error("Antworten abgeholt, obwohl nichts gefragt ist")
	}

	// Frage mit Knöpfen, auch über einen Neustart nur einmal.
	s.antw = 200
	now = now.Add(time.Hour)
	e.m.imp.step(now)
	s.plan = map[string]string{"S/1.mkv": "Anime/T/1.mkv"}
	s.sortiert()
	e.umzug(0)
	e.m.imp.step(now)
	f.bis(t, "Frage", func() bool { return len(f.gesendet) == 2 })
	start()
	time.Sleep(100 * time.Millisecond)
	e.m.imp.step(now)
	e.a.scan(time.Now())
	time.Sleep(150 * time.Millisecond)
	f.mu.Lock()
	n := len(f.gesendet)
	b, _ := json.Marshal(f.gesendet[1])
	f.mu.Unlock()
	if n != 2 || !strings.Contains(string(b), "bild.jpg") {
		t.Errorf("%d Nachrichten, %s", n, b)
	}
	var q struct {
		M tgMarkup `json:"reply_markup"`
	}
	json.Unmarshal(b, &q)
	if len(q.M.Rows) != 1 || len(q.M.Rows[0]) != 2 {
		t.Fatalf("%s", b)
	}
	del := q.M.Rows[0][0].Data
	if len(del) > 64 {
		t.Errorf("Telegram erlaubt nur 64 Bytes: %q", del)
	}

	// Fremder Chat, fremde Knöpfe und Unsinn ändern nichts.
	f.druckt(5, 666, del)
	f.druckt(6, -100, "homeassistant:licht")
	f.druckt(7, -100, tgPrefix+"delete:gibtsnicht")
	f.bis(t, "Unsinn", func() bool { return len(f.bestatigt) == 1 })
	e.m.imp.step(now)
	e.ist(in, "S/bild.jpg", "bild")

	f.druckt(8, -100, del)
	f.bis(t, "Löschen", func() bool { return len(f.bestatigt) == 2 && len(f.geandert) == 1 })
	if !strings.Contains(f.geandert[0], "Wird gelöscht") {
		t.Errorf("%q", f.geandert)
	}
	e.m.imp.step(now)
	e.ist(in, "S", "")
	e.ist(e.imp.Backup, "S.json", "")

	// Hängende Übertragung: einmal melden, auch wenn der Neustart sie vergisst.
	e.legt(e.rw, "Anime/T/fremd.mkv", "nie gesichert")
	time.Sleep(100 * time.Millisecond)
	e.lauf()
	f.bis(t, "Übertragung", func() bool { return len(f.gesendet) == 3 })
	start()
	e.m.imp.step(now)
	e.a.scan(time.Now())
	time.Sleep(150 * time.Millisecond)
	e.lauf()
	time.Sleep(150 * time.Millisecond)
	f.mu.Lock()
	if len(f.gesendet) != 3 || !strings.Contains(f.gesendet[2]["text"].(string), "fremd.mkv") {
		t.Errorf("%v", f.gesendet)
	}
	f.mu.Unlock()

	// Ein anderes Programm holt die Antworten ab: im Status sichtbar.
	f.mu.Lock()
	f.konflikt = true
	f.mu.Unlock()
	e.m.tg.mu.Lock()
	e.m.tg.state.Sent["x"] = &sentNote{ID: "x", Rests: []string{"x"}, Msg: 1}
	e.m.tg.mu.Unlock()
	e.m.tg.wake <- struct{}{}
	f.bis(t, "Konflikt", func() bool { return strings.Contains(e.m.Status().Telegram, "anderes Programm") })

	h.Close() // Fehlertexte dürfen den Schlüssel nicht verraten
	if err := e.m.tg.call("getMe", nil, nil); err == nil || strings.Contains(err.Error(), "geheim") {
		t.Error(err)
	}
	e.zu()
	e.zu = func() {}
	if strings.Contains(prot.String(), "12:geheim") {
		t.Error("Schlüssel im Protokoll")
	}
}

// Ein liegengebliebener Tipp auf eine frühere Frage gilt nicht für eine neue,
// auch wenn Serie und Dateinamen gleich sind.
func TestTelegramAlterKnopf(t *testing.T) {
	e, s := importEnv(t)
	f := &falschesTelegram{}
	h := httptest.NewServer(f)
	defer h.Close()
	e.legt(e.d, "token", "12:geheim\n")
	os.Chmod(e.d+"/token", 0o600)
	e.tg = &TelegramConfig{TokenFile: e.d + "/token", ChatID: -100, APIURL: h.URL}
	e.zu()
	e.start()
	if err := e.m.StartTelegram(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	in, now := e.imp.From, time.Now()
	frage := func(nr int) string {
		t.Helper()
		film := fmt.Sprintf("%d.mkv", nr)
		e.legt(in, "S/"+film, "folge "+film)
		e.legt(in, "S/bild.jpg", "bild")
		e.m.imp.step(now)
		s.plan = map[string]string{"S/" + film: "Anime/T/" + film}
		s.sortiert()
		e.umzug(0)
		e.m.imp.step(now)
		e.a.scan(now)
		f.bis(t, "Frage", func() bool { return len(f.gesendet) == nr })
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := json.Marshal(f.gesendet[nr-1])
		var q struct {
			M tgMarkup `json:"reply_markup"`
		}
		json.Unmarshal(b, &q)
		if len(q.M.Rows) != 1 {
			t.Fatalf("%s", b)
		}
		return q.M.Rows[0][0].Data
	}
	alt := frage(1)
	f.druckt(1, -100, alt)
	f.bis(t, "Löschen", func() bool { return len(f.geandert) == 1 && len(f.bestatigt) == 1 })
	e.m.imp.step(now)
	e.ist(in, "S", "")
	time.Sleep(100 * time.Millisecond) // die alte Frage ist abgeschlossen

	f.druckt(2, -100, alt) // zweiter Tipp, noch nicht abgeholt
	neu := frage(2)
	f.bis(t, "alter Tipp", func() bool { return len(f.bestatigt) == 2 })
	e.m.imp.step(now)
	e.ist(in, "S/bild.jpg", "bild")

	f.druckt(3, -100, neu)
	f.bis(t, "neuer Tipp", func() bool { return len(f.geandert) == 2 })
	e.m.imp.step(now)
	e.ist(in, "S", "")
}

func TestTelegramRuhezeit(t *testing.T) {
	um := func(h, m int) time.Time { return time.Date(2026, 12, 23, h, m, 0, 0, time.Local) }
	for _, x := range []struct {
		s    string
		h, m int
		want bool
	}{
		{"22:00-08:00", 21, 59, false}, {"22:00-08:00", 22, 0, true}, {"22:00-08:00", 3, 0, true},
		{"22:00-08:00", 7, 59, true}, {"22:00-08:00", 8, 0, false}, {"12:00-13:30", 13, 0, true},
		{"12:00-13:30", 13, 30, false}, {"", 3, 0, false},
	} {
		if got, err := quietAt(x.s, um(x.h, x.m)); err != nil || got != x.want {
			t.Errorf("%q um %d:%02d: %v %v", x.s, x.h, x.m, got, err)
		}
	}
	for _, s := range []string{"22-8", "22:00", "22:00-25:00"} {
		if _, err := quietAt(s, um(1, 0)); err == nil {
			t.Errorf("%q angenommen", s)
		}
	}

	e, _ := importEnv(t)
	f := &falschesTelegram{}
	h := httptest.NewServer(f)
	defer h.Close()
	e.legt(e.d, "token", "12:geheim\n")
	os.Chmod(e.d+"/token", 0o600)
	e.legt(e.imp.Backup, "Halb.tmp/x.mkv", "halb") // Anlass für eine Meldung
	e.tg = &TelegramConfig{TokenFile: e.d + "/token", ChatID: -100, APIURL: h.URL}
	e.zu()
	e.start()
	e.m.imp.step(time.Now())
	e.a.scan(time.Now())
	n := time.Now()
	e.tg.Quiet = n.Add(-time.Hour).Format("15:04") + "-" + n.Add(time.Hour).Format("15:04")
	if err := e.m.StartTelegram(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	k := len(f.gesendet)
	f.mu.Unlock()
	if k != 0 {
		t.Errorf("%d Meldungen in der Ruhezeit", k)
	}
	e.zu()
	e.tg.Quiet = n.Add(time.Hour).Format("15:04") + "-" + n.Add(2*time.Hour).Format("15:04")
	e.start()
	e.m.imp.step(time.Now())
	e.a.scan(time.Now())
	if err := e.m.StartTelegram(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.bis(t, "nach der Ruhezeit", func() bool { return len(f.gesendet) == 1 })
}
