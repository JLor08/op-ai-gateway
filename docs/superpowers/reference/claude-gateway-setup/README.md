# Claude Desktop und Claude Code im Terminal mit dem eigenen Gateway einrichten

`setup_desktop_gateway.py` fragt interaktiv die eigene Gateway-URL und den
eigenen Token ab, lädt die angebotenen Modelle und richtet ein aktives
Gateway-Profil in Claude Desktop ein. Über dasselbe Skript lässt sich zwischen
Gateway und normalem Claude-Account wechseln. `update_desktop_gateway_models.py`
aktualisiert später nur die Modellauswahl anhand des gespeicherten Profils.
Für Claude Code im Terminal gibt es eigene Skripte, siehe den nächsten
Abschnitt. Desktop und Terminal lesen unterschiedliche Konfigurationsdateien.
Alle Skripte verwenden Python 3.9 oder neuer und ausschließlich die
Standardbibliothek. Alle Zielpfade beziehen sich auf das Benutzerkonto, unter
dem das Skript läuft; kein Benutzername ist fest eingebaut.

## Claude Code im Terminal

Die Desktop-Einrichtung konfiguriert die eigenständig gestartete Terminal-CLI
nicht automatisch. Für die lokale Modellliste mit Beschreibungen ist Claude
Code **2.1.242 oder neuer** erforderlich; die Version zeigt `claude --version`.
Alle vier Setup-/Update-Skripte im selben `scripts`-Verzeichnis lassen, da sie
gemeinsame Hilfsfunktionen importieren.

Wenn bereits ein Desktop-Gateway-Profil eingerichtet ist, dessen URL, Token und
kurze Modellnamen für die Terminal-CLI übernehmen:

```sh
python3 scripts/setup_cli_gateway.py --from-desktop
```

```powershell
py -3 scripts/setup_cli_gateway.py --from-desktop
```

Für andere Benutzer oder eine eigenständige CLI-Einrichtung ohne Desktop
`--from-desktop` weglassen. Das Setup fragt dann nach Gateway-URL und Token;
die Token-Eingabe bleibt unsichtbar. Das Gateway muss die gleichen
Modellendpunkte wie für die Desktop-Skripte anbieten. Für OP AI Gateway den
Standard `bearer` verwenden.

Spätere Modellaktualisierungen verwenden die Zugangsdaten aus der CLI-Konfiguration:

```sh
python3 scripts/update_cli_gateway_models.py --dry-run
python3 scripts/update_cli_gateway_models.py
```

```powershell
py -3 scripts/update_cli_gateway_models.py --dry-run
py -3 scripts/update_cli_gateway_models.py
```

Danach Claude Code im Terminal neu starten und `/model` öffnen. Setup und
Updater schreiben `modelPicker.options` mit den tatsächlichen Gateway-IDs,
kurzen Namen einschließlich `Loaded` und gegebenenfalls `MTP`. Eigene Modelle erhalten automatisch
erzeugte Beschreibungen, zum Beispiel `262.144 Tokens Kontext · Vision · Tools`. Fehlende Kontextgrößen
werden ausgelassen; nur ausdrücklich wahre Capability-Werte werden als
unterstützt angezeigt. Diese Angaben ändern keine Kontext- oder
Kompaktierungsgrenzen. Hierfür ist kein zusätzlicher Hintergrunddienst nötig.

Originale Anthropic-Modelle erhalten die mitgelieferten Originaltexte aus
Claude Code 2.1.292; für Haiku 5.5 stammt der Text aus Anthropics offiziellem
Modellkatalog, Version 2336. Der Referenzstand ist der 15. Oktober 2026.
Dazu gehören auch die nativen Legacy-/Previous-Version-Texte. Hinweise auf
neuere Versionen werden ohne Wechselanweisung übernommen, da Familien-Aliase
am eigenen Gateway auf andere Modelle festgelegt sein können.
Eventuell enthaltene Preise sind Anthropics Listenpreise aus dem Originaltext,
nicht vom Gateway ermittelte Preise. Die Referenztexte werden mit dem Paket
aktualisiert. Noch nicht erfasste Originalmodelle erhalten keinen eigenen
Beschreibungstext; Claude zeigt dann seinen allgemeinen Fallback an.
Die Skripte laden dafür keine zusätzlichen Online-Daten und übertragen
keine Beschreibungen eines anderen Modells auf eine unbekannte Modell-ID.

