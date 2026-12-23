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

## Einrichten

`nas-layer.smb.example.json` kopieren und anpassen. Adressen, Gerätename, Freigabe und alle
Ordner stehen nur in dieser Datei. Der Cache darf auf jedem Laufwerk liegen, der Ordner muss
beim ersten Start leer sein oder fehlen. Tippfehler und fehlende Angaben meldet das Programm
beim Start.

    cp nas-layer.smb.example.json nas-layer.json
    printf 'username=NUTZER\npassword=PASSWORT\n' > nas.cred && chmod 600 nas.cred
    ./nas-layer -config nas-layer.json

Der Nutzer sollte auf dem NAS nur Leserechte haben.

| Einstellung | Bedeutung | Vorgabe |
|---|---|---|
| `cache` | Ordner für den Cache, z. B. auf einer SSD | Pflicht |
| `mount` | leerer Ordner, unter dem das Laufwerk erscheint | Pflicht |
| `limit_gb` | Obergrenze des Caches | 3640 |
| `source_name` | Name des großen NAS in Hinweisen und Protokoll | NAS |
| `smb.host`, `smb.port` | Adresse des großen NAS | Pflicht, 445 |
| `smb.share` | Name der Freigabe | Pflicht |
| `smb.credentials` | Datei mit `username=` und `password=`, Rechte 600 | Pflicht |
| `smb.mac` | MAC-Adresse fürs Aufwecken | ohne: kein Wecken |
| `smb.broadcast` | Ziel des Weckpakets, Port 9 wenn keiner angegeben ist | 255.255.255.255 |
| `smb.include` | nur diese Ordner, z. B. `["Filme", "Serien/Beispiel"]` | alle |
| `series_dirs` | Ordner, deren Unterordner je eine Serie sind | Anime, AnimeAlt, Serien, SerienAlt |
| `head_seconds` | Vorlauf je Video | 180 |
| `small_mb` | Dateien bis zu dieser Größe immer ganz | 50 |
| `play_mb` | ab so viel gelesenen MB gilt ein Video als „wird geschaut“ | 12 |
| `series_seconds` | danach wird der Rest der Serie geladen | 600 |
| `session_seconds` | Lesepause, nach der ein Schauen endet | 120 |
| `wake_timeout_secs` | so lange wartet ein Zugriff aufs Hochfahren | 480 |
| `idle_seconds` | danach wird die Verbindung zum großen NAS getrennt | 30 |
| `sync_min_seconds` | Dateiliste höchstens so oft abgleichen | 21600 |
| `workers` | gleichzeitige Ladeaufträge | 3 |
| `listen` | Statusseite, ohne Anmeldung, deshalb nur lokal | aus |
| `notice_listen` | Wartehinweis `/wait` fürs Heimnetz | aus |
| `no_delete` | Schalter: keine Datei wird gelöscht, egal welches Programm es verlangt. Auch Reste und Sicherungen nach einem Import bleiben. Der Umzug aufs große NAS läuft weiter: Die lokale Fassung verschwindet, wenn die Prüfsumme der Kopie stimmt | aus |
| `allow_other` | Laufwerke auch für andere Benutzer sichtbar. Nötig, wenn Samba sie als Freigabe anbietet. Braucht `user_allow_other` in `/etc/fuse.conf`, bei DSM 7 ist das schon so. Wer hinein darf, regelt dann nur der Ordner darüber und die Freigabe | aus |
| `dav_listen`, `dav_credentials` | WebDAV und dessen Zugangsdatei | aus, ohne Passwort |

Ohne `smb` dient der lokale Ordner `source` als simuliertes NAS (`sim_boot_seconds` =
Hochfahrzeit). Damit lässt sich alles gefahrlos ausprobieren: `nas-layer.example.json`.

## Ausgang: Dateien aufs große NAS umziehen

Optional, standardmäßig aus. Was in einem lokalen Ordner landet, wird übertragen, sobald
das große NAS ohnehin an ist. Geweckt wird dafür nie.

```json
"outbox": [{
  "from": "/pfad/zum/ausgang", "to": "download",
  "smb": { "host": "nas.example", "share": "video", "credentials": "schreiben.cred" }
}]
```

- **Die lokale Datei wird gelöscht**, aber erst, wenn die Kopie zurückgelesen wurde und ihre
  SHA-256-Prüfsumme stimmt.
- Auf dem NAS wird nie etwas gelöscht, umbenannt oder überschrieben. Liegt dort schon etwas
  anderes mit dem Namen, bleiben beide Dateien, wie sie sind. `/status` nennt den Grund.
