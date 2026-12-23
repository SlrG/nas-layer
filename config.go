package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	MB        = int64(1) << 20
	blockSize = MB
)

// SMBConfig beschreibt den Zugang zu NAS_MOff_Store. Das Passwort steht in einer
// eigenen Datei (username=, password=) mit Rechten 600.
type SMBConfig struct {
	Host        string   `json:"host"`
	Port        int      `json:"port"`
	Share       string   `json:"share"`
	Credentials string   `json:"credentials"`
	MAC         string   `json:"mac"`
	Broadcast   string   `json:"broadcast"`
	Include     []string `json:"include"` // nur diese Ordner, z. B. Anime oder Anime/Serie, leer = alle
}

type Config struct {
	SMB *SMBConfig `json:"smb"` // fehlt es, wird NAS_MOff_Store mit source simuliert

	Outbox []OutboxConfig `json:"outbox"` // lokale Ordner, deren Inhalt aufs NAS umzieht
	Write  *WriteConfig   `json:"write"`  // beschreibbares Laufwerk, fehlt es, ist alles nur lesbar

	// Schalter des Nutzers: Dateien werden nie gelöscht, egal wer es verlangt.
	// Der Umzug aufs NAS läuft weiter, dabei geht nichts verloren.
	NoDelete bool `json:"no_delete"`

	Telegram *TelegramConfig `json:"telegram"` // Meldungen und Fragen aufs Handy
	Import   *ImportConfig   `json:"import"`   // Serien sichern und Shoko anstoßen

	Source string `json:"source"` // Prototyp: lokaler Ordner als simuliertes NAS_MOff_Store
	Cache  string `json:"cache"`
	Mount  string `json:"mount"`
	// Laufwerke auch für andere Benutzer sichtbar, nötig für eine Samba-Freigabe.
	// Wer hinein darf, regeln dann der Ordner darüber und die Freigabe.
	AllowOther bool   `json:"allow_other"`
	Listen     string `json:"listen"` // Statusseite, z. B. 127.0.0.1:8095

	SourceName     string `json:"source_name"`     // Anzeigename der Quelle
	DAVListen      string `json:"dav_listen"`      // WebDAV nur lesend, für Kodi, z. B. :8098
	DAVCredentials string `json:"dav_credentials"` // Datei mit username= und password=, leer = ohne Passwort
	NoticeListen   string `json:"notice_listen"`   // nur /wait, fürs Heimnetz, z. B. :8095

	SimBootSeconds float64 `json:"sim_boot_seconds"`

	LimitGB         float64  `json:"limit_gb"`          // Obergrenze des Caches
	HeadSeconds     float64  `json:"head_seconds"`      // Vorlauf je Video
	SmallMB         float64  `json:"small_mb"`          // bis hier immer ganz
	PlayMB          float64  `json:"play_mb"`           // ab so viel gelesenen Daten gilt "wird geschaut"
	SeriesSeconds   float64  `json:"series_seconds"`    // danach Rest der Serie
	SessionSeconds  float64  `json:"session_seconds"`   // Lesepause, nach der ein Schauen endet
	WakeTimeoutSecs float64  `json:"wake_timeout_secs"` // so lange wartet ein Lesezugriff
	IdleSeconds     float64  `json:"idle_seconds"`      // dann Verbindung zur Quelle trennen
	SyncMinSeconds  float64  `json:"sync_min_seconds"`  // Dateiliste höchstens so oft abgleichen
	Workers         int      `json:"workers"`
	SeriesDirs      []string `json:"series_dirs"`
}

func DefaultConfig() Config {
	return Config{SourceName: "NAS", LimitGB: 3640, HeadSeconds: 180, SmallMB: 50, PlayMB: 12, SeriesSeconds: 600,
		SessionSeconds: 120, WakeTimeoutSecs: 480, IdleSeconds: 30, SyncMinSeconds: 6 * 3600, Workers: 3,
		SimBootSeconds: 10, SeriesDirs: []string{"Anime", "AnimeAlt", "Serien", "SerienAlt"}}
}

func LoadConfig(p string) (Config, error) {
	c := DefaultConfig()
	b, err := os.ReadFile(p)
	if err != nil {
		return c, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // Tippfehler sollen auffallen
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", p, err)
	}
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", p, err)
	}
	return c, nil
}

