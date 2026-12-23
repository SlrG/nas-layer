// nas-layer: virtuelles, schreibgeschütztes Laufwerk vor einem meist
// ausgeschalteten NAS. Siehe README.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func main() {
	cfgPath := flag.String("config", "nas-layer.json", "Konfigurationsdatei")
	measure := flag.String("messen", "", "nur messen: Cache-Bedarf aller Videos in diese Datei schreiben")
	setup := flag.Bool("setup", false, "nur einrichten: Konfiguration aus wizard_* schreiben, falls keine da ist")
	flag.Parse()
	if *setup {
		if err := Setup(*cfgPath, os.Getenv); err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	var be Backend
	sim := &SimBackend{Root: cfg.Source, BootDelay: dur(cfg.SimBootSeconds), BytesPerS: 110e6}
	if be = sim; cfg.SMB != nil {
		sim = nil
		if be, err = NewSMBBackend(cfg.SMB); err != nil {
			log.Fatal(err)
		}
	}
	if *measure != "" {
		if err := Measure(context.Background(), &cfg, be, *measure, 12); err != nil {
			log.Fatal(err)
		}
		return
	}
	m, err := NewManager(cfg, be)
	if err != nil {
		log.Fatal(err)
	}
	if err := m.StartWrite(); err != nil {
		log.Fatal(err)
	}
	if err := m.StartImport(); err != nil {
		log.Fatal(err)
	}
	if err := m.StartOutbox(30 * time.Second); err != nil {
		log.Fatal(err)
	}
	if err := m.StartTelegram(30 * time.Second); err != nil {
		log.Fatal(err)
	}
	srv, err := Mount(m, cfg.Mount)
	if err != nil {
		log.Fatal(err)
	}
	srvs := []*fuse.Server{srv}
	if cfg.Write != nil {
		w, err := MountWrite(m, cfg.Write.Mount)
		if err != nil {
			srv.Unmount()
			log.Fatal(err)
		}
		srvs = append(srvs, w)
		log.Printf("Beschreibbar eingebunden unter %s", cfg.Write.Mount)
	}
	if cfg.Listen != "" {
		http.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(m.Status())
		})
		http.HandleFunc("POST /sync", func(w http.ResponseWriter, _ *http.Request) { // weckt nicht
			if err := m.Sync(true); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			go m.fillBase()
		})
		http.HandleFunc("POST /import/decide", func(w http.ResponseWriter, r *http.Request) {
			var q struct{ Name, Do string }
			if r.Header.Get("Content-Type") != "application/json" { // so kann keine fremde Webseite antworten
				http.Error(w, "application/json erwartet", http.StatusUnsupportedMediaType)
			} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&q); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
			} else if m.imp == nil {
				http.Error(w, "import ist nicht eingerichtet", http.StatusNotFound)
			} else if err := m.imp.Decide(q.Name, q.Do, nil); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
			}
		})
		if sim != nil { // NAS_MOff_Store an- und ausschalten
			http.HandleFunc("POST /sim/on", func(http.ResponseWriter, *http.Request) { sim.SetOnline(true); go m.onOnline() })
			http.HandleFunc("POST /sim/off", func(http.ResponseWriter, *http.Request) { sim.SetOnline(false) })
		}
		go func() { log.Print(http.ListenAndServe(cfg.Listen, nil)) }()
	}
	if cfg.NoticeListen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /wait", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(m.WaitInfo())
		})
		go func() { log.Print(http.ListenAndServe(cfg.NoticeListen, mux)) }()
	}
	if cfg.DAVListen != "" {
		var user, pass string
		if cfg.DAVCredentials != "" {
			if user, pass, err = readCredentials(cfg.DAVCredentials); err != nil {
				for _, s := range srvs {
					s.Unmount()
				}
				log.Fatal(err)
			}
		}
		go func() { log.Print(http.ListenAndServe(cfg.DAVListen, DAVHandler(cfg.Mount, user, pass))) }()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	stop := make(chan struct{})
	go func() {
		<-sig
		log.Print("Wird beendet")
		dirs := []string{cfg.Mount}
		if cfg.Write != nil {
			dirs = append(dirs, cfg.Write.Mount)
		}
		busy := false
		for i, s := range srvs {
			if s.Unmount() != nil { // noch benutzt: gleich aus dem Verzeichnisbaum nehmen
				busy = true
				if err := detach(dirs[i]); err != nil {
					log.Printf("Aushängen: %v", err)
				}
			}
		}
		if busy {
			log.Print("Ein Laufwerk wird noch benutzt, offene Dateien haben 5 Sekunden Zeit")
			time.Sleep(5 * time.Second)
			close(stop)
		}
	}()
	log.Printf("Eingebunden unter %s", cfg.Mount)
	gone := make(chan struct{})
	go func() {
		for _, s := range srvs {
			s.Wait()
		}
		close(gone)
	}()
	select {
	case <-gone:
	case <-stop:
	}
	closed := make(chan struct{})
	go func() { m.Close(); close(closed) }()
	select {
	case <-closed:
		log.Print("Beendet")
	case <-time.After(15 * time.Second): // was fehlt, wird beim nächsten Start neu geladen
		log.Print("Beendet, obwohl noch etwas lief")
	}
}

// detach hängt ein benutztes Laufwerk aus. Wer etwas offen hat, behält es noch.
func detach(dir string) error {
	var err error
	for _, x := range []string{"fusermount3", "fusermount"} {
		if err = exec.Command(x, "-uz", dir).Run(); err == nil {
			return nil
		}
	}
	return err
}
