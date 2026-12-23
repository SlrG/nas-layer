package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// wackelig meldet sich erst nach einigen Versuchen.
type wackelig struct {
	*SimBackend
	aussetzer int
}

func (w *wackelig) Online(ctx context.Context) bool {
	if w.aussetzer > 0 {
		w.aussetzer--
		return false
	}
	return w.SimBackend.Online(ctx)
}

func TestEinzelnerAussetzer(t *testing.T) {
	for _, x := range []struct {
		aussetzer int
		want      error
	}{{0, nil}, {1, nil}, {5, ErrOffline}} {
		b := &wackelig{&SimBackend{}, x.aussetzer}
		b.SetOnline(true)
		p := &Power{b: b, name: "Test", timeout: time.Second, poll: time.Millisecond}
		if err := p.Begin(context.Background(), false); !errors.Is(err, x.want) {
			t.Errorf("%d Aussetzer: %v, erwartet %v", x.aussetzer, err, x.want)
		}
		if b.Wakes != 0 {
			t.Error("ohne Auftrag geweckt")
		}
	}
}