Die Skripte verwalten die angebotenen Einträge und blenden Claudes zusätzliche
Standard-Modellliste mit `replaceBuiltInOptions: true` aus. Die CLI behält ihren
Eintrag `Default`; Familien- und Hilfsmodell-Zuordnungen werden deshalb auf
tatsächlich angebotene IDs gesetzt. Eine weiterhin angebotene explizite
Modellauswahl bleibt erhalten. Andere Einstellungen wie Plugins, Theme,
Berechtigungen und sonstige Umgebungsvariablen bleiben erhalten.
Bei der ersten CLI-Einrichtung wird der Alias für `qwen3.8-best-loaded` als
Standard gewählt, wenn das Gateway ihn anbietet.

`ANTHROPIC_DEFAULT_MODEL` bindet den Eintrag `Default` an die konkrete
ausgewählte ID. Dadurch wird für diesen Eintrag keine zusätzliche
`[1m]`-Variante aus einer Familienzuordnung abgeleitet. Die bekannten
Kontextgrößen in den Beschreibungen bleiben reine Metadaten.

Standardziel ist `~/.claude/settings.json` unter macOS beziehungsweise
`%USERPROFILE%\.claude\settings.json` unter Windows. Ist `CLAUDE_CONFIG_DIR`
gesetzt, wird `settings.json` in genau diesem Verzeichnis verwendet. Mit
`--settings PFAD` lässt sich das Ziel ausdrücklich festlegen. Beide Skripte
unterstützen `--dry-run`, `--backup-dir` und `--timeout`. `--from-desktop`
unterstützt außerdem `--config` beziehungsweise `--config-library` zur Auswahl
des Desktop-Profils.

Private Sicherungen liegen standardmäßig im Unterordner `backups` neben
`settings.json`, mit den Präfixen `cli-gateway-setup-` beziehungsweise
`cli-gateway-sync-`. `state.json` nennt die Originaldateien für eine
Wiederherstellung. Unveränderte Ergebnisse erzeugen keine neue Sicherung.

Die CLI benötigt `ANTHROPIC_BASE_URL` und bei Bearer-Authentifizierung
`ANTHROPIC_AUTH_TOKEN` im `env`-Abschnitt ihrer Einstellungen. Das Setup übernimmt
dafür den eigenen Gateway-Token. Für andere Gateways mit `--auth-scheme x-api-key`
wird `ANTHROPIC_API_KEY` verwendet. Die jeweils andere Tokenvariable wird aus
dieser Datei entfernt. Zugangsdaten stehen damit in der lokalen Konfiguration
und ihren privaten Sicherungen; diese Dateien nicht weitergeben.

Extern im Terminal gesetzte Variablen, Projekt-Einstellungen und organisatorisch
verwaltete Richtlinien können die Benutzereinstellungen übersteuern. Bei
abweichenden Modellen insbesondere `ANTHROPIC_MODEL`, andere Provider-Schalter
und Modellbeschränkungen prüfen. Die Skripte ändern keine Shell-Startdateien
und führen keine Anmeldung oder Abmeldung beim Claude-Konto durch.

Diese Beschreibungen gelten für `/model` in der Terminal-CLI. Die grafische
Modellauswahl im Code-Tab der Desktop-App übernimmt `modelPicker` nicht.

## Erste Einrichtung

1. Claude Desktop und Python 3.9 oder neuer installieren. Eine separat
   installierte Claude-Code-CLI ist für das Desktop-Setup nicht nötig.
   Claude vollständig beenden, bevor die Einrichtung angewendet wird.
2. Das Paket in einen beliebigen Ordner entpacken. Die beiden Python-Skripte
   müssen im selben `scripts`-Ordner bleiben; das Setup importiert den Updater.
3. Terminal beziehungsweise PowerShell im entpackten Ordner öffnen und starten:

macOS:

```sh
python3 scripts/setup_desktop_gateway.py
```

Windows / PowerShell:

```powershell
py -3 scripts/setup_desktop_gateway.py
```

Ist der Python-Launcher `py` nicht vorhanden, unter Windows `python` statt
`py -3` verwenden. Der Ablageort der Skripte bestimmt nicht das Zielkonto.
Jede Person startet das Setup unter ihrem eigenen Benutzerkonto.

Im Menü **1 – Gateway einrichten / URL und Token ändern** wählen.
`--setup` überspringt das Menü. Anschließend fragt das Setup nach:

- **Gateway-URL:** Root wie `https://gateway.example.org` oder eine API-URL mit
  `/anthropic/v1`, `/anthropic/v1/models`, `/v1` oder `/v1/models`. Diese bekannten
  Endungen werden entfernt; ein davorliegender eigener Pfad wie `/team` bleibt
  erhalten. Andere Pfadpräfixe werden unverändert verwendet. URLs mit
  Benutzername, Passwort, Query oder Fragment werden abgelehnt. HTTP ist nur
  für Loopback-Adressen wie `localhost`, `127.0.0.1` und `::1` erlaubt.
