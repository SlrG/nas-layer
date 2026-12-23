package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// TelegramConfig: Meldungen und Fragen an einen Chat. Senden dürfen über
// denselben Bot beliebig viele Programme, Antworten abholen nur eines.
type TelegramConfig struct {
	TokenFile string `json:"token_file"` // Datei, die nur den Bot-Schlüssel enthält
	ChatID    int64  `json:"chat_id"`    // nur aus diesem Chat werden Antworten angenommen
	HideNames bool   `json:"hide_names"` // keine Serien- und Dateinamen an Telegram geben
	Quiet     string `json:"quiet"`      // Ruhezeit, z. B. 22:00-08:00: Neues wird erst danach gemeldet
	APIURL    string `json:"api_url"`    // eigener Bot-API-Server, sonst api.telegram.org
}

// sentNote ist eine verschickte Meldung, solange ihr Anlass besteht.
type sentNote struct {
	ID    string // aus dem Anlass gebildet: derselbe wird nicht doppelt gemeldet
	Key   string // Kennung in den Knöpfen, für jede Frage neu
	Msg   int64
	Text  string
	Name  string   // Serie, um die es geht
	File  string   // oder die Datei, die nicht übertragen wird
	Rests []string // gesetzt: Frage, was damit geschehen soll
	Done  bool     // beantwortet
}

// quietAt: Liegt now (Ortszeit) in der Ruhezeit s, etwa 22:00-08:00?
func quietAt(s string, now time.Time) (bool, error) {
	if s == "" {
		return false, nil
	}
	a, b, ok := strings.Cut(s, "-")
	from, e1 := time.Parse("15:04", strings.TrimSpace(a))
	to, e2 := time.Parse("15:04", strings.TrimSpace(b))
	if !ok || e1 != nil || e2 != nil {
		return false, fmt.Errorf("telegram.quiet: %q bitte wie 22:00-08:00 angeben", s)
	}
	min := func(t time.Time) int { return t.Hour()*60 + t.Minute() }
	f, t, n := min(from), min(to), min(now)
	if f <= t {
		return n >= f && n < t, nil
	}
	return n >= f || n < t, nil
}

type Telegram struct {
	m     *Manager
	c     TelegramConfig
	token string
	http  *http.Client
	pause time.Duration // nach Fehlern
	now   func() time.Time

	mu      sync.Mutex
	state   telegramState
	problem string
	wake    chan struct{}
}

type telegramState struct {
	Offset int64
	Sent   map[string]*sentNote
}

const tgPrefix = "nl:" // daran erkennt nas-layer Antworten auf eigene Fragen

func (m *Manager) StartTelegram(every time.Duration) error {
	if m.cfg.Telegram == nil {
		return nil
	}
	g := &Telegram{m: m, c: *m.cfg.Telegram, http: &http.Client{Timeout: 70 * time.Second}, pause: time.Minute, now: time.Now, wake: make(chan struct{}, 1)}
	b, err := os.ReadFile(g.c.TokenFile)
	if err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	if st, err := os.Stat(g.c.TokenFile); err == nil && st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("telegram: %s ist für andere lesbar, bitte chmod 600", g.c.TokenFile)
	}
	if g.token = strings.TrimSpace(string(b)); g.token == "" || strings.ContainsAny(g.token, " /?#\r\n") {
		return errors.New("telegram: in token_file steht kein gültiger Bot-Schlüssel")
	}
	if g.c.APIURL == "" {
		g.c.APIURL = "https://api.telegram.org"
	}
	if err := m.st.readJSON("telegram.json", &g.state); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("telegram.json: %w", err)
	}
	if g.state.Sent == nil {
		g.state.Sent = map[string]*sentNote{}
	}
	m.tg = g
	m.wg.Add(2)
	go g.notifyLoop(every)
	go g.answerLoop()
	return nil
}

type tgError struct {
	code  int
	text  string
	after time.Duration
}

func (e *tgError) Error() string { return fmt.Sprintf("Telegram: %s (%d)", e.text, e.code) }

