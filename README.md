# nas-layer (Prototyp)

Schreibgeschütztes Laufwerk (FUSE) auf einem kleinen, immer laufenden NAS vor einem
großen, meist ausgeschalteten. Filme und Serien starten sofort aus dem Cache, das große
NAS wird nur bei Bedarf geweckt. Im Code und hier heißen die beiden Geräte:

- **NAS_AON_Cache** (AON = *Always On*): läuft immer. Hier läuft nas-layer und liegt der Cache
- **NAS_MOff_Store** (MOff = *Mostly Off*): ist meist aus. Hier liegen die Mediendateien

**Wichtigste Regel: Es werden keine Mediendateien gelöscht oder verändert.**
Die Schnittstelle zur Quelle (`Backend`) kennt keine Schreibbefehle, das Laufwerk
ist nur lesbar, und Aufräumen kann technisch nur im Cache-Ordner löschen (`os.Root`).

| Was | Im Cache |
|---|---|
| Bilder, Untertitel, Dateien bis 50 MB | immer ganz |
| Jedes Video | 3 Minuten Anfang (genau aus dem Index bei MKV, AVI und MP4, sonst geschätzt) und das Ende |
| Laufende Folge / Film | sofort ganz, NAS_MOff_Store wird geweckt |
| Rest der Serie | nach 10 Minuten Schauen oder ab der zweiten Folge |

Stöbern und Auffüllen wecken nie. Ist nichts mehr zu tun, wird die Verbindung
getrennt, NAS_MOff_Store geht dann von allein aus. Wird es eng, werden die am längsten
nicht genutzten ganzen Folgen auf ihren Vorlauf gekürzt.

`GET /wait` (Port 8095) sagt Abspielgeräten, ob gerade auf NAS_MOff_Store gewartet wird, ohne
Dateinamen. Das Kodi-Addon `service.nas.wait` zeigt daraus einen Hinweis an.

Stand: SMB-Zugriff (nur lesend), Wake-on-LAN-Pakete und WebDAV sind eingebaut. Ohne `smb`
in der Konfiguration wird NAS_MOff_Store mit einem lokalen Ordner simuliert. Es fehlt noch der Weg
für neue Folgen (Shoko).

    ./test.sh                     # alle Tests
    go build && ./nas-layer -config nas-layer.example.json
    curl 127.0.0.1:8096/status    # Zustand; POST /sim/on und /sim/off schalten NAS_MOff_Store

## Zugriff von Kodi: WebDAV

`dav_listen` (z. B. `:8098`) gibt das Laufwerk nur lesend per WebDAV frei, `dav_credentials`
nennt eine Datei mit `username=` und `password=` (Rechte 600). Kodi sollte diesen Weg nehmen
und nicht SMB: Nach einem Sprung hält Kodi per SMB 20 Sekunden ohne Daten für das Filmende.
Per WebDAV wartet es, sofern `curllowspeedtime` in `advancedsettings.xml` hoch genug ist (240).

## Zugriff auf das NAS

```json
"smb": {
  "host": "nas.example", "share": "video",
  "credentials": "/pfad/zur/zugangsdatei",
  "mac": "00:00:5e:00:53:01", "broadcast": "192.0.2.255:9"
}
```

Die Zugangsdatei enthält `username=` und `password=` und braucht die Rechte 600. Der Nutzer
sollte auf dem NAS nur Leserechte haben.

## Speicherbedarf messen

    ./nas-layer -config nas-layer.json -messen bedarf.tsv

schreibt je Datei Größe, Laufzeit und den dauerhaft nötigen Anteil in eine Tabelle. Dafür
werden nur kleine Teile der Videos gelesen. Abbrechen ist harmlos, ein neuer Lauf macht weiter.