- **Gateway-Token:** Die Eingabe ist unsichtbar, auch ohne Sternchen. Der Token
  wird weder als Kommandozeilenargument erwartet noch auf der Konsole ausgegeben.
  Kann das Terminal keine verdeckte Eingabe, bricht das Setup ab. Mit Strg+C
  lässt sich die Eingabe abbrechen.

Nach Erfolg Claude neu starten. Eine vorherige manuelle Gateway-Konfiguration
ist nicht nötig. Ein vorhandenes aktives lokales Gateway-Profil wird mit der
eingegebenen URL und dem Token aktualisiert; andere Profile bleiben erhalten.
Bei einem anderen aktiven Profil erstellt und aktiviert das Setup ein neues
Profil. Profilname und sichtbarer Gateway-Name werden aus der Domain gebildet:
Aus `https://api.gateway-example.net/team` wird `api_gateway_example_net`.
Der sichtbare Name wird über Claudes unterstütztes Feld `deploymentDisplayName`
gesetzt. Beide Namen werden auch bei einem erneuten Setup aktualisiert.

Das Einrichten und Aktivieren des Gateways erlaubt außerdem den integrierten
Browser der Desktop-App über `builtinBrowserEnabled: true` im Gateway-Profil.
Bei einer bestehenden Einrichtung genügt Menüpunkt **2 – Gespeichertes Gateway
aktivieren** beziehungsweise `--gateway on`; eine neue Token-Eingabe ist nicht
nötig. Claude danach vollständig neu starten. Der reine Katalog-Abgleich
behält die vorhandene Browser-Einstellung bei.

Die Umwandlung verwendet Kleinbuchstaben, Ziffern und Unterstriche. Pfade und
Ports werden ausgelassen, internationale Domains zunächst in Punycode
umgewandelt. Bei einer führenden Ziffer kommt `gateway_` davor. Namen über
60 Zeichen werden für Claudes Anzeige gekürzt und um einen kurzen stabilen
Hash ergänzt, damit lange ähnliche Domains unterscheidbar bleiben.

Der Standard ist `Authorization: Bearer`. Für Gateways mit `x-api-key`:

```sh
python3 scripts/setup_desktop_gateway.py --auth-scheme x-api-key
```

```powershell
py -3 scripts/setup_desktop_gateway.py --auth-scheme x-api-key
```

Bei der Einrichtung ruft eine Vorschau die Modellkataloge ab und prüft die
Einstellungen, schreibt aber keine Dateien oder Sicherungen. URL und Token
werden bei der Einrichtung neu abgefragt:

```sh
python3 scripts/setup_desktop_gateway.py --dry-run
```

```powershell
py -3 scripts/setup_desktop_gateway.py --dry-run
```

Das Setup unterstützt zusätzlich `--config-library`, `--manifest`,
`--backup-dir` und `--timeout` wie unten beschrieben. Es aktiviert das Profil
über `_meta.json` und setzt `deploymentMode: "3p"` in
`claude_desktop_config.json` neben der Bibliothek. Ein vorhandener
`hybridPointer` wird bei dieser bewussten lokalen Profilauswahl entfernt.
Andere Einstellungen und Profile bleiben erhalten. Organisatorisch verwaltete
Claude-Richtlinien können lokale Einstellungen weiterhin übersteuern.

## Desktop: Gateway ein- und ausschalten

Claude Desktop vollständig beenden und das Setup erneut starten. Im Menü gibt
es **2 – Gespeichertes Gateway aktivieren** und **3 – Normalen Claude-Account
verwenden (Gateway ausschalten)**. **0 – Abbrechen** beendet das Menü ohne
Änderungen.

Direktbefehle unter macOS:

```sh
python3 scripts/setup_desktop_gateway.py --gateway off
python3 scripts/setup_desktop_gateway.py --gateway on
```

Unter Windows/PowerShell:

```powershell
py -3 scripts/setup_desktop_gateway.py --gateway off
py -3 scripts/setup_desktop_gateway.py --gateway on
```

Jede Zeile ist eine einzelne Aktion: `off` wählt den normalen Claude-Account,
`on` das gespeicherte Gateway. Danach Claude vollständig neu starten. Falls
für den normalen Account noch keine Anmeldung besteht, in Claude anmelden.
URL und Token werden beim Umschalten nicht erneut abgefragt; es werden keine
Anfragen an das Gateway gesendet. `--dry-run` funktioniert auch hier,
zum Beispiel `--gateway off --dry-run`.

Der Schalter setzt die von Claude selbst verwendete Modusauswahl
`deploymentMode` auf `1p` oder `3p`. Gateway-Profil, Token, Modellliste und
Reihenfolge bleiben gespeichert. Die normale Anmeldung und ihre App-Daten
werden nicht gelöscht, kopiert oder abgemeldet. Die bereits vorhandene
Claude-Code-Konfiguration für das Terminal wird nicht verändert.

