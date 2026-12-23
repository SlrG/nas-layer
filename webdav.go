package main

import (
	"context"
	"crypto/subtle"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"golang.org/x/net/webdav"
)

// WebDAV nur zum Lesen, gedacht für Kodi. Per SMB bricht Kodi einen Film nach
// 20 s ohne Daten ab (fest eingebaut, FileCache.cpp und DVDDemuxFFmpeg.cpp).
// Per HTTP wartet es beim Springen, bis Daten kommen.

type davFS struct{ root string }

type davFile struct{ *os.File }

type davInfo struct{ fs.FileInfo }

var davTypes = map[string]string{
	".mkv": "video/x-matroska", ".mp4": "video/mp4", ".m4v": "video/mp4", ".avi": "video/x-msvideo",
	".ts": "video/mp2t", ".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".webm": "video/webm",
	".wmv": "video/x-ms-wmv", ".mov": "video/quicktime", ".ogm": "video/ogg", ".flv": "video/x-flv",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".nfo": "text/xml", ".srt": "text/plain",
}

// davType rät den Typ nur am Namen, damit Auflisten keine Dateien öffnet.
func davType(name string) string {
	if t := davTypes[strings.ToLower(path.Ext(name))]; t != "" {
		return t
	}
	return "application/octet-stream"
}

func (i davInfo) ContentType(context.Context) (string, error) { return davType(i.Name()), nil }

func (f davFile) Stat() (fs.FileInfo, error) {
	st, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return davInfo{st}, nil
}

func (f davFile) Write([]byte) (int, error) { return 0, fs.ErrPermission }

func (d davFS) path(name string) string { return path.Join(d.root, path.Clean("/"+name)) }

func (d davFS) Mkdir(context.Context, string, os.FileMode) error { return fs.ErrPermission }
func (d davFS) RemoveAll(context.Context, string) error          { return fs.ErrPermission }
func (d davFS) Rename(context.Context, string, string) error     { return fs.ErrPermission }

func (d davFS) OpenFile(_ context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag != os.O_RDONLY {
		return nil, fs.ErrPermission
	}
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}
	return davFile{f}, nil
}

func (d davFS) Stat(_ context.Context, name string) (fs.FileInfo, error) {
	st, err := os.Stat(d.path(name))
	if err != nil {
		return nil, err
	}
	return davInfo{st}, nil
}

// DAVHandler gibt root frei. Ohne user ist kein Passwort nötig.
func DAVHandler(root, user, pass string) http.Handler {
	h := &webdav.Handler{FileSystem: davFS{root}, LockSystem: webdav.NewMemLS()}
	eq := func(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user != "" {
			u, p, _ := r.BasicAuth()
			if okU, okP := eq(u, user), eq(p, pass); !okU || !okP {
				w.Header().Set("WWW-Authenticate", `Basic realm="nas-layer", charset="UTF-8"`)
				http.Error(w, "Anmeldung nötig", http.StatusUnauthorized)
				return
			}
		}
		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
			w.Header().Set("DAV", "1")
			return
		case http.MethodGet, http.MethodHead:
			w.Header().Set("Content-Type", davType(r.URL.Path))
		case "PROPFIND":
			if dp := r.Header.Get("Depth"); dp != "0" && dp != "1" { // nicht den ganzen Baum auf einmal
				http.Error(w, "nur Depth 0 oder 1", http.StatusForbidden)
				return
			}
		default:
			w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
			http.Error(w, "nur lesend", http.StatusMethodNotAllowed)
			return
		}
		h.ServeHTTP(w, r)
	})
}
