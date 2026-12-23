package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/md4"
)

// Warum liegt eine Folge nicht in der Sammlung? Shoko importiert zum Beispiel
// nicht, was es schon hat. Das ist kein Fehler, die Datei kann dann weg.
type cause int

const (
	causeNone    cause = iota // da oder noch unterwegs
	causeUnread               // Shoko kennt die Datei (noch) nicht
	causeUnknown              // keiner Serie zugeordnet
	causeStuck                // zugeordnet, aber nicht verschoben
	causeSame                 // genau diese Datei ist schon in der Sammlung
	causeOther                // eine andere Fassung der Folge ist schon da
	causeGone                 // weder im Eingang noch in der Sammlung
)

func folgen(n int) string {
	if n == 1 {
		return "Eine Folge"
	}
	return fmt.Sprintf("%d Folgen", n)
}

// text beschreibt die Ursache ohne Dateinamen.
func (c cause) text(n int) string {
	f, ist, hat := folgen(n), "sind", "haben"
	if n == 1 {
		ist, hat = "ist", "hat"
	}
	switch c {
	case causeUnread:
		return f + " " + hat + " Shoko noch nicht einsortiert"
	case causeUnknown:
		return f + " kann Shoko nicht zuordnen. Bitte in Shoko von Hand verknüpfen"
	case causeStuck:
		return f + " hat Shoko erkannt, aber nicht einsortiert. Den Grund nennt das Protokoll von Shoko"
	case causeSame:
		return f + " " + ist + " schon genau so in der Sammlung. Shoko übernimmt sie deshalb nicht."
	case causeOther:
		if n == 1 {
			f = "einer Folge"
		}
		return "Von " + f + " gibt es schon eine andere Fassung in der Sammlung. Shoko übernimmt die neue nicht."
	case causeGone:
		return f + " " + ist + " weder im Eingang noch in der Sammlung. Vermutlich wurde das gelöscht, erhalten ist nur noch die Sicherung."
	}
	return ""
}

type shokoFile struct {
	ID        int
	Size      int64
	SeriesIDs []struct {
		EpisodeIDs []struct{ ID int }
	}
	Locations []struct {
		ManagedFolderID int
		RelativePath    string
		IsAccessible    bool
	}
}

const shokoQuiet = 10 * time.Minute

func (i *Import) shokoIdle() bool {
	var q struct{ TotalCount, ScheduledCount *int } // Laufendes und Gesperrtes, geplante Wiederholungen
	err := i.askShoko("/api/v3/Queue", &q)
	return err == nil && q.TotalCount != nil && *q.TotalCount == 0 && (q.ScheduledCount == nil || *q.ScheduledCount == 0)
}

var errNotKnown = errors.New("Shoko kennt das nicht")