Auch ältere lokale Gateway-Profile lassen sich ohne neue Token-Eingabe
umschalten. Beim Einschalten werden ihre Profil- und Anzeigenamen aus der
gespeicherten Gateway-Domain aktualisiert. Es wird das in der
Konfigurationsbibliothek gewählte Gateway-Profil verwendet; das Ausschalten
ändert diese Profilauswahl nicht. Fehlt ein Gateway-Profil, zunächst einrichten
oder das gewünschte vorhandene Profil in Claude auswählen.

Bootstrap-/Organisationsverbindungen und ausdrückliche Modusvorgaben im aktiven
Profil werden nicht durch diesen lokalen Schalter ersetzt. In diesen Fällen
meldet das Skript den Konflikt ohne Änderungen. Verwaltete Claude-Richtlinien
können die lokale Modusauswahl ebenfalls übersteuern.

## Modelle später aktualisieren

Im Desktop-Setup-Menü **4 – Modellkatalog aktualisieren** wählen. URL und Token
werden aus dem gespeicherten Gateway-Profil gelesen; eine neue Eingabe ist nicht
nötig. Der aktuelle Modus bleibt erhalten, auch während der normale Claude-Account
aktiv ist. Eine Vorschau ist mit `--dry-run` möglich.

Direkt ohne Menü:

```sh
python3 scripts/setup_desktop_gateway.py --update
```

```powershell
py -3 scripts/setup_desktop_gateway.py --update
```

`--config-library`, `--manifest`, `--backup-dir` und `--timeout` werden an den
Updater weitergereicht. `--auth-scheme` gehört zur Einrichtung und ist nicht
mit `--update` kombinierbar. Der eigenständige Updater bleibt ebenfalls nutzbar:

Aus dem entpackten Verzeichnis:

```sh
python3 scripts/update_desktop_gateway_models.py --dry-run
python3 scripts/update_desktop_gateway_models.py
```

```powershell
py -3 scripts/update_desktop_gateway_models.py --dry-run
py -3 scripts/update_desktop_gateway_models.py
```

Der Updater verwendet die bereits im aktiven Profil gespeicherte URL und den
Token. Dafür müssen beide nicht erneut eingegeben werden. Weil das Ausschalten
die Profilauswahl erhält, lässt sich der gespeicherte Gateway-Katalog auch im
normalen Account-Modus aktualisieren; der Updater schaltet den Modus nicht um.

## Beschreibungen unter lokalen Modellnamen

Setup und Updater aktivieren `modelDiscoveryEnabled: true`. Claude Desktop
kann damit ein oberstes `description`-Feld aus `GET /v1/models` unter dem
Modellnamen anzeigen, auch im Code-Tab. Die explizite Modellliste bleibt
erhalten. Die `id` des Gateway-Eintrags muss exakt dem konfigurierten Alias
entsprechen; ein Text nur am Originalmodell reicht nicht.

Für automatische Beschreibungen muss das Gateway selbst bekannte
`context_length`- und `capabilities`-Werte zu einem kurzen Text aufbereiten,
zum Beispiel **„262.144 Tokens Kontext · Vision · Tools“**. Nur bestätigte
Fähigkeiten gehören hinein; fehlende Kontextgrößen dürfen nicht geschätzt
werden. Claude Desktop 2.37337.1 kürzt solche Texte auf 100 Unicode-Zeichen.
Die Sprache des Textes bestimmt das Gateway.

Die Gateway-Unterstützung für diese automatisch erzeugten Beschreibungen ist
eine zusätzliche Voraussetzung. Ohne `description` in `/v1/models` erscheint
für lokale Aliase kein solcher Text. Modelle, die ausschließlich in
`/anthropic/v1/models` stehen, erhalten über diesen Weg ebenfalls keine
Beschreibung. Die Skripte erzeugen keinen lokalen Beschreibungskatalog, da
Claude kein entsprechendes Feld in `inferenceModels` unterstützt.

Diese Zeile ist reine Anzeigeinformation. Sie setzt weder das Kontextlimit
noch die Kompaktierungsgrenze und aktiviert keine Modellfähigkeiten.

## Denkaufwand für Qwen 3.8 im Code-Tab wählen

Im **Code-Tab** das gewünschte Qwen-3.8-Modell auswählen und einen dieser
Befehle als eigene Nachricht absenden:

```text
/effort low
/effort medium
/effort xhigh
```

