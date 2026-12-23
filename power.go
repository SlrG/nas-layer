package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// Power kennt den Zustand der Quelle, weckt sie bei Bedarf und lässt sie los.
type Power struct {
	b        Backend
	name     string // Anzeigename der Quelle
	timeout  time.Duration
	idle     time.Duration
	poll     time.Duration
	onOnline func()

	mu      sync.Mutex
	online  bool
	waking  chan struct{}
	active  int
	lastUse time.Time
	started time.Time     // laufender Weckvorgang
	bootEst time.Duration // zuletzt gemessene Hochfahrzeit
	onBoot  func(time.Duration)
}

// Waking liefert, seit wann geweckt wird und wie lange es üblicherweise dauert.
func (p *Power) Waking() (since time.Duration, estimate time.Duration, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.online || p.started.IsZero() {
		return 0, p.bootEst, false
	}
	return time.Since(p.started), p.bootEst, true
}

// Begin meldet eine Nutzung an. Mit wake=true wird die Quelle nötigenfalls
// geweckt und gewartet, sonst kommt sofort ErrOffline. Nach Erfolg: End().
func (p *Power) Begin(ctx context.Context, wake bool) error {
	for {
		p.mu.Lock()
		if p.online {
			p.active++
			p.mu.Unlock()
			return nil
		}
		ch := p.waking
		if ch == nil {
			ch = make(chan struct{})
			p.waking = ch
			go p.connect(ch, wake)
		} else if !wake {
			p.mu.Unlock()
			return ErrOffline
		}
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		p.mu.Lock()
		ok := p.online
		p.mu.Unlock()
		if !ok && !wake {
			return ErrOffline
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (p *Power) connect(ch chan struct{}, wake bool) {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	ok := p.b.Online(ctx)
	if !ok && !wake { // ein einzelner Aussetzer heißt noch nicht "aus"
		time.Sleep(min(p.poll, 300*time.Millisecond))
		ok = p.b.Online(ctx)
	}
	if !ok && wake {
		start, last := time.Now(), time.Time{}
		p.mu.Lock()
		p.started = start
		p.mu.Unlock()
		log.Printf("%s ist aus, wecke", p.name)
		for !ok && ctx.Err() == nil {
			if time.Since(last) > 30*time.Second {
				if err := p.b.Wake(); err != nil {
					log.Printf("Wecken: %v", err)
				}
				last = time.Now()
			}
			time.Sleep(p.poll)
			ok = p.b.Online(ctx)
		}
		log.Printf("%s erreichbar: %v nach %.1f s", p.name, ok, time.Since(start).Seconds())
		p.mu.Lock()
		p.started = time.Time{}
		if ok {
			p.bootEst = time.Since(start)
		}
		p.mu.Unlock()
		if ok && p.onBoot != nil {
			p.onBoot(time.Since(start))
		}
	}
	p.mu.Lock()
	p.online, p.waking, p.lastUse = ok, nil, time.Now()
	p.mu.Unlock()
	close(ch)
	if ok && p.onOnline != nil {
		go p.onOnline()
	}
}

func (p *Power) End(err error) {
	p.mu.Lock()
	p.active--
	p.lastUse = time.Now()
	if errors.Is(err, ErrOffline) {
		p.online = false
	}
	p.mu.Unlock()
}

// idleLoop trennt die Verbindung, damit NAS_MOff_Store von allein ausgehen kann.
func (p *Power) idleLoop(ctx context.Context) {
	t := time.NewTicker(max(p.idle/4, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.mu.Lock()
			do := p.online && p.active == 0 && time.Since(p.lastUse) > p.idle
			if do {
				p.online = false
				p.b.Disconnect()
			}
			p.mu.Unlock()
			if do {
				log.Printf("Nichts mehr zu tun, Verbindung zu %s getrennt", p.name)
			}
		}
	}
}

func (p *Power) IsOnline() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.online }
