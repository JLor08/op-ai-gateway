# Codex mit einem eigenen Gateway einrichten

`setup_gateway.py` fragt die Gateway-URL und den Token ab, richtet den Provider
in der eigenen Codex-Konfiguration ein und aktiviert einen geprüften
Modellkatalog. Über dasselbe Setup lässt sich anschließend zwischen Gateway
und normalem OpenAI-Account wechseln. `update_model_catalog.py` aktualisiert
den Gateway-Katalog später.
Beide Skripte funktionieren ohne zusätzliche Python-Pakete und sind zum
Weitergeben gedacht. Diese Anleitung enthält nur Platzhalter.

## Voraussetzungen

- Python **3.9 oder neuer**.
- Eine aktuelle Codex-Desktop-App; eine separate CLI-Installation ist nicht
  erforderlich. Die Skripte verwenden deren mitgelieferte Codex-Programmdatei.
  Unter Windows die App nach der Installation einmal starten, damit sie ihren
  lokalen Programmordner anlegen kann; vor dem Setup wieder beenden.
  Alternativ funktioniert eine native Codex-CLI. Die verwendete Version muss
  `debug models --bundled`, `debug models`, `app-server --stdio`, `config/read`
  und `config/batchWrite` unterstützen.
- Ein Gateway mit **Responses-API** und einem Modell-Endpunkt `/v1/models`.
- `scripts/setup_gateway.py` und `scripts/update_model_catalog.py` müssen im
  selben Ordner bleiben. Die Skripte können aus einem beliebigen Ordner laufen.

Ziel ist immer die eigene Codex-Konfiguration: `CODEX_HOME`, falls gesetzt,
sonst `~/.codex` unter macOS bzw. `%USERPROFILE%\.codex` unter Windows. Die
Skripte enthalten keine festen Benutzerpfade. Beim Setup überschreibt
`--codex-home PFAD` dieses Ziel; die Desktop-App muss dasselbe Verzeichnis
verwenden. Bei späteren Updates dafür ebenfalls `CODEX_HOME` setzen.

## Erstmaliges Setup

Die Desktop-App vor dem Setup vollständig beenden. Im entpackten Verzeichnis
in einem interaktiven Terminal ausführen:

macOS:

```sh
python3 --version
python3 scripts/setup_gateway.py
```

Windows/PowerShell:

```powershell
py -3 --version
py -3 scripts/setup_gateway.py
```

Falls `py` fehlt, `py -3` durch `python` ersetzen, sofern `python --version`
mindestens 3.9 meldet. Ein Doppelklick auf die Python-Datei ist für die verdeckte
Token-Eingabe nicht vorgesehen.

1. Im Menü **1 – Gateway einrichten / URL und Token ändern** wählen.
   Alternativ überspringt `--setup` dieses Menü.
2. Gateway-URL eingeben, zum Beispiel `https://gateway.example`,
   `https://gateway.example/v1` oder `https://gateway.example/v1/models`.
   Daraus wird `https://gateway.example/v1`. Ein Präfix wie
   `https://gateway.example/proxy/v1` ist ebenfalls möglich. HTTP ist nur für
   `localhost` und Loopback-IP-Adressen zulässig. URL-Zugangsdaten, Query und
   Fragment werden abgelehnt; Weiterleitungen werden nicht verfolgt.
3. Token eingeben. Die Eingabe bleibt unsichtbar. Wenn das Terminal kein
   verborgenes Einlesen erlaubt, bricht das Setup ab. Es gibt kein
   `--token`-Argument und der Token gehört nicht in die Shell-Befehlszeile.
4. Nach erfolgreichem Setup die Desktop-App neu starten und einen neuen Chat
   öffnen. Weitere Modelle lassen sich in der Modellauswahl wählen.

Das Setup speichert den Token lokal als `experimental_bearer_token` in
`config.toml`, damit die GUI auch nach einem Neustart funktioniert. Unter macOS
werden private Dateirechte gesetzt; unter Windows wird eine explizite ACL für
den aktuellen Benutzer und SYSTEM verwendet. **Konfiguration und Sicherungen
können Tokens enthalten und dürfen nicht weitergegeben werden.** OpenAI empfiehlt
für andere Einsatzfälle `env_key`; hier vermeidet die lokale Speicherung eine
Abhängigkeit von den Umgebungsvariablen eines gestarteten Terminals.