Jeweils nur einen Befehl senden. Die Auswahl gilt für die aktuelle Sitzung;
die nächste normale Anfrage verwendet den gewählten Denkaufwand. `xhigh`
entspricht dem Standard laut Qwen-3.8-Modellkarten. Für diesen Standard
ausdrücklich `/effort xhigh` verwenden: Claude Codes `/effort auto` kann bei
einem Gateway-Alias stattdessen `high` wählen. `high` und `max` gehören nicht
zu den drei unterstützten Qwen-3.8-Werten. Die Effort-Auswahl ist kein
Ein-/Ausschalter für Thinking.

Dafür am verwendeten Gateway-Token die **Claude-Code-Effort-Kompatibilität**
aktivieren (`claude_effort_compatibility: true`). Dieser Schalter ist unabhängig
von den Modell-Aliasen und standardmäßig aus. Er wird über eine berechtigte
Portal-Sitzung oder einen entsprechend berechtigten Admin-Token verwaltet;
die Setup-Skripte ändern keine Token-Einstellungen im Gateway.

Bei nativen Messages-Anfragen an llama.cpp oder vLLM ergänzt das Gateway die
gewählte Stufe aus `output_config.effort` als
`chat_template_kwargs.reasoning_effort`. Der native `/v1/messages`-Pfad bleibt
erhalten. Für entsprechende Routen im Übersetzungsmodus wird die Stufe ebenfalls
an das lokale Backend weitergegeben. Das Backend und das geladene Chat-Template
müssen die drei Werte unterstützen. Eine Claude-Code-Erfolgsmeldung bestätigt
zunächst nur die lokale Auswahl; das Setup-Paket allein aktiviert die
Gateway-Funktion nicht.

Claude Desktop 2.37337.1 bietet für solche lokalen Aliase keinen über das
Gateway-Profil konfigurierbaren grafischen Effort-Regler. Die Skripte ergänzen
deshalb keine wirkungslosen Thinking-Felder. Der Code-Tab lädt seine
Slash-Befehle aus dem eingebundenen Claude Code. Mit Version 2.1.295 wurden
die drei Befehle über dessen SDK-Protokoll mit einem lokalen Testserver
geprüft: Der Befehl selbst erzeugt keine Modellanfrage; die nachfolgende
Anfrage enthält genau den ausgewählten Wert. Die Desktop-Oberfläche selbst
wurde dabei nicht durchgeklickt. Diese Anleitung gilt für den Code-Tab;
andere Tabs und App-Versionen können abweichen.

## Voraussetzungen

- Claude Desktop ist installiert. Für den späteren Updater besteht ein aktives
  Gateway-Profil; das Setup kann es erstmals anlegen.
- Eine eigene Gateway-Adresse und ein eigener statischer Gateway-Token liegen
  vor. Unterstützt werden `Authorization: Bearer` und `x-api-key`.
- Für lokale Modelle ist die automatische Aliasfunktion für diesen Token am Gateway aktiviert.
  Die angebotenen Aliase besitzen eine von Claude akzeptierte `id` und das
  oberste Feld `original_model_id` mit der ursprünglichen Modell-ID.
- Das Gateway bietet `GET /anthropic/v1/models` an. `GET /v1/models` liefert
  ergänzende Kontextgrößen und Fähigkeiten, sofern diese verfügbar sind,
  sowie gegebenenfalls `description` für Claudes Modellanzeige.
- Python 3.9 oder neuer ist über `python3` (macOS) beziehungsweise `py -3` oder
  `python` (Windows) erreichbar.

Die Skripte legen weder Gateway-Tokens noch Aliasregeln an. Bei der Weitergabe
nur diese Anleitung, die vier Skripte und optional ihre Tests teilen.
Konfigurationen, Manifest und Sicherungen aus dem eigenen Benutzerkonto gehören
nicht in das Paket. Jede Person verwendet beim Setup ihre eigenen Zugangsdaten.

## Ablage und Aufruf unter macOS

Die beiden Skriptdateien können auch unter `~/.claude/scripts/` abgelegt werden.
Ein anderer Ablageort funktioniert ebenfalls, wenn der Befehl angepasst wird.

Ersteinrichtung an diesem Ablageort:

```sh
python3 "$HOME/.claude/scripts/setup_desktop_gateway.py"
```

Änderungen zunächst ohne Schreibzugriffe anzeigen:

```sh
python3 "$HOME/.claude/scripts/update_desktop_gateway_models.py" --dry-run
```

Anschließend anwenden:

```sh
python3 "$HOME/.claude/scripts/update_desktop_gateway_models.py"
```

## Ablage und Aufruf unter Windows

Die beiden Skriptdateien können unter `%USERPROFILE%\.claude\scripts\`
abgelegt werden. Die Ersteinrichtung in PowerShell lautet:

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\setup_desktop_gateway.py"
```

