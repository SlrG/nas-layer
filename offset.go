package main

import (
	"encoding/binary"
	"io"
	"time"
)

// headOffset bestimmt, bis zu welchem Byte die ersten at einer Datei reichen,
// abgelesen aus dem Verzeichnis des Containers. 0 = nicht feststellbar.
func headOffset(r io.ReaderAt, size int64, d, at time.Duration) int64 {
	var h [12]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return 0
	}
	o := int64(0)
	switch {
	case binary.BigEndian.Uint32(h[:4]) == 0x1A45DFA3:
		// Kurze Clips ganz. Über 100 MB/s ist die Laufzeitangabe unglaubwürdig.
		if d > 0 && d <= at && float64(size)/d.Seconds() < 100e6 {
			return size
		}
		if o = mkvOffsetAt(r, size, at); o == 0 {
			o = mkvClusterAt(r, size, at)
		}
	case string(h[:4]) == "RIFF" && string(h[8:12]) == "AVI ":
		o = aviOffsetAt(r, size, at)
	case string(h[4:8]) == "ftyp":
		o = mp4OffsetAt(r, size, at)
	}
	if o < 0 || o > size {
		return 0
	}
	return o
}

// mkvClusterAt springt ohne Inhaltsverzeichnis von Cluster zu Cluster, bis die
// Zeitmarke at erreicht ist. Endet die Datei vorher, wird sie ganz gebraucht.
func mkvClusterAt(r io.ReaderAt, size int64, at time.Duration) int64 {
	elem := func(off int64) (id uint64, data, end int64, ok bool) {
		id, n, ok := vint(r, off, true)
		if !ok {
			return 0, 0, 0, false
		}
		l, m, ok := vint(r, off+n, false)
		data = off + n + m
		if !ok || data > size || l > uint64(size-data) {
			return id, data, -1, ok // offene Länge oder abgeschnitten
		}
		return id, data, data + int64(l), true
	}
	num := func(data, end int64) (v int64) {
		if end <= data || end-data > 8 {
			return 0
		}
		b := make([]byte, end-data)
		if _, err := r.ReadAt(b, data); err != nil {
			return 0
		}
		for _, c := range b {
			v = v<<8 | int64(c)
		}
		return v
	}
	_, _, off, ok := elem(0)
	if !ok || off < 0 {
		return 0
	}
	id, off, segEnd, ok := elem(off)
	if !ok || id != 0x18538067 {
		return 0
	}
	if segEnd < 0 {
		segEnd = size
	}
	scale, seen := int64(1e6), false
	for i := 0; i < 5000 && off < segEnd; i++ {
		id, data, end, ok := elem(off)
		if !ok {
			return 0
		}
		switch id {
		case 0x1549A966: // Info
			for o := data; o < end; {
				id, d, e, ok := elem(o)
				if !ok || e < 0 {
					break
				}
				if id == 0x2AD7B1 {
					scale = num(d, e)
				}
				o = e
			}
		case 0x1F43B675: // Cluster, die Zeitmarke steht ganz vorn
			for j, o := 0, data; j < 4; j++ {
				id, d, e, ok := elem(o)
				if !ok || e < 0 {
					break
				}
				if id == 0xE7 {
					seen = true
					if scale > 0 && num(d, e) >= int64(at)/scale {
						return off
					}
					break
				}
				o = e
			}
		}
		if end < 0 {
			return 0
		}
		off = end
	}
	if seen && off >= segEnd {
		return size
	}
	return 0
}

