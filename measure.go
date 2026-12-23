package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// blockReader liest eine Datei in Stücken von 64 KB und merkt sie sich, damit
// das Durchsuchen der Kopfdaten nicht für jedes Byte das NAS fragt.
type blockReader struct {
	be  Backend
	ctx context.Context
	fi  FileInfo
	c   map[int64][]byte
	n   int64
	err error
}

func (r *blockReader) ReadAt(p []byte, off int64) (int, error) {
	const bs = 64 << 10
	if off < 0 || off+int64(len(p)) > r.fi.Size {
		return 0, io.ErrUnexpectedEOF
	}
	for n := 0; n < len(p); {
		i := (off + int64(n)) / bs
		b := r.c[i]
		if b == nil {
			b = make([]byte, min(bs, r.fi.Size-i*bs))
			if err := r.be.ReadAt(r.ctx, r.fi, b, i*bs); err != nil {
				r.err = err
				return n, err
			}
			r.c[i] = b
			r.n += int64(len(b))
		}
		n += copy(p[n:], b[off+int64(n)-i*bs:])
	}
	return len(p), nil
}

// einzeilig: Ein Zeilenumbruch im Namen darf die Tabelle nicht zerreißen.
var einzeilig = strings.NewReplacer("\n", "␤", "\r", "␍")

// Measure ermittelt für jedes Video, wie viel davon dauerhaft im Cache liegen
// muss. Bilder, Untertitel und andere kleine Dateien zählen ganz, dafür genügt
// die Dateiliste. Zeilen: Größe, Änderungszeit, Laufzeit in s, Vorlauf, genau (1/0), Pfad.
// Schon gemessene Dateien werden übersprungen, Abbrechen ist also harmlos.
func Measure(ctx context.Context, cfg *Config, be Backend, out string, workers int) error {
	files, err := be.List(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	if f, err := os.Open(out); err == nil {
		for s := bufio.NewScanner(f); s.Scan(); {
			if c := strings.SplitN(s.Text(), "\t", 6); len(c) == 6 {
				seen[c[0]+"\t"+c[1]+"\t"+c[5]] = true
			}
		}
		f.Close()
	}
	w, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer w.Close()
	var todo []FileInfo
	small, smallBytes := 0, int64(0)
	sw := bufio.NewWriter(w)
	for _, fi := range files {
		if fi.Dir || seen[fmt.Sprintf("%d\t%d\t%s", fi.Size, fi.MTime, einzeilig.Replace(fi.Path))] {
			continue
		}
		if isVideo(fi.Path) {
			todo = append(todo, fi)
		} else if cfg.keepWhole(fi) {
			small++
			smallBytes += fi.Size
			fmt.Fprintf(sw, "%d\t%d\t0\t%d\t1\t%s\n", fi.Size, fi.MTime, fi.Size, einzeilig.Replace(fi.Path))
		}
	}
	if err := sw.Flush(); err != nil {
		return err
	}
	log.Printf("%d kleine Dateien neu erfasst, %d MB", small, smallBytes/MB)
	log.Printf("%d Videos zu messen, %d schon gemessen", len(todo), len(seen))
	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		done, fail int
		read       int64
		start      = time.Now()
		ch         = make(chan FileInfo)
	)
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fi := range ch {
				r := &blockReader{be: be, ctx: ctx, fi: fi, c: map[int64][]byte{}}
				d := mediaDuration(r, fi.Size)
				head, exact := cfg.headFor(r, fi.Size)
				mu.Lock()
				done++
				read += r.n
				if errors.Is(r.err, ErrOffline) {
					stop(r.err)
				} else if r.err != nil {
					fail++
					log.Printf("%s: %v", fi.Path, r.err)
				} else {
					e := 0
					if exact {
						e = 1
					}
					fmt.Fprintf(w, "%d\t%d\t%s\t%d\t%d\t%s\n", fi.Size, fi.MTime, strconv.FormatFloat(d.Seconds(), 'f', 0, 64), head, e, einzeilig.Replace(fi.Path))
				}
				if done%2000 == 0 {
					log.Printf("%d von %d, %d MB gelesen, %.0f s", done, len(todo), read/MB, time.Since(start).Seconds())
				}
				mu.Unlock()
			}
		}()
	}
loop:
	for _, fi := range todo {
		select {
		case ch <- fi:
		case <-ctx.Done():
			break loop
		}
	}
	close(ch)
	wg.Wait()
	log.Printf("fertig: %d gemessen, %d Fehler, %d MB gelesen, %.0f s", done, fail, read/MB, time.Since(start).Seconds())
	return context.Cause(ctx)
}