Die spätere Aktualisierung zunächst als Vorschau:

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\update_desktop_gateway_models.py" --dry-run
```

Anschließend anwenden:

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\update_desktop_gateway_models.py"
```

Falls der Python-Launcher `py` nicht installiert ist, dieselben Befehle mit
`python` anstelle von `py -3` verwenden. Mit `python --version` prüfen, dass
mindestens Python 3.9 ausgeführt wird. Die Anführungszeichen sind auch bei
Benutzerverzeichnissen mit Leerzeichen erforderlich.

Nach einer Änderung der Desktop-Konfiguration Claude vollständig beenden und
neu starten. Das Skript startet die App nicht selbst neu. Es installiert keine
Automatisierung und keinen Hintergrunddienst.

## Die richtige Desktop-Konfiguration auswählen

Die Konfigurationsbibliothek enthält `_meta.json`. Deren `appliedId` bestimmt
die aktive Profildatei `<appliedId>.json`; `entries` enthält die Profil-IDs und
Namen. Der Updater verwendet dieses aktive Profil. Das Setup legt bei Bedarf
ein UUID-Profil an und aktiviert es; übrige Profile werden nicht bearbeitet.

Die im App-Code von Claude Desktop 2.37337.1 belegten Standardpfade sind:

| System | Konfigurationsbibliothek |
|---|---|
| macOS, Gateway-Modus | `~/Library/Application Support/Claude-3p/configLibrary` |
| Windows, aktueller Gateway-Modus | `%LOCALAPPDATA%\Claude-3p\configLibrary` |
| Windows, älterer Speicherort | `%APPDATA%\Claude-3p\configLibrary` |

Unter Windows ist `LOCALAPPDATA` der aktuelle Speicherort. `APPDATA` bezeichnet
hier den älteren Roaming-Pfad, aus dem die untersuchte App migriert. Sobald der
Ordner `%LOCALAPPDATA%\Claude-3p` existiert, verwenden die Skripte dessen
Bibliothek, auch wenn dort noch keine `_meta.json` liegt. Claude migriert aus
Roaming nur, wenn dieser gesamte Local-Ordner fehlt; nur dann wird eine
vorhandene Roaming-Bibliothek gewählt. Bei einer frischen Einrichtung ohne
Bibliothek ist Local das Ziel. Bei Unsicherheit den gewünschten Ordner
ausdrücklich angeben.

Wurde Claude mit `CLAUDE_USER_DATA_DIR` gestartet, ist dessen Wert direkt das
App-Datenverzeichnis: Die Bibliothek liegt in `<CLAUDE_USER_DATA_DIR>/configLibrary`,
ohne zusätzlichen Suffix `-3p`. Das gilt auch für einen eigens gewählten
Speicherort. Die Variable muss auch beim Aufruf des Skripts gesetzt sein;
alternativ `--config-library` verwenden. Explizite Pfadargumente haben Vorrang.

`~/Library/Application Support/Claude/configLibrary` beziehungsweise
`%APPDATA%\Claude\configLibrary` sind keine bestätigten Standardpfade des
Gateway-Modus dieser Version. Falls eine andere Installation dort tatsächlich
eine Bibliothek mit `_meta.json` und dem gewünschten Gateway-Profil verwendet,
kann sie mit `--config-library` ausdrücklich ausgewählt werden. Bei weiteren
Installationsvarianten oder anderen Betriebssystemen ebenfalls den tatsächlichen
Pfad angeben.

Beispiel mit expliziter Bibliothek unter macOS:

```sh
python3 "$HOME/.claude/scripts/update_desktop_gateway_models.py" \
  --config-library "$HOME/Library/Application Support/Claude-3p/configLibrary" \
  --dry-run
```

Beispiel mit expliziter Bibliothek unter Windows:

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\update_desktop_gateway_models.py" --config-library "$env:LOCALAPPDATA\Claude-3p\configLibrary" --dry-run
```

Mit `--config` kann stattdessen direkt eine einzelne Gateway-Profildatei
gewählt werden. Den Platzhalter durch den tatsächlichen Dateinamen ersetzen:

```sh
python3 "$HOME/.claude/scripts/update_desktop_gateway_models.py" \
  --config "/Pfad mit Leerzeichen/zur/Gateway-Profildatei.json" --dry-run
```

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\update_desktop_gateway_models.py" --config "C:\Pfad mit Leerzeichen\Gateway-Profildatei.json" --dry-run
```

## Optionen und Ausgabedateien

