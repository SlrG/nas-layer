package main

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// node ist ein Ordner oder eine Datei im Mount. Das normale Laufwerk wird mit
// "ro" eingebunden. Schreiben geht nur mit rw und nur über Neu: Was auf dem NAS
// liegt, lässt sich auch dort nicht ändern, nur umbenennen und löschen (Renamer).
type node struct {
	fs.Inode
	m  *Manager
	rw bool
	f  *file // liegt auf dem NAS: kennt seinen Namen selbst
	at *atomic.Pointer[string]
}

// newNode: Der FUSE-Teil behält für eine Datei oft den ersten Knoten. Deshalb
// teilen sich alle Knoten einer Datei den Pfad, der sich beim Umbenennen ändert.
func newNode(m *Manager, e entry, rw bool) *node {
	n := &node{m: m, rw: rw, f: e.f}
	if e.ino != 0 {
		n.at = m.neu.pathOf(e.ino)
	} else {
		n.at = &atomic.Pointer[string]{}
	}
	n.at.Store(&e.Path)
	return n
}

func (n *node) path() string {
	if n.f != nil {
		return n.f.info().Path
	}
	return *n.at.Load()
}

var (
	_ fs.NodeLookuper  = (*node)(nil)
	_ fs.NodeReaddirer = (*node)(nil)
	_ fs.NodeGetattrer = (*node)(nil)
	_ fs.NodeOpener    = (*node)(nil)
	_ fs.NodeStatfser  = (*node)(nil)
	_ fs.NodeCreater   = (*node)(nil)
	_ fs.NodeMkdirer   = (*node)(nil)
	_ fs.NodeRenamer   = (*node)(nil)
	_ fs.NodeUnlinker  = (*node)(nil)
	_ fs.NodeRmdirer   = (*node)(nil)
	_ fs.NodeSetattrer = (*node)(nil)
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

func (e *entry) stable() fs.StableAttr {
	a := stable(e.Path, e.Dir)
	if e.f != nil { // gehört zur Datei, nicht zum Namen: Der kann an eine andere gehen
		a = stable(e.f.e.ID, false)
	}
	if e.ino != 0 { // Neues behält seine Nummer beim Umbenennen
		a.Ino, a.Gen = e.ino, 1
	}
	return a
}

func (n *node) attr(e entry, a *fuse.Attr) {
	fillAttr(e.FileInfo, a)
	if n.rw && n.m.neu.covers(e.Path) { // sonst hielte Samba Vorhandenes für schreibgeschützt und unlöschbar
		a.Mode |= 0o222
	}
}

func (n *node) child(ctx context.Context, e entry, out *fuse.EntryOut) *fs.Inode {
	n.attr(e, &out.Attr)
	return n.NewInode(ctx, newNode(n.m, e, n.rw), e.stable())
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	e, ok := n.m.look(join(n.path(), name))
	if !ok {
		return nil, syscall.ENOENT
	}
	return n.child(ctx, e, out), 0
}

func (n *node) Getattr(ctx context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	e, ok := n.m.look(n.path())
	if !ok {
		return syscall.ENOENT
	}
	n.attr(e, &out.Attr)
	return 0
}

func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	d := n.path()
	names, ok := n.m.names(d)
	if !ok {
		return nil, syscall.ENOENT
	}
	out := make([]fuse.DirEntry, 0, len(names))
	for _, x := range names {
		if e, ok := n.m.look(join(d, x)); ok {
			s := e.stable()
			out = append(out, fuse.DirEntry{Name: x, Mode: s.Mode, Ino: s.Ino})
		}
	}
	return fs.NewListDirStream(out), 0
}

func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	if n.rw { // Programme fragen vor dem Kopieren nach freiem Platz
		var s syscall.Statfs_t
		if err := syscall.Statfs(n.m.neu.dir, &s); err != nil {
			return fs.ToErrno(err)
		}
		out.FromStatfsT(&s)
		return 0
	}
	out.Bsize, out.NameLen = uint32(blockSize), 255
	out.Blocks = uint64(n.m.limit / blockSize)
	return 0
}

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	write := flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0
	if write && !n.rw {
		return nil, 0, syscall.EROFS
	}
	for range 3 { // zwischen Nachsehen und Öffnen kann Neues zu Bekanntem werden
		p := n.path()
		e, ok := n.m.look(p)
		if !ok {
			return nil, 0, syscall.ENOENT
		}
		if e.ino != 0 {
			h, err := n.m.neu.open(p, write)
			if errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, 0, fs.ToErrno(err)
			}
			return h, 0, 0
		}
		if write {
			return nil, 0, syscall.EROFS
		}
		if e.f == nil {
			return nil, 0, syscall.ENOENT
		}
		if err := n.m.st.acquire(e.f); err != nil {
			return nil, 0, errno(err)
		}
		e.f.mu.Lock()
		e.f.handles++
		e.f.mu.Unlock()
		return &handle{n.m, e.f}, 0, 0
	}
	return nil, 0, syscall.EIO
}