Der angezeigte Provider-Name wird aus der Domain erzeugt: Aus
`https://api.gateway-example.net/v1` wird `api_gateway_example_net`.
Die Umwandlung verwendet Kleinbuchstaben, Ziffern und Unterstriche; URL-Pfade
und Ports sind nicht Teil des Namens. Internationale Domains werden zunächst
in Punycode umgewandelt. Bei einer führenden Ziffer oder reservierten Codex-ID
wird `gateway_` vorangestellt.

Ein geeigneter bereits gewählter Gateway-Provider behält seine ID;
bei einer neuen Einrichtung dient der Domain-Name auch als Provider-ID.
Bereits belegte IDs für andere Adressen erhalten einen freien Zahlensuffix
wie `_2`. `--provider MEIN_PROVIDER` wählt ausdrücklich eine eigene ID.
Auch bei einem erneuten Setup wird der angezeigte Name aus der eingegebenen
Domain aktualisiert. Bestehende Provider-Optionen bleiben erhalten, außer dem
Namen und den ersetzten Verbindungs- und Authentifizierungswerten: URL, Responses-Protokoll,
Token sowie konkurrierende `env_key`-/Helper-/OAuth-Anmeldung und
Authorization-/API-Key-Header. Andere Provider und fremde TOML-Einstellungen
bleiben erhalten. Codex selbst bearbeitet TOML und bewahrt dabei Kommentare und
die Schreibweise unbetroffener Optionen.

Bei Wechsel von Host, Protokoll oder Port werden auch bisherige Query-Parameter
und eigene HTTP-/Umgebungsheader entfernt: Sie könnten weitere Zugangsdaten des
alten Dienstes enthalten. Bei unveränderter Adresse bleiben zusätzliche
Routing-Header und Query-Parameter erhalten; konkurrierende bekannte
Authentifizierungsheader werden dennoch entfernt.

Das bisherige Gateway-Standardmodell bleibt gewählt, sofern das Gateway es anbietet.
Bei einer neuen Gateway-Einrichtung wird `qwen3.8-best-loaded` bevorzugt, falls
angeboten. Sonst wird ein Modell anhand der Katalogpriorität gewählt.
`--model MODELL_ID` wählt es ausdrücklich. Eine nicht unterstützte bisherige
Reasoning-Stufe wird durch die Vorgabe des gewählten Modells ersetzt oder
entfernt. `model_provider`, `model` und der absolute `model_catalog_json`-Pfad
werden automatisch gesetzt. Zusätzliche Profil- oder verwaltete Vorgaben können
die Konfiguration übersteuern; ein erkannter Konflikt bricht das Setup ab.
Das Setup richtet die Hauptdatei `config.toml` ein, keine separat gewählten
Profil-Dateien.

## Zwischen Gateway und normalem Account wechseln

Die Desktop-App beenden und `setup_gateway.py` erneut starten. Im Menü stehen
**2 – Gespeichertes Gateway aktivieren** und **3 – Normalen OpenAI-Account
verwenden (Gateway ausschalten)** zur Verfügung. URL und Token werden dabei
nicht erneut abgefragt. **0 – Abbrechen** beendet das Menü ohne Änderungen.

Direktbefehle unter macOS:

```sh
python3 scripts/setup_gateway.py --gateway off
python3 scripts/setup_gateway.py --gateway on
```

Unter Windows/PowerShell:

```powershell
py -3 scripts/setup_gateway.py --gateway off
py -3 scripts/setup_gateway.py --gateway on
```

Jede Zeile ist eine eigenständige Aktion: `off` wählt den normalen Account,
`on` das gespeicherte Gateway. Danach Codex neu starten und einen neuen Chat
öffnen. Falls noch keine Account-Anmeldung besteht, in Codex anmelden.
Das Script führt selbst keine Anmeldung oder Abmeldung aus und verändert
`auth.json` oder den Betriebssystem-Schlüsselbund nicht.

