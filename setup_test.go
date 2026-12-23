package main

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestSetup(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "nas-layer.json")
	gut := map[string]string{"host": "nas.example", "share": "video", "mac": "02:00:00:00:00:01", "name": `Großes "NAS"`,
		"user": "leser", "password": ` ge"heim\$x `, "cache_dir": "/ssd/nas-cache", "limit_gb": "1500,5", "dav_user": "kodi", "dav_password": "dav"}
	run := func(neu map[string]string) error {
		m := maps.Clone(gut)
		maps.Copy(m, neu)
		return Setup(f, func(k string) string { return m[k[len("wizard_"):]] })
	}
	for _, x := range []map[string]string{{"host": ""}, {"cache_dir": "ssd"}, {"limit_gb": "viel"}, {"limit_gb": "NaN"},
		{"password": ""}, {"password": "a\nusername=x"}, {"mac": "unsinn"}} {
		if err := run(x); err == nil {
			t.Errorf("%v angenommen", x)
		}
		if _, err := os.Stat(f); err == nil {
			t.Fatalf("%v: trotzdem geschrieben", x)
		}
	}
	if err := run(nil); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(f)
	if err != nil || c.SourceName != gut["name"] || c.LimitGB != 1500.5 || c.Cache != "/ssd/nas-cache/cache" || c.DAVListen != ":8098" {
		t.Errorf("%+v %v", c, err)
	}
	if u, p, err := readCredentials(c.SMB.Credentials); u != "leser" || p != gut["password"] || err != nil {
		t.Errorf("%q %q %v", u, p, err)
	}
	vor, _ := os.ReadFile(f)
	if err := run(map[string]string{"host": "anders"}); err != nil {
		t.Fatal(err)
	}
	if nach, _ := os.ReadFile(f); string(nach) != string(vor) {
		t.Error("vorhandene Einstellungen überschrieben")
	}
}
