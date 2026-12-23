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
	"os/signal"
	"syscall"
	"time"
)

func main() {
	cfgPath := flag.String("config", "nas-layer.json", "Konfigurationsdatei")
	measure := flag.String("messen", "", "nur messen: Cache-Bedarf aller Videos in diese Datei schreiben")
	flag.Parse()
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
	if err := m.StartOutbox(30 * time.Second); err != nil {
		log.Fatal(err)
	}
	srv, err := Mount(m, cfg.Mount)
	if err != nil {
		log.Fatal(err)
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
				srv.Unmount()
				log.Fatal(err)
			}
		}
		go func() { log.Print(http.ListenAndServe(cfg.DAVListen, DAVHandler(cfg.Mount, user, pass))) }()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range sig {
			if err := srv.Unmount(); err != nil {
				log.Printf("Aushängen: %v", err)
			}
		}
	}()
	log.Printf("Eingebunden unter %s", cfg.Mount)
	srv.Wait()
	m.Close()
}
