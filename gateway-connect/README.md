# gateway-connect

> Teil von **OnPrem AI Gateway** (OP AI Gateway).

`gateway-connect` verbindet die Programme auf dem eigenen Rechner mit dem
Gateway: **Claude Desktop**, **Claude Code im Terminal** und **Codex** (App und
CLI). Das Programm

- richtet die Verbindung ein (Gateway-Adresse, Token, Modellliste),
- schaltet zwischen Gateway und normalem Account um (Claude bzw. OpenAI) und
- aktualisiert später die Modellliste.

Es ist ein einzelnes Programm ohne Installation und ohne Python. Die
Gateway-Adresse muss nicht getippt werden: Sie steht in der Datei
`gateway-connect.json`, die das Portal zusammen mit dem Programm anbietet.

## Voraussetzungen

- Ein **API-Token** für das Gateway (Portal, Bereich „API-Tokens“). Der Token
  wird beim Einrichten abgefragt.
- Ein interaktives Terminal (die Token-Eingabe braucht den Terminal-Rohmodus;
  ohne ihn bricht das Programm ab, statt den Token sichtbar abzufragen).
- Das jeweilige Programm muss installiert sein: Claude Desktop, Claude Code
  **ab Version 2.1.242** (`claude --version`; erst ab dieser Version zeigt
  `/model` die Modellbeschreibungen) bzw. Codex. Findet das Programm ein
  älteres `claude` im `PATH`, richtet es trotzdem ein und warnt
  (`Claude Code 2.1.200 ist älter als 2.1.242; …`); `status` zeigt die
  gefundene Version. Unter Windows zählt dafür nur die native `claude.exe`,
  nicht der `.cmd`-Wrapper einer npm-Installation.