- Abgebrochene Übertragungen werden fortgesetzt.
- Eine Datei muss eine Minute unverändert sein (`settle_seconds`), bevor sie an der Reihe ist.
- Der Zugang braucht Schreibrechte und sollte deshalb ein eigener Nutzer sein.

## Beschreibbares Laufwerk für Einsortierprogramme

Optional, standardmäßig aus und **noch in Erprobung**. Gedacht für Programme wie Shoko, die
Dateien in die Sammlung einsortieren. Sie bekommen ein zweites Laufwerk, das normale bleibt
schreibgeschützt.

```json
"write": {
  "mount": "/pfad/laufwerk-schreiben", "new": "/pfad/neue-dateien",
  "dirs": ["Anime"], "credentials": "schreiben.cred"
}
```

- Neue Dateien liegen als normale Dateien in `new`, getrennt vom Cache, und sind sofort in
  beiden Laufwerken abspielbar. Läuft das große NAS, ziehen sie dorthin um. Geprüft wird wie
  beim Ausgang per SHA-256, erst danach verschwindet die Fassung in `new`.
- Bis dahin lassen sie sich umbenennen und verschieben. Sobald die Übertragung begonnen hat,
  steht der Name fest.
- Auch Dateien, die schon auf dem großen NAS liegen, lassen sich innerhalb von `dirs` umbenennen
  und verschieben. Der neue Name gilt im Laufwerk sofort, auf dem großen NAS wird er nachgeholt,
  sobald es an ist. Ein vorhandener Name wird nie ersetzt: Ist er dort inzwischen vergeben, gilt
  wieder der alte. `/status` nennt den Grund unter `rename_problems`.
- Leere Ordner lassen sich entfernen. Ganze Ordner auf dem großen NAS lassen sich nicht
  umbenennen, nur die Dateien darin.
- **Löscht ein Programm hier eine Datei, wird sie auch auf dem großen NAS gelöscht**, sobald es an
  ist. Zurück geht es nur über Snapshots oder den Papierkorb des NAS. Mit `"no_delete": true`
  ist das abgeschaltet. Während einer Übertragung meldet das Laufwerk „beschäftigt“.
- Der Inhalt vorhandener Dateien lässt sich nicht ändern.
- Übertragen wird erst, wenn eine Datei zehn Minuten unverändert ist (`settle_seconds`).
- Ohne `import` (siehe unten) erkennt nas-layer nicht, ob ein Programm mitten im Kopieren
  abgebrochen hat, und überträgt dann auch eine halbe Datei.

### Serien mit Shoko importieren

Ebenfalls optional und **noch in Erprobung**, braucht `write`.

```json
"import": {
  "from": "/pfad/eingang", "backup": "/pfad/sicherung",
  "shoko_url": "http://shoko.example:8111", "shoko_key_file": "shoko.key", "shoko_folder": 1
}
```

1. Eine Serie, die in `from` landet, wird nach `backup` kopiert und verglichen.
2. Erst dann wird Shoko angestoßen. Es sortiert über das beschreibbare Laufwerk ein.
3. Übertragen wird nur, was einer gesicherten Datei gleicht. Halbe Kopien bleiben liegen.
4. Sind alle Folgen auf dem großen NAS, kommen die Untertitel mit dem neuen Namen ihrer Folge
   dazu und Schriften in den Ordner `Fonts` der Serie.
5. Ist alles geprüft angekommen, wird die Sicherung der ganzen Serie gelöscht, samt Bildern und
   Textdateien. Fehlt etwas, bleibt sie vollständig liegen, und `/status` nennt den Grund.

Shoko übernimmt zum Beispiel keine Folge, die schon genau so in der Sammlung liegt. nas-layer
fragt Shoko dann nach der Ursache:

| Ursache | Was geschieht |
|---|---|
| genau diese Datei ist schon in der Sammlung | Frage: löschen oder behalten |
| dasselbe, aber Shoko löscht Duplikate selbst (`AutomaticallyDeleteDuplicatesOnImport`) | die Sicherung wird entfernt, Frage nur bei übrigen Dateien |
| eine andere Fassung der Folge ist schon da und Shoko übernimmt die neue nicht | Frage, sobald Shoko fertig ist |
| Folge ist verschwunden, es gibt nur noch die Sicherung | Frage, sobald Shoko fertig ist, `keep` behält die Sicherung |
| Shoko kann die Folge nicht zuordnen oder nicht verschieben | Meldung, sobald Shoko fertig ist, kein Angebot zum Löschen |

