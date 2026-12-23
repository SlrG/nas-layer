package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"time"
)

// mediaDuration liest die Laufzeit aus dem Kopf von MKV, AVI oder MP4.
// 0 bedeutet: unbekannt, dann gilt die Ersatzregel in headBytes.
func mediaDuration(r io.ReaderAt, size int64) time.Duration {
	var h [12]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return 0
	}
	switch {
	case binary.BigEndian.Uint32(h[:4]) == 0x1A45DFA3:
		return mkvDuration(r, size)
	case string(h[:4]) == "RIFF" && string(h[8:12]) == "AVI ":
		return aviDuration(r, size)
	case string(h[4:8]) == "ftyp":
		return mp4Duration(r, 0, size, 0)
	}
	return 0
}

func secs(f float64) time.Duration {
	if math.IsNaN(f) || f <= 0 || f > 48*3600 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

func vint(r io.ReaderAt, off int64, keep bool) (v uint64, n int64, ok bool) {
	var b [8]byte
	if _, err := r.ReadAt(b[:1], off); err != nil || b[0] == 0 {
		return 0, 0, false
	}
	n = 1
	for m := byte(0x80); b[0]&m == 0; m >>= 1 {
		n++
	}
	if n > 1 {
		if _, err := r.ReadAt(b[1:n], off+1); err != nil {
			return 0, 0, false
		}
	}
	unknown := true
	for i := int64(0); i < n; i++ {
		c := b[i]
		if i == 0 {
			mask := byte(0xFF >> uint(n))
			if c&mask != mask {
				unknown = false
			}
			if !keep {
				c &= mask
			}
		} else if c != 0xFF {
			unknown = false
		}
		v = v<<8 | uint64(c)
	}
	if unknown && !keep {
		v = math.MaxInt64
	}
	return v, n, true
}

func mkvDuration(r io.ReaderAt, size int64) time.Duration {
	off, end := int64(0), size
	scale, dur := 1e6, 0.0
	for i := 0; i < 400 && off < end; i++ {
		id, n, ok := vint(r, off, true)
		if !ok {
			return 0
		}
		l, m, ok := vint(r, off+n, false)
		if !ok {
			return 0
		}
		data := off + n + m
		switch id {
		case 0x18538067: // Segment: hinein
			off = data
			continue
		case 0x1549A966: // Info: hinein, danach Schluss
			off, end = data, min(size, data+int64(min(l, 1<<20)))
			continue
		case 0x1F43B675: // Cluster: Info kam nicht
			return 0
		case 0x2AD7B1, 0x4489:
			if l == 0 || l > 8 {
				return 0
			}
			b := make([]byte, l)
			if _, err := r.ReadAt(b, data); err != nil {
				return 0
			}
			if id == 0x2AD7B1 {
				var v uint64
				for _, c := range b {
					v = v<<8 | uint64(c)
				}
				scale = float64(v)
			} else if l == 4 {
				dur = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
			} else if l == 8 {
				dur = math.Float64frombits(binary.BigEndian.Uint64(b))
			}
		}
		if l > uint64(size) {
			return 0
		}
		off = data + int64(l)
	}
	return secs(dur * scale / 1e9)
}

func aviDuration(r io.ReaderAt, size int64) time.Duration {
	// RIFF(12) LIST(8) hdrl(4) avih(8) Daten
	var b [56]byte
	if _, err := r.ReadAt(b[:], 12); err != nil || string(b[8:16]) != "hdrlavih" {
		return 0
	}
	us, frames := binary.LittleEndian.Uint32(b[20:]), binary.LittleEndian.Uint32(b[36:])
	return secs(float64(us) * float64(frames) / 1e6)
}

func mp4Duration(r io.ReaderAt, off, end int64, depth int) time.Duration {
	for i := 0; i < 200 && off+8 <= end; i++ {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], off); err != nil {
			return 0
		}
		l, hl := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		if l == 1 {
			if _, err := r.ReadAt(h[8:], off+8); err != nil {
				return 0
			}
			l, hl = int64(binary.BigEndian.Uint64(h[8:])), 16
		} else if l == 0 {
			l = end - off
		}
		if l < hl || l > end-off {
			return 0
		}
		switch t := string(h[4:8]); {
		case t == "moov" && depth == 0:
			return mp4Duration(r, off+hl, off+l, 1)
		case t == "mvhd" && depth == 1:
			var b [32]byte
			if _, err := r.ReadAt(b[:], off+hl); err != nil {
				return 0
			}
			var ts, d float64
			if b[0] == 1 {
				ts, d = float64(binary.BigEndian.Uint32(b[20:])), float64(binary.BigEndian.Uint64(b[24:]))
			} else {
				ts, d = float64(binary.BigEndian.Uint32(b[12:])), float64(binary.BigEndian.Uint32(b[16:]))
			}
			if ts == 0 {
				return 0
			}
			return secs(d / ts)
		}
		off += l
	}
	return 0
}