// aviOffsetAt zählt im Index (idx1) die Bilder der Videospur bis at.
func aviOffsetAt(r io.ReaderAt, size int64, at time.Duration) int64 {
	le := binary.LittleEndian
	var (
		b            [12]byte
		stream       = -1
		scale, rate  uint32
		movi, idx, n int64
	)
	for i, off := 0, int64(12); i < 100 && off+12 <= size && idx == 0; i++ {
		if _, err := r.ReadAt(b[:], off); err != nil {
			return 0
		}
		l := int64(le.Uint32(b[4:]))
		switch {
		case string(b[:4]) == "LIST" && string(b[8:]) == "hdrl":
			if l < 4 || l > 4<<20 || off+8+l > size {
				return 0
			}
			h := make([]byte, l-4)
			if _, err := r.ReadAt(h, off+12); err != nil {
				return 0
			}
			riffEach(h, func(id string, d []byte) {
				if id != "LIST" || len(d) < 4 || string(d[:4]) != "strl" || scale != 0 {
					return
				}
				stream++
				riffEach(d[4:], func(id string, s []byte) {
					if id == "strh" && len(s) >= 28 && string(s[:4]) == "vids" {
						scale, rate = le.Uint32(s[20:]), le.Uint32(s[24:])
					}
				})
			})
		case string(b[:4]) == "LIST" && string(b[8:]) == "movi":
			movi = off + 8
		case string(b[:4]) == "idx1":
			idx, n = off+8, min(l, size-off-8)/16
		case string(b[:4]) == "RIFF":
			return 0
		}
		off += 8 + l + l&1
	}
	if scale == 0 || rate == 0 || movi == 0 || idx == 0 || n == 0 || stream > 99 {
		return 0
	}
	fps := float64(rate) / float64(scale)
	if fps < 1 || fps > 1000 {
		return 0
	}
	want, frames, far := int64(at.Seconds()*fps), int64(0), int64(0)
	base := int64(-1)
	s0, s1 := byte('0'+stream/10), byte('0'+stream%10)
	buf := make([]byte, 16*4096)
	for i := int64(0); i < n; {
		k := min(n-i, 4096)
		if _, err := r.ReadAt(buf[:k*16], idx+i*16); err != nil {
			return 0
		}
		for e := buf[:k*16]; len(e) > 0; e = e[16:] {
			o := int64(le.Uint32(e[8:]))
			if base < 0 { // Angaben ab "movi" oder ab Dateianfang?
				for _, x := range []int64{movi, 0} {
					if _, err := r.ReadAt(b[:4], x+o); err == nil && string(b[:4]) == string(e[:4]) {
						base = x
						break
					}
				}
				if base < 0 {
					return 0
				}
			}
			far = max(far, base+o)
			if e[0] == s0 && e[1] == s1 && e[2] == 'd' && (e[3] == 'c' || e[3] == 'b') {
				if frames == want {
					return far
				}
				frames++
			}
		}
		i += k
	}
	if frames > 0 && idx+n*16 >= size-1<<20 { // Film ist kürzer als at
		return size
	}
	return 0
}

func riffEach(b []byte, f func(id string, data []byte)) {
	for len(b) >= 8 {
		l := int64(binary.LittleEndian.Uint32(b[4:]))
		if l > int64(len(b)-8) {
			return
		}
		f(string(b[:4]), b[8:8+l])
		b = b[min(8+l+l&1, int64(len(b))):]
	}
}

// mp4OffsetAt rechnet über die Tabellen der Videospur Zeit in Dateiposition um.
func mp4OffsetAt(r io.ReaderAt, size int64, at time.Duration) int64 {
	be := binary.BigEndian
	var moov []byte
	for i, off := 0, int64(0); i < 200 && off+8 <= size && moov == nil; i++ {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], off); err != nil {
			return 0
		}
		l, hl := int64(be.Uint32(h[:4])), int64(8)
		if l == 1 {
			if _, err := r.ReadAt(h[8:], off+8); err != nil {
				return 0
			}
			l, hl = int64(be.Uint64(h[8:])), 16
		} else if l == 0 {
			l = size - off
		}
		if l < hl || l > size-off {
			return 0
		}
		if string(h[4:8]) == "moov" {
			if l > 64<<20 {
				return 0
			}
			moov = make([]byte, l-hl)
			if _, err := r.ReadAt(moov, off+hl); err != nil {
				return 0
			}
		}
		off += l
	}
	res := int64(0)
	boxEach(moov, func(id string, trak []byte) {
		if id != "trak" || res != 0 {
			return
		}
		t := map[string][]byte{}
		var walk func(b []byte)
		walk = func(b []byte) {
			boxEach(b, func(id string, d []byte) {
				if id == "mdia" || id == "minf" || id == "stbl" {
					walk(d)
				} else {
					t[id] = d
				}
			})
		}
		walk(trak)
		if h := t["hdlr"]; len(h) >= 12 && string(h[8:12]) == "vide" {
			res = mp4Track(t, size, at)
		}
	})
	return res
}

