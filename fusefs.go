package main

import (
	"context"
	"errors"
	"hash/fnv"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// node ist ein Ordner oder eine Datei im Mount. Es gibt keine Methoden zum
// Schreiben, Löschen oder Umbenennen, zusätzlich wird mit "ro" eingebunden.
type node struct {
	fs.Inode
	m    *Manager
	path string
}

var (
	_ fs.NodeLookuper  = (*node)(nil)
	_ fs.NodeReaddirer = (*node)(nil)
	_ fs.NodeGetattrer = (*node)(nil)
	_ fs.NodeOpener    = (*node)(nil)
	_ fs.NodeStatfser  = (*node)(nil)
)

func stable(p string, dir bool) fs.StableAttr {
	h := fnv.New64a()
	h.Write([]byte(p))
	a := fs.StableAttr{Mode: syscall.S_IFREG, Ino: h.Sum64() &^ 1}
	if dir {
		a.Mode, a.Ino = syscall.S_IFDIR, a.Ino|1
	}
	if a.Ino < 2 {
		a.Ino += 2
	}
	return a
}

func (m *Manager) find(p string) (fi FileInfo, f *file, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if f = m.files[p]; f != nil {
		return f.info(), f, true
	}
	if _, ok = m.dirs[p]; ok {
		fi = m.infos[p]
		fi.Dir = true
	}
	return fi, nil, ok
}

func fillAttr(fi FileInfo, a *fuse.Attr) {
	a.Mode, a.Nlink = syscall.S_IFREG|0o444, 1 // Samba hält Dateien mit 0 für gelöscht
	if fi.Dir {
		a.Mode, a.Nlink = syscall.S_IFDIR|0o555, 2
	} else {
		a.Size, a.Blocks = uint64(fi.Size), uint64(fi.Size+511)/512
	}
	t := time.Unix(0, fi.MTime)
	a.SetTimes(&t, &t, &t)
}

func join(d, n string) string {
	if d == "" {
		return n
	}
	return d + "/" + n
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p := join(n.path, name)
	fi, _, ok := n.m.find(p)
	if !ok {
		return nil, syscall.ENOENT
	}
	fillAttr(fi, &out.Attr)
	return n.NewInode(ctx, &node{m: n.m, path: p}, stable(p, fi.Dir)), 0
}

func (n *node) Getattr(ctx context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fi, _, ok := n.m.find(n.path)
	if !ok {
		return syscall.ENOENT
	}
	fillAttr(fi, &out.Attr)
	return 0
}

func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	n.m.mu.RLock()
	defer n.m.mu.RUnlock()
	names, ok := n.m.dirs[n.path]
	if !ok {
		return nil, syscall.ENOENT
	}
	out := make([]fuse.DirEntry, 0, len(names))
	for _, x := range names {
		p := join(n.path, x)
		s := stable(p, n.m.files[p] == nil)
		out = append(out, fuse.DirEntry{Name: x, Mode: s.Mode, Ino: s.Ino})
	}
	return fs.NewListDirStream(out), 0
}

func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	out.Bsize, out.NameLen = uint32(blockSize), 255
	out.Blocks = uint64(n.m.limit / blockSize)
	return 0
}

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	_, f, _ := n.m.find(n.path)
	if f == nil {
		return nil, 0, syscall.ENOENT
	}
	if err := n.m.st.acquire(f); err != nil {
		return nil, 0, errno(err)
	}
	f.mu.Lock()
	f.handles++
	f.mu.Unlock()
	return &handle{n.m, f}, 0, 0
}

type handle struct {
	m *Manager
	f *file
}

var (
	_ fs.FileReader   = (*handle)(nil)
	_ fs.FileReleaser = (*handle)(nil)
)

func (h *handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	c, cancel := context.WithTimeout(ctx, dur(h.m.cfg.WakeTimeoutSecs))
	defer cancel()
	size := h.f.e.Size
	if off >= size {
		return fuse.ReadResultData(nil), 0
	}
	n := min(int64(len(dest)), size-off)
	h.m.noteRead(h.f, off, n)
	h.f.mu.Lock()
	miss := h.f.missing(off/blockSize, blocks(off+n))
	h.f.mu.Unlock()
	if miss {
		defer h.m.beginWait()()
	}
	got, err := h.m.readAt(c, h.f, dest, off, true, time.Now())
	if err != nil {
		return nil, errno(err)
	}
	return fuse.ReadResultData(dest[:got]), 0
}

func (h *handle) Release(ctx context.Context) syscall.Errno {
	h.f.mu.Lock()
	h.f.handles--
	h.f.mu.Unlock()
	h.m.st.release(h.f)
	return 0
}

func errno(err error) syscall.Errno {
	switch {
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	case errors.Is(err, ErrChanged):
		return syscall.ESTALE
	}
	return syscall.EIO
}

func Mount(m *Manager, dir string) (*fuse.Server, error) {
	sec := time.Second
	return fs.Mount(dir, &node{m: m}, &fs.Options{
		AttrTimeout: &sec, EntryTimeout: &sec,
		UID: uint32(syscall.Getuid()), GID: uint32(syscall.Getgid()),
		MountOptions: fuse.MountOptions{
			FsName: "nas-layer", Name: "nas-layer", Options: []string{"ro"},
			MaxBackground: 128, MaxReadAhead: int(MB),
		},
	})
}