// mkvOffsetAt liest aus dem Inhaltsverzeichnis (Cues) einer MKV-Datei, bis zu
// welchem Byte die Daten für die Zeit at reichen. 0 = nicht feststellbar.
// Der Durchschnitt taugt dafür nicht: Vorspänne brauchen oft das Doppelte.
func mkvOffsetAt(r io.ReaderAt, size int64, at time.Duration) int64 {
	elem := func(off int64) (id uint64, data, end int64, ok bool) {
		id, n, ok := vint(r, off, true)
		if !ok {
			return 0, 0, 0, false
		}
		l, m, ok := vint(r, off+n, false)
		if !ok {
			return 0, 0, 0, false
		}
		data = off + n + m
		if l > uint64(size-min(data, size)) {
			return id, data, size, true // offene Länge oder abgeschnitten
		}
		return id, data, data + int64(l), true
	}
	num := func(data, end int64) (v int64) {
		if end-data > 8 || end <= data {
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
	id, _, off, ok := elem(0)
	if !ok || id != 0x1A45DFA3 {
		return 0
	}
	id, seg, segEnd, ok := elem(off)
	if !ok || id != 0x18538067 {
		return 0
	}
	scale, cues := int64(1e6), int64(0)
	for i, off := 0, seg; i < 400 && off < segEnd; i++ {
		id, data, end, ok := elem(off)
		if !ok || id == 0x1F43B675 {
			break
		}
		switch id {
		case 0x1C53BB6B:
			cues = off
		case 0x1549A966: // Info
			for o := data; o < end; {
				id, d, e, ok := elem(o)
				if !ok {
					break
				}
				if id == 0x2AD7B1 {
					scale = num(d, e)
				}
				o = e
			}
		case 0x114D9B74: // SeekHead: wo steht was
			for o := data; o < end; {
				_, d, e, ok := elem(o)
				if !ok {
					break
				}
				var what, pos int64
				for q := d; q < e; {
					id, d, e, ok := elem(q)
					if !ok {
						break
					}
					if id == 0x53AB {
						what = num(d, e)
					} else if id == 0x53AC {
						pos = num(d, e)
					}
					q = e
				}
				if what == 0x1C53BB6B && cues == 0 {
					cues = seg + pos
				}
				o = e
			}
		}
		off = end
	}
	if cues <= 0 || cues >= size || scale <= 0 {
		return 0
	}
	id, data, end, ok := elem(cues)
	if !ok || id != 0x1C53BB6B || end-data > 32<<20 {
		return 0
	}
	// Am Stück einlesen, das Verzeichnis hat tausende kleine Einträge.
	buf := make([]byte, end-data)
	if _, err := r.ReadAt(buf, data); err != nil {
		return 0
	}
	r, size = bytes.NewReader(buf), int64(len(buf))
	want, best, pos := int64(at)/scale, int64(math.MaxInt64), int64(0)
	for o := int64(0); o < size; {
		id, d, e, ok := elem(o)
		if !ok {
			break
		}
		if id == 0xBB { // CuePoint
			t, p := int64(-1), int64(0)
			for q := d; q < e; {
				id, d, e, ok := elem(q)
				if !ok {
					break
				}
				switch id {
				case 0xB3:
					t = num(d, e)
				case 0xB7:
					for x := d; x < e; {
						id, d, e, ok := elem(x)
						if !ok {
							break
						}
						if id == 0xF1 {
							p = max(p, num(d, e))
						}
						x = e
					}
				}
				q = e
			}
			if p > 0 && t >= want && (t < best || t == best && p > pos) {
				best, pos = t, p
			}
		}
		o = e
	}
	if pos == 0 {
		return 0
	}
	return seg + pos
}