Bei der ersten Einrichtung werden die bisherigen Account-Einstellungen
gespeichert. Vor jedem Wechsel wird die gerade aktive Auswahl aktualisiert.
Damit bleiben die Modellwahl, Reasoning-Stufe, der Katalogpfad und gegebenenfalls
Review-Modell sowie manuelle Kontext-/Kompaktierungsgrenzen getrennt für beide
Modi erhalten. Andere Einstellungen und zwischenzeitliche Änderungen daran
bleiben bestehen; es wird keine alte Gesamtkonfiguration zurückkopiert.

Der Gateway-Provider samt Token bleibt in `config.toml` gespeichert und kann
später erneut aktiviert werden. Die lokale Datei `gateway-switch-state.json`
neben `config.toml` speichert nur die Einstellungen der beiden Modi, keine
Kopie der Zugangsdaten. Sie erhält dieselben privaten Dateirechte wie die
Konfiguration und sollte zusammen mit ihr aufbewahrt werden.

Für eine Einrichtung mit einer älteren Script-Version ist keine erneute
Token-Eingabe nötig: Beim ersten `--gateway off` wird das aktive Gateway
gespeichert. Weil die frühere Account-Auswahl nicht bekannt ist, verwendet
dieser erste Wechsel die OpenAI-Standardwerte ohne Gateway-Katalog. Danach
werden auch neue Account-Auswahlen für weitere Wechsel gemerkt.

Die Umschaltung sendet keine Anfragen an das Gateway und funktioniert auch,
wenn es gerade nicht erreichbar ist. Ein fehlender oder defekter Gateway-Katalog
verhindert das Ausschalten nicht; vor dem Wiedereinschalten muss der Katalog
wieder gültig sein. Profil- oder verwaltete Vorgaben, die den Wechsel verhindern,
führen zu einem Fehler vor der Installation. `--dry-run` ist auch beim Umschalten
möglich, zum Beispiel `--gateway off --dry-run`.

### Erst prüfen oder eine andere CLI verwenden

Beim Einrichten fragt `--dry-run` URL/Token ab, holt `/models` und prüft die vollständige
Konfiguration samt Katalog in einem temporären Verzeichnis. Das Zielverzeichnis
und seine Konfiguration werden dabei nicht angelegt oder verändert.

```sh
python3 scripts/setup_gateway.py --dry-run
python3 scripts/setup_gateway.py --codex "/pfad/zur/nativen/codex"
```

```powershell
py -3 scripts/setup_gateway.py --dry-run
py -3 scripts/setup_gateway.py --codex "C:\Pfad\zur\nativen\codex.exe"
```

Die CLI-Pfade sind **Platzhalter**. Normalerweise ist keine Pfadangabe nötig.
`--codex` hat Vorrang vor `CODEX_CLI_PATH`. Ein ausdrücklich angegebener,
ungültiger Pfad wird als Fehler gemeldet, damit nicht unbemerkt eine andere
Installation verwendet wird.

Ohne eigene Pfadangabe sucht das Skript unter Windows in dieser Reihenfolge:

1. Von der Desktop-App angelegte Programmordner unter
   `%LOCALAPPDATA%\OpenAI\Codex\bin`, einschließlich Versions-Unterordnern.
   Neuere Dateien werden zuerst geprüft; `.staging-*`-Ordner werden ausgelassen.
2. Übliche Installationsorte unter `%LOCALAPPDATA%`, `%ProgramFiles%` und
   den entsprechenden Programmverzeichnissen für andere Architekturen.
3. Für den aktuellen Benutzer registrierte Codex-/ChatGPT-Store-Pakete.
   Deren Installationsverzeichnis wird mit Windows PowerShell und
   `Get-AppxPackage` abgefragt, auch bei Installation auf einem anderen Laufwerk.
   Dafür sind keine Administratorrechte und keine PowerShell-Profile nötig.
4. Eine native Codex-Programmdatei im `PATH`.

