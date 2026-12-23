package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Setup schreibt eine erste Konfiguration aus den Antworten des
// Installationsassistenten (Umgebungsvariablen wizard_*). Vorhandenes bleibt.
func Setup(file string, env func(string) string) error {
	if _, err := os.Lstat(file); err == nil {
		return nil // Aktualisierung oder Neuinstallation mit alten Einstellungen
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	get := func(k string) string { return strings.TrimSpace(env("wizard_" + k)) }
	cred := func(name, user, pass string) (string, error) {
		if strings.ContainsAny(user+pass, "\r\n") {
			return "", errors.New("Benutzer und Passwort dürfen keinen Zeilenumbruch enthalten")
		}
		p := filepath.Join(dir, name)
		os.Remove(p) // Rest eines abgebrochenen Einrichtens, sonst blieben alte Rechte
		return p, os.WriteFile(p, []byte("username="+user+"\npassword="+pass+"\n"), 0o600)
	}
	smb := map[string]any{"host": get("host"), "share": get("share"), "mac": get("mac")}
	c := map[string]any{"source_name": get("name"), "smb": smb, "mount": filepath.Join(dir, "mnt"),
		"cache": "", "listen": "127.0.0.1:8097", "notice_listen": ":8095"}
	if get("name") == "" {
		c["source_name"] = "NAS"
	}
	if d := get("cache_dir"); filepath.IsAbs(d) {
		c["cache"] = filepath.Join(d, "cache")
	} else {
		return errors.New("Der Cache-Ordner muss mit / beginnen")
	}
	l, err := strconv.ParseFloat(strings.ReplaceAll(get("limit_gb"), ",", "."), 64)
	if err != nil || !(l > 0 && l < 1e6) {
		return fmt.Errorf("Obergrenze %q ist keine Zahl größer als 0", get("limit_gb"))
	}
	c["limit_gb"] = l
	if get("user") == "" || env("wizard_password") == "" {
		return errors.New("Benutzer und Passwort für das große NAS fehlen")
	}
	if smb["credentials"], err = cred("nas.cred", get("user"), env("wizard_password")); err != nil {
		return err
	}
	if u, p := get("dav_user"), env("wizard_dav_password"); u != "" && p != "" { // ohne Passwort kein WebDAV
		if c["dav_credentials"], err = cred("dav.cred", u, p); err != nil {
			return err
		}
		c["dav_listen"] = ":8098"
	}
	if err := os.MkdirAll(filepath.Join(dir, "mnt"), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + ".neu"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	got, err := LoadConfig(tmp)
	if err == nil {
		_, err = NewSMBBackend(got.SMB) // prüft auch die MAC-Adresse
	}
	if err != nil {
		os.Remove(tmp)
		return errors.New(strings.ReplaceAll(err.Error(), tmp+": ", ""))
	}
	return os.Rename(tmp, file)
}