Fertig heißt: Shokos Warteschlange ist zehn Minuten lang leer. Spätestens nach `warn_hours` (2) wird
in jedem Fall gemeldet, zum Beispiel wenn AniDB Shoko gesperrt hat.

Lässt Shoko etwas in `from` liegen, entscheidest du. Bis dahin bleibt auch die Sicherung.
`/status` nennt unter `rests`, worum es geht, und unter `why` den Grund. `delete` löscht die Reste
und die Sicherung, `keep` behält die Reste:

```sh
curl -H 'Content-Type: application/json' -d '{"name":"Serie","do":"delete"}' http://127.0.0.1:8095/import/decide
```

### Meldungen und Fragen per Telegram

Optional. nas-layer meldet Fehler beim Import und bei der Übertragung und fragt mit den Knöpfen
„Löschen“ und „Behalten“, was mit Resten geschehen soll.

```json
"telegram": { "token_file": "telegram.token", "chat_id": 123456789 }
```

- `"quiet": "22:00-08:00"` hält neue Nachrichten in dieser Zeit zurück und schickt sie danach.
- `token_file` enthält nur den Bot-Schlüssel von @BotFather, Rechte 600. Einen Port muss man
  nicht öffnen, nas-layer fragt selbst nach, und nur solange eine Frage offen ist.
- Antworten gelten nur aus dem Chat `chat_id`. In einer Gruppe darf jedes Mitglied antworten.
- Senden dürfen über denselben Bot mehrere Programme, **Antworten abholen nur eines**. Holt sie
  zum Beispiel ioBroker ab, bekommt nas-layer sie nicht. Bei gleichzeitigem Abfragen steht das
  unter `telegram` in `/status`. Dann hilft ein eigener Bot, der in dieselbe Gruppe schreibt.
- Serien- und Dateinamen gehen dabei an Telegram. Mit `"hide_names": true` nicht, dann nennt
  nur `/status`, worum es geht.

## Autostart auf einem Synology-NAS

`synology/start.sh` neben das Programm und `nas-layer.json` legen. Dann in DSM:
Systemsteuerung → Aufgabenplaner → Erstellen → Ausgelöste Aufgabe → Benutzerdefiniertes
Skript, Ereignis „Hochfahren“, Benutzer: der Besitzer des Ordners (nicht root), Befehl:
der vollständige Pfad zu `start.sh`.

- Programm und Cache liegen am besten getrennt: Programm auf dem Festplatten-Volume, Cache auf
  der SSD. Die Ordner für Cache (der darüber) und Laufwerk müssen vorhanden sein.
- Das Skript wartet bis zu 30 Minuten, bis das Volume mit dem Cache da ist. Fehlt es, wird nicht
  gestartet, damit kein leerer Cache am falschen Ort entsteht.
- Mehrfaches Starten schadet nicht. Was passiert ist, steht in `start.log` und `layer.log`.

## Synology-Paket (Erprobung)

`synology/bauen.sh` baut Pakete für DSM 7 nach `dist/`, für x86_64 und armv8. Einspielen über
Paketzentrum → Manuelle Installation. Ein Assistent fragt Adresse, Zugang und Cache-Ordner ab.
Danach dem Systembenutzer `nas-layer` Schreibrechte auf den Cache-Ordner geben, so lange wartet
das Paket. Einstellungen bleiben bei Aktualisierungen erhalten.

## Dateinamen

Alle Unicode-Zeichen, Emoji und sehr lange Namen werden unverändert durchgereicht, das prüft
ein eigener Test. Ausnahme sind Zeichen, die SMB nicht erlaubt (`\ : * ? " < > |`, Punkt oder
Leerzeichen am Ende): Dafür liefert Samba Kurznamen wie `A4WTMA~A.MKV`. Bei `* ? " < >`
verweigert Samba je nach Version auch das Lesen, solche Dateien also besser umbenennen.

## Speicherbedarf messen

    ./nas-layer -config nas-layer.json -messen bedarf.tsv

schreibt je Datei Größe, Laufzeit und den dauerhaft nötigen Anteil in eine Tabelle. Dafür
werden nur kleine Teile der Videos gelesen. Abbrechen ist harmlos, ein neuer Lauf macht weiter.

## Lizenz

GPL-3.0-or-later, siehe [LICENSE](LICENSE).