// check meldet alle fehlenden oder unsinnigen Angaben auf einmal.
func (c *Config) check() error {
	var errs []error
	need := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	need(c.Cache != "", "cache fehlt (Ordner für den Cache)")
	need(c.Mount != "", "mount fehlt (Ordner, unter dem das Laufwerk erscheint)")
	if c.SMB != nil {
		need(c.SMB.Host != "", "smb.host fehlt")
		need(c.SMB.Share != "", "smb.share fehlt")
		need(c.SMB.Credentials != "", "smb.credentials fehlt")
	} else {
		need(c.Source != "", "smb oder source fehlt (woher die Dateien kommen)")
	}
	if c.Cache != "" && c.Mount != "" {
		a, _ := filepath.Abs(c.Cache)
		m, _ := filepath.Abs(c.Mount)
		need(!inside(a, m) && !inside(m, a), "cache und mount dürfen nicht ineinander liegen")
	}
	for i, o := range c.Outbox {
		n := fmt.Sprintf("outbox %d: ", i+1)
		need(o.From != "", n+"from fehlt (lokaler Ordner)")
		need(strings.Trim(path.Clean("/"+o.To), "/") != "", n+"to fehlt (Ordner in der Freigabe)")
		need(!strings.Contains(o.To, `\`), n+"to bitte mit / statt \\ schreiben")
		need(o.SMB != nil && o.SMB.Host != "" && o.SMB.Share != "" && o.SMB.Credentials != "", n+"smb braucht host, share und credentials")
		if o.From != "" {
			a, _ := filepath.Abs(o.From)
			for _, x := range []string{c.Cache, c.Mount} {
				b, _ := filepath.Abs(x)
				need(x == "" || !inside(a, b) && !inside(b, a), n+"from darf nicht in cache oder mount liegen und umgekehrt")
			}
		}
	}
	if c.Write != nil {
		c.Write.check(c, need)
	}
	if c.Import != nil {
		c.Import.check(c, need)
	}
	if t := c.Telegram; t != nil {
		_, err := quietAt(t.Quiet, time.Time{})
		need(err == nil, fmt.Sprint(err))
		need(t.TokenFile != "" && t.ChatID != 0, "telegram braucht token_file und chat_id")
	}
	need(c.LimitGB > 0, "limit_gb muss größer als 0 sein")
	need(c.HeadSeconds > 0, "head_seconds muss größer als 0 sein")
	return errors.Join(errs...)
}

func dur(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, x := range strings.Fields(s) {
		m[x] = true
	}
	return m
}

var (
	videoExt = set("mkv mp4 avi m4v ts m2ts iso mov wmv mpg mpeg ogm webm flv vob divx rmvb")
	wholeExt = set("jpg jpeg png webp gif bmp tbn svg srt ass ssa sub idx sup vtt smi nfo mka")
)

func ext(p string) string   { return strings.ToLower(strings.TrimPrefix(path.Ext(p), ".")) }
func isVideo(p string) bool { return videoExt[ext(p)] }

// keepWhole: Bilder, Untertitel und kleine Dateien liegen immer ganz im Cache.
func (c *Config) keepWhole(fi FileInfo) bool {
	return wholeExt[ext(fi.Path)] || float64(fi.Size) <= c.SmallMB*1e6
}

// headBytes: Vorlauf aus der echten Laufzeit, sonst 7 % / mindestens 60 MB.
func (c *Config) headBytes(size int64, d time.Duration) int64 {
	h := max(60e6, size*7/100)
	if d > 0 {
		h = int64(float64(size) * c.HeadSeconds / d.Seconds() * 1.6) // Anfänge brauchen oft mehr als der Schnitt
		h = min(max(h, 4*MB), max(size/4, 4*MB))                     // gegen unsinnige Laufzeitangaben
	}
	return min(h, size)
}

// headFor bestimmt den Vorlauf einer Datei. exact: aus dem Inhaltsverzeichnis
// abgelesen, sonst über Laufzeit oder Größe geschätzt.
func (c *Config) headFor(r io.ReaderAt, size int64) (head int64, exact bool) {
	d := mediaDuration(r, size)
	if o := headOffset(r, size, d, dur(c.HeadSeconds)); o > 0 {
		return min(max(o, 4*MB), size), true
	}
	return c.headBytes(size, d), false
}

func tailBytes(size int64) int64 { return min(size, max(4e6, min(16e6, size/200))) }

// seriesKey liefert "Anime/Serie" oder "" für Filme und lose Dateien.
func (c *Config) seriesKey(p string) string {
	parts := strings.SplitN(p, "/", 3)
	if len(parts) < 3 {
		return ""
	}
	for _, d := range c.SeriesDirs {
		if parts[0] == d {
			return parts[0] + "/" + parts[1]
		}
	}
	return ""
}

// naturalLess sortiert "Folge 2" vor "Folge 10".
func naturalLess(a, b string) bool {
	dig := func(c byte) bool { return c >= '0' && c <= '9' }
	for a != "" && b != "" {
		if dig(a[0]) && dig(b[0]) {
			i, j := 0, 0
			for i < len(a) && dig(a[i]) {
				i++
			}
			for j < len(b) && dig(b[j]) {
				j++
			}
			x, y := strings.TrimLeft(a[:i], "0"), strings.TrimLeft(b[:j], "0")
			if len(x) != len(y) {
				return len(x) < len(y)
			}
			if x != y {
				return x < y
			}
			a, b = a[i:], b[j:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}