func mp4Track(t map[string][]byte, size int64, at time.Duration) int64 {
	be := binary.BigEndian
	// table prüft Länge und liefert die Einträge hinter dem Kopf.
	table := func(b []byte, head, width int) ([]byte, int) {
		if len(b) < head {
			return nil, 0
		}
		n := int(be.Uint32(b[head-4:]))
		if n > (len(b)-head)/width {
			return nil, 0
		}
		return b[head:], n
	}
	mdhd := t["mdhd"]
	p := 12
	if len(mdhd) > 0 && mdhd[0] == 1 {
		p = 20
	}
	if len(mdhd) < p+4 {
		return 0
	}
	ts := int64(be.Uint32(mdhd[p:]))
	want := int64(at.Seconds() * float64(ts))
	stts, n := table(t["stts"], 8, 8)
	if ts == 0 || n == 0 {
		return 0
	}
	sample, now, found := int64(0), int64(0), false
	for i := range n {
		c, d := int64(be.Uint32(stts[i*8:])), int64(be.Uint32(stts[i*8+4:]))
		if d > 0 && now+c*d > want {
			sample += (want - now) / d
			found = true
			break
		}
		now += c * d
		sample += c
	}
	if !found {
		return size // Film ist kürzer als at
	}
	stsc, sn := table(t["stsc"], 8, 12)
	w, tab := 4, t["stco"]
	if tab == nil {
		w, tab = 8, t["co64"]
	}
	stco, cn := table(tab, 8, w)
	if sn == 0 || cn == 0 {
		return 0
	}
	far, first, e := int64(0), int64(0), 0
	for c := range cn {
		for e+1 < sn && int(be.Uint32(stsc[(e+1)*12:])) <= c+1 {
			e++
		}
		o := int64(0)
		if w == 4 {
			o = int64(be.Uint32(stco[c*4:]))
		} else {
			o = int64(be.Uint64(stco[c*8:]))
		}
		far = max(far, o)
		per := int64(be.Uint32(stsc[e*12+4:]))
		if sample >= first+per {
			first += per
			continue
		}
		// Innerhalb des Stücks die Bilder davor dazuzählen.
		stsz := t["stsz"]
		if len(stsz) < 12 {
			return 0
		}
		if fix := int64(be.Uint32(stsz[4:])); fix > 0 {
			return max(far, o+(sample-first)*fix)
		}
		sizes, zn := table(stsz, 12, 4)
		if sample > int64(zn) {
			return 0
		}
		for i := first; i < sample; i++ {
			o += int64(be.Uint32(sizes[i*4:]))
		}
		return max(far, o)
	}
	return 0
}

func boxEach(b []byte, f func(id string, data []byte)) {
	for len(b) >= 8 {
		l, hl := uint64(binary.BigEndian.Uint32(b)), uint64(8)
		if l == 1 && len(b) >= 16 {
			l, hl = binary.BigEndian.Uint64(b[8:]), 16
		} else if l == 0 {
			l = uint64(len(b))
		}
		if l < hl || l > uint64(len(b)) {
			return
		}
		f(string(b[4:8]), b[hl:l])
		b = b[l:]
	}
}
