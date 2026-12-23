package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// SMBBackend liest die Freigabe von NAS_MOff_Store. Dateien werden nur mit O_RDONLY geöffnet;
// zusätzlich soll der verwendete Nutzer auf dem NAS nur Leserechte haben.
type SMBBackend struct {
	Addr      string // host:445
	Share     string
	User      string
	Password  string
	MAC       net.HardwareAddr
	Broadcast string // z. B. 192.0.2.255:9
	Include   []string

	lastErr atomic.Value // zuletzt gemeldeter Anmeldefehler

	mu    sync.Mutex
	sess  *smb2.Session
	share *smb2.Share
	open  map[string]*smbFile
}

type smbFile struct {
	f    *smb2.File
	size int64
	mt   int64
	refs int
	used time.Time
	old  bool
}

const (
	smbTimeout  = 20 * time.Second
	handleIdle  = 3 * time.Second // offene Dateien nicht festhalten, Shoko darf umbenennen
	listWorkers = 8
)

func NewSMBBackend(c *SMBConfig) (*SMBBackend, error) {
	b := &SMBBackend{Addr: net.JoinHostPort(c.Host, "445"), Share: c.Share, Broadcast: c.Broadcast, Include: c.Include}
	if c.Port != 0 {
		b.Addr = net.JoinHostPort(c.Host, fmt.Sprint(c.Port))
	}
	if b.Broadcast == "" {
		b.Broadcast = "255.255.255.255"
	}
	if _, _, err := net.SplitHostPort(b.Broadcast); err != nil {
		b.Broadcast = net.JoinHostPort(b.Broadcast, "9")
	}
	if c.MAC != "" {
		m, err := net.ParseMAC(c.MAC)
		if err != nil {
			return nil, err
		}
		b.MAC = m
	}
	var err error
	b.User, b.Password, err = readCredentials(c.Credentials)
	return b, err
}

// readCredentials liest username= und password= aus einer Datei mit Rechten 600.
func readCredentials(file string) (user, pass string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return "", "", err
	} else if st.Mode().Perm()&0o077 != 0 {
		return "", "", fmt.Errorf("%s ist für andere lesbar, bitte chmod 600", file)
	}
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, _ := strings.Cut(s.Text(), "=")
		switch strings.TrimSpace(k) {
		case "username":
			user = strings.TrimSpace(v)
		case "password":
			pass = v
		}
	}
	if err := s.Err(); err != nil {
		return "", "", err
	}
	if user == "" || pass == "" {
		return "", "", fmt.Errorf("%s: username oder password fehlt", file)
	}
	return user, pass, nil
}

func (b *SMBBackend) Wake() error {
	if b.MAC == nil {
		return errors.New("keine MAC-Adresse eingetragen")
	}
	pkt := []byte{255, 255, 255, 255, 255, 255}
	for range 16 {
		pkt = append(pkt, b.MAC...)
	}
	c, err := net.Dial("udp4", b.Broadcast) // Go erlaubt Broadcast von sich aus
	if err != nil {
		return err
	}
	defer c.Close()
	for range 3 {
		if _, err = c.Write(pkt); err != nil {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func (b *SMBBackend) connect(ctx context.Context) (*smb2.Share, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.share != nil {
		return b.share, nil
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.DialContext(c, "tcp", b.Addr)
	if err != nil {
		return nil, ErrOffline
	}
	s, err := (&smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: b.User, Password: b.Password}}).DialConn(c, conn, b.Addr)
	if err != nil {
		conn.Close()
		return nil, classify(err)
	}
	sh, err := s.WithContext(c).Mount(b.Share)
	if err != nil {
		s.Logoff()
		return nil, classify(err)
	}
	b.sess, b.share, b.open = s, sh.WithContext(context.Background()), map[string]*smbFile{}
	return b.share, nil
}

// classify trennt "NAS weg" von echten Antworten des NAS.
func classify(err error) error {
	var re *smb2.ResponseError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return ErrChanged
	case errors.Is(err, fs.ErrPermission):
		return err
	case errors.As(err, &re):
		return err
	}
	return ErrOffline // Verbindungsfehler, Zeitüberschreitung
}

// drop verwirft eine kaputte Verbindung.
func (b *SMBBackend) drop(sh *smb2.Share) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.share == sh && sh != nil {
		s := b.sess
		b.sess, b.share, b.open = nil, nil, nil
		go s.Logoff() // kann an einer toten Verbindung hängen
	}
}

func (b *SMBBackend) Online(ctx context.Context) bool {
	sh, err := b.connect(ctx)
	if err != nil {
		// Falsches Passwort oder falsche Freigabe soll nicht wie "aus" aussehen.
		if msg := err.Error(); !errors.Is(err, ErrOffline) && b.lastErr.Swap(msg) != msg {
			log.Printf("Anmeldung an %s, Freigabe %q: %v", b.Addr, b.Share, err)
		}
		return false
	}
	b.lastErr.Store("")
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := sh.WithContext(c).Stat(""); err != nil {
		b.drop(sh)
		return false
	}
	return true
}

func (b *SMBBackend) Disconnect() {
	b.mu.Lock()
	s, files := b.sess, b.open
	b.sess, b.share, b.open = nil, nil, nil
	b.mu.Unlock()
	if s == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, f := range files {
			f.f.Close()
		}
		s.Logoff()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func skipName(n string) bool {
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\\x00") {
		return true // kann kein echter Name sein
	}
	return n == "@eaDir" || n == "#recycle" || n == "#snapshot" || n == "Thumbs.db" || n == ".DS_Store"
}