Ist die Store-Abfrage nicht verfügbar, schlägt fehl oder dauert länger als
zehn Sekunden, wird die Suche über `PATH` fortgesetzt. Unter macOS werden
weiterhin `PATH`, `/Applications` und `~/Applications` berücksichtigt.
Die Suche verändert keine App-Dateien oder WindowsApps-Berechtigungen und
installiert keine weitere CLI. Bei ungewöhnlichen Installationsorten kann
weiterhin `--codex` oder `CODEX_CLI_PATH` verwendet werden. Windows-Wrapper
`.cmd`/`.bat` werden abgelehnt; benötigt wird die native `codex.exe` aus den
Programmressourcen, nicht die ausführbare Datei der grafischen Oberfläche.

Weitere Setup-Optionen: `--setup`, `--update`, `--url URL`, `--provider ID`, `--model ID`,
`--codex-home PFAD`, `--timeout SEKUNDEN` und `--help`. Bei der Einrichtung wird
der Token verdeckt abgefragt. `--url`, `--provider` oder `--model` starten direkt
die Einrichtung und lassen sich nicht mit `--gateway on/off` kombinieren.
Ein erfolgreicher Einrichtungslauf prüft den Modell-Endpunkt und die
Konfiguration; er sendet keine Inferenzanfragen.

## Katalog später aktualisieren

Im Setup-Menü **4 – Modellkatalog aktualisieren** wählen. Das verwendet die
gespeicherten Zugangsdaten ohne neue URL-/Token-Abfrage und behält den aktuellen
Modus bei. Im normalen Account-Modus verwendet das Menü das zuletzt gespeicherte
Gateway; es wird dabei nicht aktiviert. Mit `--dry-run` werden Änderungen nur
geprüft.

Direkt ohne Menü:

```sh
python3 scripts/setup_gateway.py --update
```

```powershell
py -3 scripts/setup_gateway.py --update
```

`--codex-home`, `--codex` und `--timeout` werden auch beim Menü-Update
berücksichtigt. `--update --provider PROVIDER_ID` wählt ausdrücklich ein
gespeichertes Gateway. `--url` und `--model` gehören zur Einrichtung und lassen
sich nicht mit `--update` kombinieren.

Der eigenständige Updater kann weiterhin verwendet werden:

Nach Änderungen am Gateway-Angebot oder einem Codex-Update aus demselben
entpackten Paket ausführen:

```sh
python3 scripts/update_model_catalog.py --dry-run
python3 scripts/update_model_catalog.py
```

```powershell
py -3 scripts/update_model_catalog.py --dry-run
py -3 scripts/update_model_catalog.py
```

Das Update liest den gespeicherten Provider und Token aus der Konfiguration.
Beim eigenständigen Updater während des normalen Account-Modus den gespeicherten
Gateway-Provider ausdrücklich mit `--provider PROVIDER_ID` angeben. Das Setup-Menü
übernimmt diese Auswahl aus den gemerkten Gateway-Einstellungen. Ein Katalog-Update
allein schaltet den Provider nicht um.
Die Skripte können alternativ im eigenen `CODEX_HOME/scripts` liegen:

```sh
codex_dir="${CODEX_HOME:-$HOME/.codex}"
python3 "$codex_dir/scripts/update_model_catalog.py"
```

```powershell
$codexDir = if ($env:CODEX_HOME) { $env:CODEX_HOME } else {
    Join-Path $env:USERPROFILE ".codex"
}
py -3 "$codexDir\scripts\update_model_catalog.py"
```

Auch der Updater akzeptiert `--codex`, `--provider`, `--timeout` und `--help`.
`--output DATEIPFAD` schreibt einen alternativen Katalog, aktiviert diesen aber
nicht automatisch. Ohne diese Option aktualisiert er
`CODEX_HOME/model_catalog-local.json`, das vom Setup bereits aktiviert wurde.
Danach die Desktop-App vollständig neu starten. Ein periodischer Hintergrundjob
wird nicht eingerichtet.

## Was synchronisiert wird

Die Gateway-Modell-IDs bleiben als `slug` erhalten. Neue lokale Modelle bekommen
kurze Anzeigenamen. Die vollständige Modell-ID steht am Anfang von
`description`, der Modellbeschreibung für den Tooltip. Kontextangaben und
Capabilities werden dort ebenfalls erläutert.

In der Codex-Auswahl stehen die eingebauten und neu entdeckten GPT-Modelle
oben. Die übrigen sichtbaren Modelle folgen alphabetisch nach Anzeigenamen.
Der Updater setzt dafür Katalogreihenfolge und `priority` gemeinsam.

