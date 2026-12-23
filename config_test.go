package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKonfiguration(t *testing.T) {
	for _, p := range []string{"nas-layer.example.json", "nas-layer.smb.example.json"} {
		if _, err := LoadConfig(p); err != nil {
			t.Error(err)
		}
	}
	p := filepath.Join(t.TempDir(), "c.json")
	for in, want := range map[string]string{
		`{"cache":"/a","mount":"/b"}`:                            "smb oder source",
		`{"source":"/s","mount":"/b"}`:                           "cache fehlt",
		`{"source":"/s","cache":"/a"}`:                           "mount fehlt",
		`{"source":"/s","cache":"/a","mount":"/a/b"}`:            "ineinander",
		`{"source":"/s","cache":"/a","mount":"/b","limit_bg":5}`: "limit_bg",
		`{"source":"/s","cache":"/a","mount":"/b","outbox":[{"from":"/a/x","to":"d","smb":{"host":"h","share":"s","credentials":"c"}}]}`: "from darf nicht",
		`{"source":"/s","cache":"/a","mount":"/b","outbox":[{"from":"/x","to":"../","smb":{"host":"h","share":"s","credentials":"c"}}]}`: "to fehlt",
		`{"source":"/s","cache":"/a","mount":"/b","outbox":[{"from":"/x","to":"d"}]}`:                                                    "smb braucht",
		`{"source":"/s","cache":"/a","mount":"/b","limit_gb":0}`:                                                                         "limit_gb",
		`{"cache":"/a","mount":"/b","smb":{"host":"x","share":"y"}}`:                                                                     "smb.credentials",
		`{"cache":"/a","mount":"/b","smb":{"share":"y","credentials":"z"}}`:                                                              "smb.host",
	} {
		os.WriteFile(p, []byte(in), 0o600)
		if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, erwartet %q", in, err, want)
		}
	}
	cred := filepath.Join(t.TempDir(), "cred")
	os.WriteFile(cred, []byte("username=a\npassword=b\n"), 0o600)
	for in, want := range map[string]string{"": "255.255.255.255:9", "192.0.2.255": "192.0.2.255:9", "192.0.2.255:7": "192.0.2.255:7"} {
		b, err := NewSMBBackend(&SMBConfig{Host: "nas.example", Share: "v", Credentials: cred, Broadcast: in})
		if err != nil || b.Broadcast != want {
			t.Errorf("Broadcast %q: %v %v", in, b, err)
		}
	}
}