func (i *Import) askShoko(p string, out any) error {
	ctx, cancel := context.WithTimeout(i.m.ctx, 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(i.c.ShokoURL, "/")+p, nil)
	if err != nil {
		return err
	}
	r.Header.Set("apikey", i.key)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return errNotKnown
	}
	if res.StatusCode != 200 {
		return errors.New(res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

// shown sucht eine Datei der Sammlung, wie Shoko sie nennt, im Laufwerk. Shoko
// kennt nur den Pfad in seinem eigenen Ordner.
func (i *Import) shown(rel string, size int64) bool {
	rel = strings.Trim(rel, "/")
	for _, d := range append([]string{""}, i.m.cfg.Write.Dirs...) {
		p := rel
		if d != "" {
			p = d + "/" + rel
		}
		if e, ok := i.m.look(p); ok && !e.Dir && e.Size == size {
			return true
		}
	}
	return false
}

// onWay: eine einsortierte Datei, die noch nicht übertragen ist. Ihr Name ist
// erst mit Beginn der Übertragung bekannt, bis dahin zählt die Größe.
func (i *Import) onWay(size int64) bool {
	found := false
	fs.WalkDir(i.m.neu.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if st, err := d.Info(); err == nil && st.Size() == size {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// known: Liegt genau der Inhalt der gesicherten Datei schon in der Sammlung?
func (i *Import) known(b *batch, x *item) (bool, error) {
	if x.ED2K == "" {
		f, err := i.backup.Open(b.Name + "/" + x.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		x.ED2K, err = ed2k(f)
		f.Close()
		if err != nil {
			return false, err
		}
		i.mu.Lock()
		for _, y := range b.Items { // x ist eine Kopie
			if y.Path == x.Path {
				y.ED2K = x.ED2K
			}
		}
		err = i.store(b)
		i.mu.Unlock()
		if err != nil {
			return false, err
		}
	}
	var h shokoFile
	err := i.askShoko(fmt.Sprintf("/api/v3/File/Hash/ED2K?hash=%s&size=%d", x.ED2K, x.Size), &h)
	if errors.Is(err, errNotKnown) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	for _, l := range h.Locations {
		if h.Size == x.Size && l.ManagedFolderID != i.c.ShokoFolder && l.IsAccessible && i.shown(l.RelativePath, x.Size) {
			return true, nil
		}
	}
	return false, nil
}

// ed2k: MD4 über die MD4-Summen aller Teile zu 9500 KiB.
func ed2k(r io.Reader) (string, error) {
	var all []byte
	for n := 0; ; n++ {
		h := md4.New()
		k, err := io.CopyN(h, r, 9500<<10)
		if err != nil && err != io.EOF {
			return "", err
		}
		if k > 0 || n == 0 {
			all = h.Sum(all)
		}
		if err == io.EOF {
			break
		}
	}
	if len(all) > md4.Size {
		h := md4.New()
		h.Write(all)
		all = h.Sum(nil)
	}
	return strings.ToUpper(hex.EncodeToString(all)), nil
}

// diagnose ermittelt, warum x nicht in der Sammlung angekommen ist.
func (i *Import) diagnose(b *batch, x *item) (cause, error) {
	src := b.source(x)
	if _, err := i.from.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		if i.onWay(x.Size) {
			return causeNone, nil
		}
		if same, err := i.known(b, x); err != nil || same {
			return causeSame, err // Shoko löscht Duplikate auf Wunsch selbst
		}
		return causeGone, nil
	} else if err != nil {
		return causeNone, err
	}
	var hits []shokoFile
	if err := i.askShoko("/api/v3/File/PathEndsWith?include=XRefs&path="+url.QueryEscape(src), &hits); err != nil {
		return causeUnread, err
	}
	for _, h := range hits {
		mine, dup := false, false
		for _, l := range h.Locations {
			if l.ManagedFolderID == i.c.ShokoFolder {
				mine = mine || strings.Trim(l.RelativePath, "/") == src
			} else if l.IsAccessible && i.shown(l.RelativePath, h.Size) {
				dup = true
			}
		}
		if !mine || h.Size != x.Size {
			continue
		}
		if dup {
			return causeSame, nil
		}
		if len(h.SeriesIDs) == 0 {
			return causeUnknown, nil
		}
		for _, s := range h.SeriesIDs {
			for _, e := range s.EpisodeIDs {
				var l struct{ List []shokoFile }
				if err := i.askShoko(fmt.Sprintf("/api/v3/Episode/%d/File?pageSize=100", e.ID), &l); err != nil {
					return causeStuck, err
				}
				for _, o := range l.List {
					for _, p := range o.Locations {
						if o.ID != h.ID && p.ManagedFolderID != i.c.ShokoFolder && p.IsAccessible && i.shown(p.RelativePath, o.Size) {
							return causeOther, nil
						}
					}
				}
			}
		}
		return causeStuck, nil
	}
	return causeUnread, nil
}

// missing prüft alle fehlenden Folgen. ask: Alles ist geklärt, der Nutzer kann
// entscheiden. why nennt je Ursache eine Zeile.
func (i *Import) missing(b *batch, items []item, now time.Time) (why []string, ask, gone bool) {
	n := map[cause]int{}
	open := false // etwas ist noch unterwegs
	for k := range items {
		x := &items[k]
		if !isVideo(x.Path) || i.arrived(x) {
			continue
		}
		if x.Dest != "" {
			if _, ok := i.m.look(x.Dest); ok {
				open = true
				continue
			}
		}
		c, err := i.diagnose(b, x)
		if err != nil && c != causeStuck {
			c = causeUnread // Shoko antwortet nicht: Ursache unklar
		}
		if c == causeNone {
			open = true
			continue
		}
		n[c]++
	}
	for c := causeUnread; c <= causeGone; c++ {
		if n[c] > 0 {
			why = append(why, c.text(n[c]))
		}
	}
	ask = !open && n[causeUnread]+n[causeUnknown]+n[causeStuck] == 0
	return why, ask, n[causeGone] > 0
}