func (n *node) Create(ctx context.Context, name string, flags, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	if !n.rw {
		return nil, nil, 0, syscall.EROFS
	}
	p := join(n.path(), name)
	h, err := n.m.neu.create(p)
	if err != nil {
		return nil, nil, 0, fs.ToErrno(err)
	}
	e, ok := n.m.look(p)
	if !ok {
		h.Release(ctx)
		return nil, nil, 0, syscall.EIO
	}
	return n.child(ctx, e, out), h, 0, 0
}

func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if !n.rw {
		return nil, syscall.EROFS
	}
	p := join(n.path(), name)
	if err := n.m.neu.mkdir(p); err != nil {
		return nil, fs.ToErrno(err)
	}
	e, ok := n.m.look(p)
	if !ok {
		return nil, syscall.EIO
	}
	return n.child(ctx, e, out), 0
}

// Unlink: nur auf dem beschreibbaren Laufwerk und nur, was ein Programm löschen will.
func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	if !n.rw {
		return syscall.EROFS
	}
	return fs.ToErrno(n.m.neu.unlink(join(n.path(), name)))
}

func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	if !n.rw {
		return syscall.EROFS
	}
	return fs.ToErrno(n.m.neu.rmdir(join(n.path(), name)))
}

func (n *node) Rename(ctx context.Context, name string, parent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	const noReplace = 1
	to, ok := parent.(*node)
	if !n.rw || !ok {
		return syscall.EROFS
	}
	if flags&^noReplace != 0 {
		return syscall.EINVAL
	}
	old, p := join(n.path(), name), join(to.path(), newName)
	if err := n.m.neu.rename(old, p); err != nil {
		return fs.ToErrno(err)
	}
	if c := n.GetChild(name); c != nil {
		moved(c, p)
	}
	return 0
}

// moved trägt den neuen Pfad bei allem ein, was der Kernel schon kennt.
func moved(c *fs.Inode, p string) {
	if x, ok := c.Operations().(*node); ok {
		x.at.Store(&p)
	}
	for name, k := range c.Children() {
		moved(k, join(p, name))
	}
}

func (n *node) Setattr(ctx context.Context, h fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if !n.rw {
		return syscall.EROFS
	}
	var size *uint64
	var mt *time.Time
	if s, ok := in.GetSize(); ok {
		size = &s
	}
	if t, ok := in.GetMTime(); ok {
		mt = &t
	}
	if err := n.m.neu.setattr(n.path(), size, mt); err != nil {
		return fs.ToErrno(err)
	}
	return n.Getattr(ctx, h, out)
}

// newHandle ist eine offene Datei, die es noch nicht auf dem NAS gibt.
type newHandle struct {
	u   *Neu
	f   *os.File
	ino uint64 // gesetzt: zum Schreiben offen
}

var (
	_ fs.FileReader   = (*newHandle)(nil)
	_ fs.FileWriter   = (*newHandle)(nil)
	_ fs.FileFsyncer  = (*newHandle)(nil)
	_ fs.FileReleaser = (*newHandle)(nil)
)

func (h *newHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	k, err := h.f.ReadAt(dest, off)
	if err != nil && err != io.EOF {
		return nil, fs.ToErrno(err)
	}
	return fuse.ReadResultData(dest[:k]), 0
}

func (h *newHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if h.ino == 0 {
		return 0, syscall.EBADF
	}
	k, err := h.f.WriteAt(data, off)
	return uint32(k), fs.ToErrno(err)
}

func (h *newHandle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	return fs.ToErrno(h.f.Sync())
}

func (h *newHandle) Release(ctx context.Context) syscall.Errno {
	err := h.f.Close()
	if h.ino != 0 {
		h.u.mu.Lock()
		if h.u.writers[h.ino]--; h.u.writers[h.ino] == 0 {
			delete(h.u.writers, h.ino)
		}
		h.u.mu.Unlock()
	}
	return fs.ToErrno(err)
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

// Mount bindet das normale, schreibgeschützte Laufwerk ein.
func Mount(m *Manager, dir string) (*fuse.Server, error) { return mount(m, dir, false) }

// MountWrite bindet das Laufwerk ein, auf dem Neues entstehen darf.
func MountWrite(m *Manager, dir string) (*fuse.Server, error) { return mount(m, dir, true) }

func mount(m *Manager, dir string, rw bool) (*fuse.Server, error) {
	sec := time.Second
	o := fuse.MountOptions{FsName: "nas-layer", Name: "nas-layer", MaxBackground: 128, MaxReadAhead: int(MB), AllowOther: m.cfg.AllowOther}
	if rw {
		if m.neu == nil {
			return nil, errors.New("write ist nicht eingerichtet")
		}
	} else {
		o.Options = []string{"ro"}
	}
	return fs.Mount(dir, newNode(m, entry{FileInfo: FileInfo{Dir: true}}, rw), &fs.Options{
		AttrTimeout: &sec, EntryTimeout: &sec,
		UID: uint32(syscall.Getuid()), GID: uint32(syscall.Getgid()),
		MountOptions: o,
	})
}