func (g *Telegram) call(method string, args, result any) error {
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(g.m.ctx, "POST", strings.TrimRight(g.c.APIURL, "/")+"/bot"+g.token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return errors.New("Telegram: ungültige Adresse") // err enthielte den Schlüssel
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := g.http.Do(r)
	if err != nil { // die Meldung enthält die Adresse und damit den Schlüssel
		return errors.New("Telegram ist nicht erreichbar: " + strings.ReplaceAll(err.Error(), g.token, "***"))
	}
	defer res.Body.Close()
	var a struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&a); err != nil {
		return fmt.Errorf("Telegram: unlesbare Antwort (%d)", res.StatusCode)
	}
	if !a.OK {
		return &tgError{a.ErrorCode, a.Description, time.Duration(a.Parameters.RetryAfter) * time.Second}
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(a.Result, result)
}

func (g *Telegram) sleep(d time.Duration) {
	select {
	case <-g.m.ctx.Done():
	case <-time.After(d):
	}
}

// note merkt sich den Zustand für die Statusseite und protokolliert Wechsel.
func (g *Telegram) note(err error) {
	s := ""
	if err != nil && g.m.ctx.Err() == nil {
		s = err.Error()
		var e *tgError
		if errors.As(err, &e) && e.code == http.StatusConflict {
			s = "Ein anderes Programm holt die Antworten dieses Bots ab. Dort das Empfangen abschalten oder einen eigenen Bot verwenden."
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if s != "" && s != g.problem {
		log.Print(s)
	}
	g.problem = s
}

func (g *Telegram) save() { // Aufrufer hält mu
	if err := g.m.st.writeAtomic("telegram.json", &g.state); err != nil {
		log.Printf("telegram.json: %v", err)
	}
}

func short(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// notes sammelt, was der Nutzer gerade wissen oder entscheiden sollte.
func (g *Telegram) notes() map[string]*sentNote {
	out := map[string]*sentNote{}
	add := func(n *sentNote, what ...string) {
		h := sha256.Sum256([]byte(strings.Join(what, "\x00")))
		n.ID = hex.EncodeToString(h[:12])
		out[n.ID] = n
	}
	s := g.m.Status()
	for _, i := range s.Import {
		name := "„" + short(i.Name, 200) + "“"
		if g.c.HideNames {
			name = "Eine Serie"
		}
		if i.Problem != "" {
			t := name + " braucht deine Hilfe."
			if !g.c.HideNames {
				t += "\n" + short(i.Problem, 1200)
			}
			add(&sentNote{Text: t, Name: i.Name}, "problem", i.Name, i.Problem)
		}
		if len(i.Rests) > 0 {
			t := fmt.Sprintf("%s ist vollständig importiert. Übrig geblieben: %d %s", name, len(i.Rests), map[bool]string{true: "Datei", false: "Dateien"}[len(i.Rests) == 1])
			if len(i.Why) > 0 {
				t = name + " ist fertig, aber nicht alles wurde übernommen."
				if i.Arrived == 0 {
					t = "Von " + name + " wurde nichts übernommen."
				}
				t += "\n" + strings.Join(i.Why, "\n") + "\nEs geht um:"
			}
			if !g.c.HideNames {
				for k, r := range i.Rests {
					if k == 20 {
						t += fmt.Sprintf("\n… und %d weitere", len(i.Rests)-k)
						break
					}
					t += "\n• " + short(r, 80)
				}
			}
			t += "\nWas soll damit geschehen?"
			if len(i.Why) > 0 {
				t += " Löschen entfernt auch die Sicherung."
			}
			add(&sentNote{Text: t, Name: i.Name, Rests: i.Rests}, slices.Concat([]string{"rests", i.Name}, i.Why, i.Rests)...)
		}
	}
	for p, e := range s.RenameProblems {
		t := "Eine Änderung ließ sich auf dem NAS nicht nachholen."
		if !g.c.HideNames {
			t = "„" + short(p, 300) + "“: Die Änderung ließ sich auf dem NAS nicht nachholen.\n" + short(e, 600)
		}
		add(&sentNote{Text: t}, "rename", p, e)
	}
	for _, o := range s.Outbox {
		for p, e := range o.Problems {
			t := "Eine Datei wartet auf die Übertragung und braucht deine Hilfe."
			if !g.c.HideNames {
				t = "„" + short(p, 300) + "“ lässt sich nicht übertragen.\n" + short(e, 600)
			}
			add(&sentNote{Text: t, File: p}, "outbox", p, e)
		}
	}
	return out
}

// ready: Kurz nach dem Start ist noch nicht bekannt, was offen ist.
func (g *Telegram) ready() bool {
	if i := g.m.imp; i != nil {
		i.mu.Lock()
		ok := i.ready
		i.mu.Unlock()
		if !ok {
			return false
		}
	}
	for _, a := range g.m.outbox {
		if ok, _ := a.state(""); !ok {
			return false
		}
	}
	return true
}

func (g *Telegram) waits(p string) bool {
	return p != "" && slices.ContainsFunc(g.m.outbox, func(a *Ausgang) bool { _, w := a.state(p); return w })
}

type tgMarkup struct {
	Rows [][]tgButton `json:"inline_keyboard"`
}
type tgButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func (g *Telegram) notify() error {
	if !g.ready() {
		return nil
	}
	now := g.notes()
	g.mu.Lock()
	var fresh, over []*sentNote
	for id, n := range now {
		if g.state.Sent[id] == nil {
			fresh = append(fresh, n)
		}
	}
	for id, n := range g.state.Sent {
		if now[id] == nil && !g.waits(n.File) {
			over = append(over, n)
		}
	}
	g.mu.Unlock()
	slices.SortFunc(fresh, func(a, b *sentNote) int { return strings.Compare(a.Text, b.Text) })
	for _, n := range over { // Anlass vorbei; kommt er wieder, wird neu gemeldet
		if len(n.Rests) > 0 && !n.Done {
			g.edit(n, "Erledigt.")
		}
		g.mu.Lock()
		delete(g.state.Sent, n.ID)
		g.save()
		g.mu.Unlock()
	}
	if q, _ := quietAt(g.c.Quiet, g.now()); q { // was bis dahin erledigt ist, wird nie gemeldet
		return nil
	}
	for _, n := range fresh {
		args := map[string]any{"chat_id": g.c.ChatID, "text": n.Text}
		if len(n.Rests) > 0 {
			// Zufällig, damit ein alter Tipp nie für eine spätere, gleichlautende Frage gilt.
			n.Key = rand.Text()
			args["reply_markup"] = tgMarkup{[][]tgButton{{{"Löschen", tgPrefix + "delete:" + n.Key}, {"Behalten", tgPrefix + "keep:" + n.Key}}}}
		}
		var msg struct {
			ID int64 `json:"message_id"`
		}
		if err := g.call("sendMessage", args, &msg); err != nil {
			return err
		}
		n.Msg = msg.ID
		g.mu.Lock()
		g.state.Sent[n.ID] = n
		g.save()
		g.mu.Unlock()
		select {
		case g.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// edit hängt das Ergebnis an die Frage und nimmt die Knöpfe weg.
func (g *Telegram) edit(n *sentNote, result string) {
	if err := g.call("editMessageText", map[string]any{"chat_id": g.c.ChatID, "message_id": n.Msg, "text": n.Text + "\n\n" + result}, nil); err != nil {
		log.Printf("Nachricht ändern: %v", err)
	}
}

func (g *Telegram) notifyLoop(every time.Duration) {
	defer g.m.wg.Done()
	for g.m.ctx.Err() == nil {
		err := g.notify()
		if err == nil {
			g.sleep(every)
			continue
		}
		g.note(err)
		wait := g.pause
		var e *tgError
		if errors.As(err, &e) {
			wait = max(wait, e.after)
		}
		g.sleep(wait)
	}
}

func (g *Telegram) open() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, n := range g.state.Sent {
		if len(n.Rests) > 0 && !n.Done {
			return true
		}
	}
	return false
}

type tgUpdate struct {
	ID       int64 `json:"update_id"`
	Callback *struct {
		ID      string `json:"id"`
		Data    string `json:"data"`
		Message *struct {
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

// answerLoop fragt nur nach Antworten, solange eine Frage offen ist. Sonst
// bleibt der Bot frei für andere.
func (g *Telegram) answerLoop() {
	defer g.m.wg.Done()
	for g.m.ctx.Err() == nil {
		if !g.open() {
			select {
			case <-g.m.ctx.Done():
			case <-g.wake:
			}
			continue
		}
		g.mu.Lock()
		off := g.state.Offset
		g.mu.Unlock()
		// allowed_updates bleibt weg: Telegram merkt sich das für den ganzen Bot.
		var us []tgUpdate
		err := g.call("getUpdates", map[string]any{"offset": off, "timeout": 50}, &us)
		g.note(err)
		if err != nil {
			g.sleep(g.pause)
			continue
		}
		for _, u := range us {
			g.answer(u)
			g.mu.Lock()
			g.state.Offset = max(g.state.Offset, u.ID+1)
			g.save()
			g.mu.Unlock()
		}
	}
}

func (g *Telegram) answer(u tgUpdate) {
	c := u.Callback
	if c == nil || c.Message == nil || c.Message.Chat.ID != g.c.ChatID {
		return
	}
	rest, mine := strings.CutPrefix(c.Data, tgPrefix)
	do, key, ok := strings.Cut(rest, ":")
	if !mine || !ok || key == "" {
		return
	}
	g.mu.Lock()
	var n *sentNote
	for _, x := range g.state.Sent {
		if x.Key == key {
			n = x
		}
	}
	valid := n != nil && len(n.Rests) > 0 && !n.Done
	g.mu.Unlock()
	reply := "Diese Frage ist schon erledigt."
	if valid {
		// Es gilt nur, wonach gefragt wurde: Hat sich etwas geändert, kommt eine neue Frage.
		if err := g.m.imp.Decide(n.Name, do, n.Rests); err != nil {
			reply = "Nicht möglich: " + err.Error()
		} else {
			reply = map[string]string{"delete": "Wird gelöscht.", "keep": "Bleibt liegen."}[do]
			g.mu.Lock()
			n.Done = true
			g.save()
			g.mu.Unlock()
			g.edit(n, reply)
		}
	}
	if err := g.call("answerCallbackQuery", map[string]any{"callback_query_id": c.ID, "text": short(reply, 190)}, nil); err != nil {
		log.Printf("Antwort bestätigen: %v", err)
	}
}

func (g *Telegram) Problem() string { g.mu.Lock(); defer g.mu.Unlock(); return g.problem }