- Für Codex: das Gateway muss die **Responses-API** und `/v1/models` anbieten
  und eine ausreichend neue Codex-Programmdatei vorhanden sein (siehe
  [Codex-Programmdatei und Version](#codex-programmdatei-und-version)).

## Herunterladen

Im Portal unter **API-Tokens → Anwendungen anbinden** gibt es das Programm für
macOS, Windows und Linux (jeweils `amd64` und `arm64`) sowie die Datei
`gateway-connect.json`. Das Portal erkennt das Betriebssystem und wählt die
passende Variante vor.

**Empfohlen: der Terminal-Befehl.** Das Portal zeigt einen fertigen Befehl
zum Kopieren. Er fragt den eigenen API-Token **verdeckt** ab (`API-Token:`,
die Eingabe erscheint nicht) und gibt ihn nur über die Standardeingabe an
`curl` bzw. als PowerShell-Variable weiter: Der Token steht weder im
Shell-Verlauf noch in der Prozessliste. Das Portal kennt den Klartext des
Tokens nicht.

macOS / Linux, bash und zsh (Beispiel, die Adresse und die Plattform setzt
das Portal ein; ohne konfigurierte Gateway-URL fehlt der Teil für
`gateway-connect.json`):

```sh
(printf 'API-Token: '; stty -echo; read -r T; stty echo; echo; printf 'Authorization: Bearer %s\n' "$T" | curl -fL -H @- https://GATEWAY/api/connect/v1/download/darwin-arm64 -o gateway-connect && printf 'Authorization: Bearer %s\n' "$T" | curl -fL -H @- https://GATEWAY/api/connect/v1/download/config -o gateway-connect.json && chmod +x gateway-connect) && ./gateway-connect
```

Die runden Klammern halten die Variable `T` in einer Subshell; nach dem
Befehl existiert sie nicht mehr. `&&` startet das Programm nur, wenn alle
Downloads geklappt haben.

Windows (PowerShell):

```powershell
& { $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $s=Read-Host 'API-Token' -AsSecureString; $h=@{Authorization='Bearer '+[Net.NetworkCredential]::new('',$s).Password}; iwr -UseBasicParsing -Headers $h https://GATEWAY/api/connect/v1/download/windows-amd64 -OutFile gateway-connect.exe; iwr -UseBasicParsing -Headers $h https://GATEWAY/api/connect/v1/download/config -OutFile gateway-connect.json; .\gateway-connect.exe }
```

Der Befehl läuft in Windows PowerShell 5.1 und PowerShell 7. Schlägt ein
Download fehl (Token abgelehnt, Adresse falsch, Netzwerk), bricht er mit der
Fehlermeldung ab und startet das Programm nicht, auch keine ältere Kopie im
Ordner. Der Block `& { … }` hält Token, Header und die beiden Einstellungen
(`$ErrorActionPreference`, `$ProgressPreference`) in einem eigenen Bereich;
die PowerShell-Sitzung behält danach keine davon.

Über die Browser-Knöpfe gespeichert heißt das Programm ebenfalls
`gateway-connect` (Windows: `gateway-connect.exe`).

Beide Dateien müssen im **selben Ordner** liegen. Die Adresse in der Datei
ist die konfigurierte öffentliche Adresse des Gateways (ohne den Pfad
`/portal`), sonst die, unter der das Portal aufgerufen wurde; sie enthält
weder Token noch Benutzerangaben.

### macOS: Gatekeeper

Das Programm ist **nicht signiert** (kein Apple-Developer-Konto). Mit `curl`
heruntergeladene Dateien trägt macOS nicht als „aus dem Internet geladen“ ein;
sie starten ohne Rückfrage. Über den Browser heruntergeladene Dateien blockiert
macOS dagegen. Dann:

- nach `chmod +x gateway-connect` und einem ersten Startversuch
  **Systemeinstellungen → Datenschutz & Sicherheit**, nach unten scrollen und
  bei der Meldung zu `gateway-connect` auf **„Dennoch öffnen“** klicken
  (seit macOS 15 gibt es dafür kein Rechtsklick → Öffnen mehr), oder
- im Terminal im Download-Ordner die Datei ausführbar machen (der Browser
  speichert sie ohne Ausführrecht) und die Markierung entfernen:

  ```sh
  chmod +x gateway-connect
  xattr -d com.apple.quarantine gateway-connect
  ```

### Windows: SmartScreen

Beim Start aus dem Browser-Download erscheint „Der Computer wurde durch
Windows geschützt“. **Weitere Informationen → Trotzdem ausführen.** Mit dem
PowerShell-Befehl oben tritt die Meldung in der Regel nicht auf.

## Starten

Ohne Argumente startet das Menü (das funktioniert auch per Doppelklick unter
Windows):

```sh
./gateway-connect
```

1. Anwendung wählen. Die Liste zeigt den aktuellen Zustand
   („eingerichtet, aktiv, …“).
2. Aktion wählen: Gateway einrichten, gespeichertes Gateway aktivieren,
   normalen Account verwenden, Modellkatalog aktualisieren.
3. Beim Einrichten den Token eingeben. **Jedes getippte Zeichen erscheint als
   `*`**, Rücktaste löscht eines, Enter bestätigt, Einfügen funktioniert,
   Strg+C bricht ab. Der Token erscheint nie im Klartext auf dem Bildschirm
   und nie in der Kommandozeile.

Das Programm prüft den Token vor dem Schreiben am Gateway. Meldet das Gateway
„abgelehnt“, erscheint **„Token wurde vom Gateway abgelehnt“** und der Token
wird erneut abgefragt; es wird nichts geändert.

**Vor dem Anwenden das jeweilige Programm vollständig beenden** (Claude
Desktop, Claude Code, Codex). Danach neu starten.

### Woher die Gateway-Adresse kommt

Reihenfolge:

1. `--url ADRESSE`
2. `gateway-connect.json` (zuerst `--config PFAD`, dann der Ordner des
   Programms, dann das aktuelle Verzeichnis)
3. Eingabe im Terminal, wenn keines von beidem vorhanden ist

Erlaubt sind `https://…` sowie `http://` nur für lokale Adressen
(`localhost`, `127.0.0.1`); Adressen mit Zugangsdaten, Query oder Fragment
werden abgelehnt, ebenso Weiterleitungen.

## Unterbefehle (ohne Menü)

```text
gateway-connect                                 Menü
gateway-connect status
gateway-connect <anwendung> <setup|on|off|update> [Optionen]
gateway-connect --version | --help
```

| Anwendung | Befehl |
|---|---|
| Claude Desktop | `claude-desktop` |
| Claude Code (Terminal) | `claude-code` |
| Codex (App und CLI) | `codex` |

| Aktion | Bedeutung |
|---|---|
| `setup` | Gateway einrichten bzw. Adresse/Token ändern (fragt den Token ab) |
| `on` | Gespeichertes Gateway wieder aktivieren |
| `off` | Normalen Account verwenden (Gateway ausschalten) |
| `update` | Modellliste vom Gateway neu laden |
| `status` | Zustand aller Anwendungen anzeigen |

Allgemeine Optionen:

| Option | Wirkung |
|---|---|
| `--url URL` | Gateway-Adresse (überschreibt die Datei) |
| `--config PFAD` | Pfad der `gateway-connect.json` |
| `--timeout SEKUNDEN` | Zeitlimit für Gateway-Abfragen (Standard 30) |
| `--dry-run` | Nur prüfen und anzeigen, **nichts schreiben** |

Empfehlung: jede Aktion zuerst mit `--dry-run` ausprobieren.

Optionen je Anwendung (vollständige Liste: `gateway-connect --help`):

| Anwendung | Optionen |
|---|---|
| `claude-desktop` | `--config-library`, `--desktop-config` (nur `update`), `--manifest`, `--backup-dir`, `--auth-scheme` (nur `setup`) |
| `claude-code` | `--settings`, `--backup-dir`, `--auth-scheme` (nur `setup`), `--from-desktop` (nur `setup`), `--desktop-config`, `--config-library` (beide nur mit `--from-desktop`) |
| `codex` | `--codex-home`, `--codex`, `--provider`, `--model` (nur `setup`), `--output` (nur `update`) |

`--auth-scheme` ist `bearer` (Standard, richtig für dieses Gateway) oder
`x-api-key` (für andere Gateways).

## Was wird wohin geschrieben?

Das Programm ändert nur Dateien des eigenen Benutzerkontos, schreibt
atomar, legt vorher private Sicherungen an und erkennt gleichzeitige
Änderungen an den Dateien. Andere Einstellungen (Plugins, Theme,
Berechtigungen, andere Provider, TOML-Kommentare) bleiben erhalten.

### Claude Desktop

| Datei | Inhalt |
|---|---|
| `…/Claude-3p/configLibrary/<id>.json` | Gateway-Profil mit Adresse, Token und Modellliste |
| `…/Claude-3p/configLibrary/_meta.json` | aktives Profil |
| `…/claude_desktop_config.json` | Betriebsart (Gateway oder normaler Account) |
| `~/.claude/desktop-gateway-models.json` | Alias-Liste **ohne** Token |

Die Profilbibliothek liegt unter macOS in
`~/Library/Application Support/Claude-3p/configLibrary`, unter Windows in
`%LOCALAPPDATA%\Claude-3p\configLibrary` (ältere Installationen:
`%APPDATA%`). `CLAUDE_USER_DATA_DIR` oder `--config-library` überschreiben das.

### Claude Code im Terminal

| Datei | Inhalt |
|---|---|
| `~/.claude/settings.json` (bzw. `$CLAUDE_CONFIG_DIR/settings.json`, `--settings`) | `env.ANTHROPIC_BASE_URL`, `env.ANTHROPIC_AUTH_TOKEN` (bzw. `ANTHROPIC_API_KEY`), Standard- und Familienmodelle, `modelPicker` |
| `gateway-switch-state.json` neben der `settings.json` | gespeicherte Werte beider Betriebsarten |

Danach Claude Code neu starten und `/model` öffnen. Eigene Modelle erhalten
Beschreibungen (Kontextgröße, Vision, Tools, „Reasoning“ bei Modellen mit
Reasoning-Stufen); für Original-Anthropic-Modelle
liegen die Texte aus Claude Code 2.1.292 bei. Die Einstellungen können durch
im Terminal gesetzte Variablen (z. B. `ANTHROPIC_MODEL`), Projekt-Einstellungen
oder organisatorische Richtlinien übersteuert werden; das Programm warnt
davor. Es ändert keine Shell-Startdateien und führt keine An- oder Abmeldung
durch.

Mit `--from-desktop` übernimmt `claude-code setup` Adresse, Token und
Modellnamen aus dem aktiven Claude-Desktop-Profil.

### Codex (App und CLI)

| Datei | Inhalt |
|---|---|
| `$CODEX_HOME/config.toml` (Standard `~/.codex/config.toml`) | Provider, Standardmodell, Token |
| `$CODEX_HOME/model_catalog-local.json` | geprüfter Modellkatalog |
| `$CODEX_HOME/gateway-switch-state.json` | gespeicherte Werte beider Betriebsarten |

App und CLI lesen dieselbe Konfiguration. Die Änderung wird vor dem
Aktivieren mit Codex selbst in einem temporären Verzeichnis geprüft.

**Reasoning-Stufen.** Welche Reasoning-Stufen Codex für ein Modell anbietet,
bestimmt das Gateway: Meldet `/v1/models` für ein Modell ein
`reasoning`-Objekt, übernimmt der Katalog dessen Stufen (aufsteigend
geordnet) und dessen Standardstufe; die Stufe „aus“ (`off`) heißt in Codex
`none`. Die Beschreibungen sind allgemein gehalten:

| Stufe in Codex | Beschreibung |
|---|---|
| `none` | Kein Reasoning; direkte Antwort |
| `minimal` | Minimaler Reasoning-Aufwand |
| `low` | Weniger Reasoning-Aufwand |
| `medium` | Mittlerer Reasoning-Aufwand |
| `high` | Hoher Reasoning-Aufwand |
| `xhigh` | Sehr hoher Reasoning-Aufwand |
| `max` | Maximaler Reasoning-Aufwand |

Unbekannte Stufennamen werden übergangen. Die Standardstufe ist die Stufe,
die das Gateway sendet, wenn ein Client keine angibt; sie ist optional.
Nennt das Gateway keine (oder eine, die es nicht anbietet), schreibt der
Katalog `default_reasoning_level: null` und behält die Stufen: Codex sendet
dann keine Stufe, solange keine gewählt ist, und das Modell nutzt seinen
eigenen Standard. Ohne `reasoning`-Objekt behält ein Modell die Stufen aus
dem eingebauten bzw. dem bisherigen Katalog. Die Stufen und die
Standardstufe pflegt die Administration im Gateway am Modell-Mapping; nach
einer Änderung `gateway-connect codex update` ausführen.

**Hinweis zum Update.** Frühere Versionen setzten für Qwen 3.8 per
Namensregel die Standardstufe `xhigh`, später leitete gateway-connect eine
fehlende Standardstufe aus den Stufen ab. Beides entfällt: Ohne Standardstufe
im Gateway hat ein Modell nach `gateway-connect codex update` keine. Wer für
Qwen 3.8 weiter `xhigh` als Standard möchte, setzt am Mapping im Gateway
„Stufen festlegen“ mit der Standard-Stufe „Sehr hoch“.

## Sicherungen und Wiederherstellung

Vor jeder Änderung entsteht eine **private Sicherung** (Rechte nur für den
Benutzer; unter Windows per ACL). Unveränderte Ergebnisse erzeugen keine neue
Sicherung.

| Anwendung | Sicherungsordner (Standard) | Namensschema |
|---|---|---|
| Claude Desktop | `~/.claude/backups` (`--backup-dir`) | `desktop-gateway-setup-…`, `desktop-gateway-switch-…` |
| Claude Code | `backups` neben der `settings.json` (`--backup-dir`) | `cli-gateway-setup-…`, `cli-gateway-switch-…` |
| Codex | `backups` im Codex-Verzeichnis (`setup`, `on`, `off`); bei `update` `backups` neben dem Katalog | `gateway-setup-…`; `update`: `model-catalog-sync-…` |

In jedem Sicherungsordner nennt eine Beschreibungsdatei die Originaldateien:
`state.json` bei Claude Desktop und Claude Code, `restore-info.json` bei
Codex. Zum
Wiederherstellen das Programm beenden und die gesicherten Dateien an ihren
ursprünglichen Ort zurückkopieren. Schlägt eine Änderung mitten im Schreiben
fehl, macht das Programm sie selbst rückgängig.

## Gateway ein- und ausschalten

`off` schaltet auf den normalen Account zurück, `on` aktiviert das
gespeicherte Gateway wieder. Beides **fragt das Gateway nicht** und braucht
keinen Token. Claude Desktop und Claude Code schalten unabhängig voneinander.

- **Claude Desktop**: wählt das normale Claude-Konto bzw. wieder das
  Gateway-Profil aus.
- **Codex**: stellt die vorherige OpenAI-Konfiguration her bzw. die des
  Gateways.
- **Claude Code**: `off` entfernt Gateway-Adresse, Token und Modelleinträge
  aus der `settings.json` und stellt die früheren Werte des normalen Accounts
  her (nicht vorhandene Schlüssel werden entfernt); `on` kehrt das um.
  Alles andere in der `settings.json` bleibt unberührt.

Ist ein Gateway gerade ausgeschaltet, stellt `setup` zuerst den aktuellen
Zustand wieder her und übernimmt ihn als neuen „Normalzustand“ des
Accounts; `update` erneuert bei ausgeschaltetem Gateway nur die gespeicherten
Werte, ohne umzuschalten.

## Sicherheit: Dateien mit Token nicht weitergeben

Der Token steht lokal in der jeweiligen Konfiguration. **Diese Dateien und
ihre Sicherungen nicht weitergeben**, nicht in Tickets oder Chats einfügen und
nicht in Repositories einchecken:

- Claude Desktop: das Profil in der `configLibrary` und seine Sicherungen.
- Claude Code: `settings.json` **und `gateway-switch-state.json`**. Nach
  `off` steht der Gateway-Token **nur noch in der `gateway-switch-state.json`**
  (die Datei hält die Werte, damit `on` ihn wiederherstellen kann). Sie hat
  dieselben privaten Rechte wie die `settings.json` und gilt für die
  Weitergabe genauso als vertraulich.
- Codex: `config.toml` (der Token steht dort lokal) und ihre Sicherungen.
- Die heruntergeladene `gateway-connect.json` enthält **keinen** Token und
  darf weitergegeben werden.

Ein Token, der versehentlich offengelegt wurde, im Portal widerrufen und neu
ausstellen.

## Codex-Programmdatei und Version

Das Programm sucht die Codex-Programmdatei in dieser Reihenfolge:

- **macOS:** die in der App mitgelieferte Programmdatei (`/Applications`, dann
  `~/Applications`), danach `PATH`. Die App kommt zuerst, damit eine
  vergessene ältere Homebrew-CLI die neuere der App nicht verdeckt. Eine
  bewusst installierte neuere eigenständige CLI verliert dadurch gegen die
  App; sie lässt sich mit `--codex PFAD` oder `CODEX_CLI_PATH` erzwingen.
- **Windows:** von der App angelegte Ordner unter `%LOCALAPPDATA%\OpenAI\Codex\bin`
  (einschließlich Versions-Unterordnern, `.staging-*` wird übergangen), übliche
  Installationsorte, registrierte Store-Pakete (Abfrage per PowerShell,
  Zeitlimit 10 Sekunden), zuletzt `PATH`. Die App nach der Installation einmal
  starten und vor dem Setup beenden.
- Wrapper wie `.cmd`/`.bat` werden abgelehnt; gebraucht wird die native
  Programmdatei.

Die gefundene Version muss `debug models --bundled`, `debug models`,
`app-server --stdio` sowie die Aufrufe `config/read` und `config/batchWrite`
unterstützen und den Gateway-Katalog annehmen. Eine Mindestversion nennt das
Programm nicht (Codex dokumentiert keine), es blockiert auch nicht wegen der
Versionsnummer. `status` zeigt die gefundene Version (`Codex-CLI 0.137.0`).

**Zu alte Codex-CLI.** Eine ältere CLI lehnt den Gateway-Katalog ab; beobachtet
wurde das bei einer Homebrew-Codex 0.137, die ihn beim Laden mit einem
„missing field …“-Fehler zurückweist. Schlägt die
Katalogprüfung, `debug models` oder der Aufruf `config/batchWrite` fehl
(nicht bei einem Zeitlimit und nicht, wenn Codex die Änderung wegen
verwalteter Vorgaben ablehnt), ergänzt das Programm die Fehlermeldung um die
benutzte Programmdatei und ihre Version,
etwa: `Gefundene Codex-CLI: /opt/homebrew/bin/codex (Version 0.137.0). Ältere
Versionen lehnen den Gateway-Katalog ab; die aktuelle Codex-App installieren
oder mit --codex eine neuere CLI angeben.` Es ändert dabei nichts. Abhilfe:
die Codex-App aktualisieren bzw. installieren (unter macOS wird ihre CLI
bevorzugt) oder mit `--codex PFAD` bzw. `CODEX_CLI_PATH` eine neuere CLI
angeben.

## Hinweise

- Das Programm schreibt keine Anmeldedaten des Claude- oder OpenAI-Accounts
  (kein `auth.json`, kein Schlüsselbund) und legt keinen Hintergrunddienst an.
- Die Konfigurationsformate der Clients ändern sich mit deren Versionen. Falls
  nach einem App-Update etwas nicht mehr funktioniert, `gateway-connect update`
  bzw. `setup` erneut ausführen; bei Problemen die Version von
  `gateway-connect --version` und des Clients angeben.
- Ein nativer Test unter Windows fand bisher nicht statt; die Windows-Pfade
  sind per Test mit nachgebildeter Umgebung abgedeckt.