| Argument | Zweck |
|---|---|
| `--dry-run` | Änderungen anzeigen, keine Dateien oder Sicherungen schreiben. |
| `--setup` | Desktop-Setup: direkt einrichten, Aktionsmenü überspringen. |
| `--update` | Desktop-Setup: Modellkatalog mit gespeicherten Zugangsdaten aktualisieren. |
| `--gateway on\|off` | Desktop-Setup: gespeichertes Gateway ein-/ausschalten. |
| `--config PATH` | Nur Updater: eine Gateway-Profildatei direkt wählen. |
| `--config-library DIR` | Die Bibliothek wählen; Setup kann sie erstmals anlegen. |
| `--auth-scheme bearer\|x-api-key` | Bei der Einrichtung: Authentifizierung wählen, Standard `bearer`; nicht mit `--gateway` kombinierbar. |
| `--manifest PATH` | Einen anderen Pfad für die Zuordnungsdatei wählen. |
| `--backup-dir DIR` | Ein anderes Verzeichnis für Sicherungen wählen. |
| `--timeout SECONDS` | Zeitlimit für die HTTP-Abfragen einstellen. |

Standardmäßig liegen die Begleitdateien im Home-Verzeichnis:

| Datei/Verzeichnis | macOS | Windows |
|---|---|---|
| Zuordnungsdatei | `~/.claude/desktop-gateway-models.json` | `%USERPROFILE%\.claude\desktop-gateway-models.json` |
| Sicherungen | `~/.claude/backups/desktop-gateway-sync-TIMESTAMP/` | `%USERPROFILE%\.claude\backups\desktop-gateway-sync-TIMESTAMP\` |

Für das Setup beginnt der Sicherungsname mit `desktop-gateway-setup-`,
für Änderungen durch den Umschalter mit `desktop-gateway-switch-`.
Die Datei `state.json` in dieser Sicherung nennt die Zielpfade, die Namen der
Originalkopien und Dateien, die vorher nicht existierten.

Das Manifest enthält die Alias-Zuordnung mit `id`, `target`, `label`,
`context_length` und gegebenenfalls `capabilities`, aber keine Zugangsdaten.
Claude liest seine Modellauswahl aus der aktiven Desktop-Konfiguration, nicht
aus diesem Manifest.

## Was beim Abgleich passiert

`/anthropic/v1/models` ist für die Modellauswahl maßgeblich. `/v1/models`
ergänzt bekannte Kontextgrößen und Fähigkeiten im Manifest. Das Skript sendet
nur GET-Anfragen an diese Modellendpunkte; Portal- und Token-Einstellungen am
Gateway werden nicht geschrieben.

Die gelieferte `id` wird unverändert zum `name` in `inferenceModels`.
`original_model_id` liefert die Originalzuordnung; Alias-Hashes werden nicht
neu berechnet. Originale lokale Einträge werden nicht zusätzlich aufgenommen,
wenn ihr geeigneter Alias bereits angeboten wird.

Enthält der Katalog lokale Modelle ohne einen von Claude akzeptierten Alias,
weist das Setup darauf hin, die automatischen Claude-Aliase für den eigenen
Token am Gateway zu aktivieren und anschließend den Updater zu starten. Ein
reines Anthropic-Angebot funktioniert ohne diese Aliasfunktion. Nicht mehr
angebotene bisherige lokale Aliase werden beim Setup gesondert gemeldet.

Eigene Anzeigenamen (`labelOverride`), weitere Modellfelder,
Familienzuordnungen und Family-Defaults bleiben erhalten. Originale Anthropic-
Modelle stehen zuerst; alle übrigen Modelle folgen alphabetisch nach
Anzeigenamen. Neue Modelle werden ergänzt und nicht mehr angebotene
entfernt. Die Desktop-Konfiguration verwendet danach die explizite Liste mit
`modelDiscoveryEnabled: true`. Claude fragt zusätzlich `/v1/models` ab und
ergänzt Beschreibungen anhand exakt passender IDs; die Discovery fügt der
expliziten Auswahl keine weiteren Modelle hinzu.

Bei Gruppen, deren `original_model_id` auf `-loaded` endet, bleibt `Loaded` im
Anzeigenamen sichtbar. Fehlt dieser Zusatz in einem bisherigen Anzeigenamen,
wird er einmal ergänzt.
MTP-Modelle zeigen `MTP` im automatisch erzeugten Kurzlabel; ältere automatisch
erzeugte Labels werden beim Aktualisieren korrigiert.

Bei HTTP- oder Katalogfehlern wird die maßgebliche Liste nicht durch ein leeres
Ergebnis ersetzt. Wenn lediglich die optionalen Zusatzdaten fehlen, meldet das
Skript dies. Es führt keine Inferenz- oder Werkzeugtests aus.

## Sicherungen und Dateischutz

Vor Änderungen werden die bisherigen Dateien im angegebenen Sicherungsordner
abgelegt. Bei unverändertem Ergebnis wird nichts geschrieben und keine neue
Sicherung angelegt. Konfiguration und Manifest werden jeweils atomar ersetzt;
die Dateien bilden keine gemeinsame Transaktion. Zwischenzeitliche
Inhaltsänderungen werden vor dem Ersetzen geprüft, damit parallele Änderungen
nicht unbemerkt überschrieben werden.

Das Setup prüft zusätzlich die Profilmetadaten und Deployment-Einstellungen.
Bei einem abgefangenen Schreibfehler versucht es bereits ersetzte Dateien auf
ihren vorherigen Stand zurückzusetzen und neue Dateien zu entfernen. Externe
Änderungen während dieser Rücknahme werden nicht überschrieben; bei einer
unvollständigen Rücknahme zeigt es den Sicherungsordner an. Ein Prozessabbruch
oder Stromausfall kann eine manuelle Wiederherstellung aus der Sicherung
erfordern. Claude während des Setups geschlossen halten.

Auf POSIX-Systemen wie macOS werden neue Sicherungs- und Ausgabedateien mit
Dateimodus `0600` angelegt. Unter Windows ist dieser Modus **keine NTFS-
Zugriffskontrollliste** und garantiert nicht dieselbe Zugriffsbeschränkung.
Dort gelten die Zugriffsrechte des Zielverzeichnisses; Konfiguration und
Sicherungen deshalb in einem nur für das eigene Benutzerkonto vorgesehenen
Ordner aufbewahren und die Windows-Berechtigungen bei Bedarf kontrollieren.

Sicherungen der Desktop- und CLI-Konfiguration enthalten den vorhandenen Gateway-Token.
Sie nicht weitergeben oder in ein öffentliches Repository aufnehmen. Das Skript
gibt den Token nicht auf der Konsole aus.

## Grenzen und Prüfstand

Claude übernimmt individuelle Kontextfenster, Vision oder Reasoning-Stufen
nicht automatisch aus den `context_length`-/`capabilities`-Feldern dieses
Gateway-Katalogs. Das Skript dokumentiert diese Angaben im Manifest, ergänzt
daraus aber keine nicht unterstützten Claude-Konfigurationsfelder. Tatsächliche
Modellkapazitäten und geeignete Kompaktierungsgrenzen bleiben gesondert zu
beachten.

Die Pfadangaben wurden am plattformübergreifenden Code von Claude Desktop
2.37337.1 nachvollzogen. Modusauswahl, Profilnamen und `deploymentDisplayName`
wurden zusätzlich am installierten Claude Desktop 6.6395.1 geprüft; die native
Modusentscheidung wurde isoliert für `3p → 1p → 3p` ausgeführt. Die laufende App
wurde dabei nicht umgeschaltet. Setup-Dateioperationen und Modellabfragen wurden unter
macOS mit temporären Dateien und einem lokalen Testserver geprüft. Eine echte
Ersteinrichtung einer frischen Claude-Installation wurde nicht ausgeführt;
ein nativer Windows-Test war nicht verfügbar. Eine andere App-Version oder
Installationsart kann andere Speicherorte verwenden. `--config-library` und
`--config` ermöglichen dann die ausdrückliche Auswahl.

Die automatisierten Tests prüfen unter anderem die Windows-Pfadauswahl,
Leerzeichen und Unicode in Pfaden sowie Dateioperationen ohne Unix-spezifische
APIs. Der Setup-Test prüft außerdem Erstinstallation, Profilaktivierung,
Domain-Namen, Umschaltung ohne Token-Abfrage oder Gateway-Zugriff, erhaltene
Profil- und Anmeldedateien, verdeckte Token-Eingabe, Abbruch, ungültige Modellantworten, parallele Änderungen
und Rücknahme nach Schreibfehlern. Beide Testdateien liegen neben den Skripten:

```sh
python3 "$HOME/.claude/scripts/test_update_desktop_gateway_models.py"
python3 "$HOME/.claude/scripts/test_setup_desktop_gateway.py"
```

```powershell
py -3 "$env:USERPROFILE\.claude\scripts\test_update_desktop_gateway_models.py"
py -3 "$env:USERPROFILE\.claude\scripts\test_setup_desktop_gateway.py"
```

Die zusätzliche Datei `scripts/test_cli_gateway.py` prüft Terminal-Setup,
Desktop-Import, genaue Modell-IDs, Beschreibungen, Authentifizierung,
Default-/Hilfsmodell-Zuordnungen, Sicherungen und wiederholte Aufrufe. Aufruf:

```sh
python3 scripts/test_cli_gateway.py
```

```powershell
py -3 scripts/test_cli_gateway.py
```

Die Tests verwenden temporäre Dateien und einen lokalen Testserver mit
synthetischen Zugangsdaten. Die echte Desktop-Konfiguration bleibt unverändert.