Bestehende lokale Einstellungen, eigene Anzeigenamen und Reasoning-Optionen
bleiben erhalten. Bei Modell-IDs auf `-loaded` bleibt **Loaded** im Anzeigenamen
sichtbar. Bei MTP-Modellen bleibt **MTP** im automatisch erzeugten Kurzlabel;
ältere automatisch erzeugte Labels werden beim Update angepasst. Eigene
Anzeigenamen bleiben erhalten.

Gemeldete `context_length`-Werte werden übernommen. Fehlt die Kontextgröße,
bleibt der bestehende Wert erhalten. Für ein neues Modell ohne Angabe verwendet
das Skript vorläufig 32.768 Token und gibt einen Hinweis aus. Dieser Ersatzwert
ist keine Aussage über das tatsächliche Modelllimit; nach Abgleich mit der
Serverkonfiguration können `context_window` und `max_context_window` im Katalog
angepasst werden.

Bekannte OpenAI-Modelle erhalten die aktuellen Metadaten aus dem eingebauten
Katalog der verwendeten Codex-CLI. Nicht mehr vom Gateway gemeldete Modelle
bleiben ausgeblendet im Katalog erhalten. Der allgemeine Coding-Prompt für
lokale Modelle basiert ebenfalls auf dem eingebauten Katalog und verwendet eine
modellneutrale Einleitung.

### Vision und weitere Capabilities

Bei lokalen Modellen steuert `capabilities.vision` die Bildeingabe:

- `true` setzt `input_modalities` auf `["text", "image"]`.
- `false` entfernt Bildeingaben und deaktiviert `supports_image_detail_original`.
- Ein fehlendes Feld erhält die bisherige Einstellung; neue lokale Modelle
  starten mit Texteingaben.

Vision allein aktiviert nicht die Bilddetailstufe `original`. Bei bekannten
OpenAI-Routen bleibt die im eingebauten Codex-Katalog deklarierte
Vision-Unterstützung erhalten, auch wenn das Gateway `vision=false` meldet.

Der Tooltip zeigt die wirksame Bildeingabe-Einstellung und die gemeldeten
Fähigkeiten `image` (Bildgenerierung), `image_edit` (Bildbearbeitung) und
`trained_for_tool_use` (Tool-Nutzung). Diese Angaben aktivieren keine zusätzlichen
Codex-Werkzeuge. Insbesondere setzt Bildgenerierung keine Bildeingabe voraus.
Native Websuche, Responses Lite und das Freeform-Patch-Werkzeug werden für lokale
Modelle nicht automatisch als unterstützte Zusatzfähigkeiten eingetragen.

### Reasoning bei Qwen 3.8

Neue Qwen-3.8-Einträge erhalten folgende Auswahl, mit `xhigh` als Standard:

| API-Wert | Bedeutung |
| --- | --- |
| `none` | Thinking aus; direkte Antwort |
| `low` | Weniger Reasoning-Aufwand |
| `medium` | Mittlerer Reasoning-Aufwand |
| `xhigh` | Hoher Reasoning-Aufwand; Standard in den verlinkten Modellkarten |

Die verlinkten Modellkarten von Qwen3.8-27B und Qwen3.8-Flash-Next dokumentieren
`low`, `medium` und `xhigh`, aber kein separates `high` oder `max`. Das Abschalten
von Thinking wird dort über `chat_template_kwargs.enable_thinking=false`
beschrieben.

Codex sendet über die Responses-API `reasoning.effort`. Das Gateway muss diese
Werte einschließlich `none` auf die jeweilige Modellroute übersetzen. Die
Auswahl im Katalog allein bestätigt diese Unterstützung nicht. Die wirksamen
Stufen hängen vom Gateway, dem Modell und dessen Serving-Konfiguration ab.

## Sicherungen und Fehler