// List liest den Verzeichnisbaum mit mehreren Anfragen gleichzeitig. Jeder
// Fehler verwirft die ganze Liste, damit nie eine halbe übernommen wird.
func (b *SMBBackend) List(ctx context.Context) ([]FileInfo, error) {
	sh, err := b.connect(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu    sync.Mutex
		cond  = sync.NewCond(&mu)
		todo  = []string{""}
		busy  int
		out   []FileInfo
		first error
		wg    sync.WaitGroup
	)
	work := func() {
		defer wg.Done()
		for {
			mu.Lock()
			for len(todo) == 0 && busy > 0 && first == nil {
				cond.Wait()
			}
			if len(todo) == 0 || first != nil {
				mu.Unlock()
				cond.Broadcast()
				return
			}
			d := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			busy++
			mu.Unlock()

			var ents []fs.FileInfo
			var err error
			for i := range 4 { // siehe handle: seltene Fehler unter Last, dann noch einmal
				c, done := context.WithTimeout(ctx, smbTimeout)
				ents, err = sh.WithContext(c).ReadDir(strings.ReplaceAll(d, "/", `\`))
				done()
				if err == nil || classify(err) == ErrOffline || classify(err) == ErrChanged {
					break
				}
				time.Sleep(time.Duration(20<<i) * time.Millisecond)
			}

			mu.Lock()
			busy--
			if err != nil && first == nil {
				first = classify(err)
				if !errors.Is(first, ErrOffline) {
					first = fmt.Errorf("Ordner %q: %w", d, first)
				}
			}
			for _, e := range ents {
				if skipName(e.Name()) || e.Mode()&fs.ModeSymlink != 0 || !b.included(join(d, e.Name())) {
					continue
				}
				fi := FileInfo{join(d, e.Name()), e.Size(), e.ModTime().UnixNano(), e.IsDir()}
				if fi.Dir {
					fi.Size = 0
					todo = append(todo, fi.Path)
				}
				out = append(out, fi)
			}
			mu.Unlock()
			cond.Broadcast()
		}
	}
	for range listWorkers {
		wg.Add(1)
		go work()
	}
	wg.Wait()
	if errors.Is(first, ErrOffline) {
		b.drop(sh)
	}
	if first != nil {
		return nil, first
	}
	return out, nil
}

// included sagt, ob p zur Auswahl gehört oder auf dem Weg dorthin liegt.
func (b *SMBBackend) included(p string) bool {
	if len(b.Include) == 0 {
		return true
	}
	for _, i := range b.Include {
		if p == i || strings.HasPrefix(p, i+"/") || strings.HasPrefix(i, p+"/") {
			return true
		}
	}
	return false
}

func (b *SMBBackend) handle(sh *smb2.Share, p string) (*smbFile, error) {
	b.mu.Lock()
	if b.share != sh {
		b.mu.Unlock()
		return nil, ErrOffline
	}
	for k, h := range b.open { // Unbenutztes zügig schließen
		if h.refs == 0 && time.Since(h.used) > handleIdle {
			delete(b.open, k)
			go h.f.Close()
		}
	}
	if h := b.open[p]; h != nil {
		h.refs++
		b.mu.Unlock()
		return h, nil
	}
	b.mu.Unlock()
	f, err := sh.OpenFile(strings.ReplaceAll(p, "/", `\`), os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	// Nicht f.Stat(): Das scheitert in go-smb2 bei vielen gleichzeitigen Zugriffen.
	st, err := sh.Stat(strings.ReplaceAll(p, "/", `\`))
	if err != nil {
		f.Close()
		return nil, err
	}
	h := &smbFile{f: f, size: st.Size(), mt: st.ModTime().UnixNano(), refs: 1, used: time.Now()}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.share == sh && b.open[p] == nil {
		b.open[p] = h
	} else {
		h.old = true // gehört nicht zur Sammlung, nach Gebrauch schließen
	}
	return h, nil
}

// letGo schließt p, wenn es nur noch auf Vorrat offen ist. Sonst ließe es sich
// auf dem NAS nicht umbenennen.
func (b *SMBBackend) letGo(p string) {
	b.mu.Lock()
	h := b.open[p]
	if h != nil && h.refs == 0 {
		delete(b.open, p)
	} else {
		h = nil
	}
	b.mu.Unlock()
	if h != nil {
		h.f.Close()
	}
}

func (b *SMBBackend) release(h *smbFile) {
	b.mu.Lock()
	h.refs--
	h.used = time.Now()
	c := h.old && h.refs == 0
	b.mu.Unlock()
	if c {
		h.f.Close()
	}
}

func (b *SMBBackend) ReadAt(ctx context.Context, fi FileInfo, p []byte, off int64) error {
	sh, err := b.connect(ctx)
	if err != nil {
		return err
	}
	// Eigener Kontext: Bricht ein Zuschauer ab, soll nicht die Verbindung leiden.
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), smbTimeout)
	defer cancel()
	// Die Datei bleibt für weitere Zugriffe offen und darf deshalb nicht an der
	// Zeitbegrenzung dieses einen Lesens hängen. Gewartet wird hier außen.
	buf := make([]byte, len(p)) // nach Zeitüberschreitung schreibt niemand mehr in p
	ch := make(chan error, 1)
	go func() {
		h, err := b.handle(sh, fi.Path)
		if err == nil {
			defer b.release(h)
			if h.size != fi.Size || h.mt != fi.MTime {
				err = ErrChanged
			} else if n, e := h.f.ReadAt(buf, off); n < len(buf) {
				err = e
			}
		}
		ch <- err
	}()
	select {
	case err = <-ch:
	case <-c.Done():
		err = c.Err()
	}
	if err == nil {
		copy(p, buf)
		return nil
	}
	if errors.Is(err, ErrChanged) {
		return err
	}
	err = classify(err)
	if errors.Is(err, ErrOffline) {
		b.drop(sh)
	}
	return err
}