Das Setup erstellt und validiert zunächst den vollständigen Katalog und die
Konfiguration in einem privaten temporären Verzeichnis. Erst danach installiert
es den Katalog, die gemerkten Einstellungen in `gateway-switch-state.json`
und zuletzt die Konfiguration, jeweils per atomarem Dateitausch. Beim Umschalten
werden nur die gemerkten Einstellungen und die Konfiguration installiert.
Vorherige Dateien werden unter `CODEX_HOME/backups/gateway-setup-…/` gesichert;
`restore-info.json` vermerkt auch ursprünglich fehlende Dateien. Bei Fehlern
zwischen den Dateitauschen werden eigene Änderungen soweit möglich
zurückgenommen. Nachträgliche Änderungen anderer Programme werden dabei nicht
überschrieben. Mehrere Dateien bilden keine gemeinsame Betriebssystem-Transaktion:
bei Stromausfall oder einem gemeldeten Wiederherstellungsfehler die Sicherung
verwenden. Deshalb die App während des Setups geschlossen halten.

Bei unveränderten Dateien entsteht keine zusätzliche Sicherung. Leere oder
ungültige Gateway-Antworten, Abruf- und Validierungsfehler verändern die
Zieldateien nicht. Ein erkannter gleichzeitiger Edit bricht den Lauf ab.
Der Updater sichert ausschließlich den bisherigen Katalog unter
`backups/model-catalog-sync-…/` neben der Zieldatei; er ändert `config.toml` nicht.

Zur Wiederherstellung die App beenden und die gesicherten Dateien an ihre in
`restore-info.json` genannten ursprünglichen Pfade kopieren. War eine Datei
vorher nicht vorhanden, die vom Setup neu angelegte Datei entfernen. Danach
Codex neu starten. Sicherungen können Zugangsdaten enthalten.

Bei Fehlern zuerst `--dry-run` verwenden. `CODEX_HOME`, die gewählte native CLI
und die Gateway-URL prüfen. Das Skript zeigt keine CLI-Rohdiagnosen an, weil
diese Konfigurationswerte und Zugangsdaten enthalten könnten. Das Setup kann
erneut ausgeführt werden, um URL oder Token zu ändern.

## Tests und Plattformstatus

Die mitgelieferten Tests verwenden ausschließlich Test-Tokens, temporäre
Verzeichnisse und einen lokalen HTTP-Server. Integrationstests verwenden eine
vorhandene native Codex-CLI; fehlt sie, werden diese Tests übersprungen.

```sh
python3 scripts/test_setup_gateway.py
python3 scripts/test_update_model_catalog.py
```

```powershell
py -3 scripts/test_setup_gateway.py
py -3 scripts/test_update_model_catalog.py
```

Der Setup-Ablauf wurde unter macOS mit der nativen CLI und einem lokalen
Test-Gateway geprüft, einschließlich TOML-Erhaltung, bestehender
Gateway-Konfiguration, Domain-Namen, Wechsel in beide Richtungen, getrennten
Modellwahlen, unveränderter Anmeldung, Dry-run und Rücknahme bei Schreibfehlern. Die Windows-Suche
wird mit temporären Installationsverzeichnissen sowie simulierten Store-Antworten
und ACL-Aufrufen geprüft. Abgedeckt sind unter anderem Versions-Unterordner,
unfertige Extraktionen, Leerzeichen, Store-Installationsorte und ein Ausfall
der PowerShell-Abfrage. **Ein nativer Windows-Test steht noch aus.** Ein
erfolgreicher Kataloglauf bestätigt nicht Streaming, Werkzeugaufrufe oder alle
Fähigkeiten jeder einzelnen Gateway-Modellroute.

## Weiterführende Dokumentation

- [OpenAI Docs: Konfiguration über den App-Server](https://learn.chatgpt.com/docs/app-server)
- [OpenAI Docs: Konfigurationsreferenz](https://learn.chatgpt.com/docs/config-file/config-reference)
- [OpenAI Docs: Modellkatalog für eigene Gateway-Namen](https://learn.chatgpt.com/docs/enterprise/roll-out-a-gateway#use-a-model-catalog-for-custom-names)
- [Qwen: Modellkarte Qwen3.8-27B](https://huggingface.co/Qwen/Qwen3.8-27B)
- [Qwen: Modellkarte Qwen3.8-Flash-Next](https://huggingface.co/Qwen/Qwen3.8-Flash-Next)
