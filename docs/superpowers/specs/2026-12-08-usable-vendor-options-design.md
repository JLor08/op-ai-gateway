# Nutzbare Anbieter in Auswahlfeldern

## Problem und Ziel

Die Anbieter-Verwaltung liefert eigene, verwaltbare und über Ressourcengruppen
nutzbare Konten. Token- und Anbietergruppen-Editoren verwenden diese Liste
ebenfalls. Damit lassen sich Konten auswählen, für die nur Verwaltungsrechte
bestehen; die serverseitige Speicherung lehnt sie anschließend ab.

In Auswahlfeldern sollen ausschließlich Anbieter erscheinen, die der jeweilige
Benutzer beziehungsweise Dienst verwenden darf. Die Anbieter-Verwaltung behält
ihren bisherigen Umfang.

## Entwurf

Ein eigener lesender Endpunkt
`GET /api/portal/vendor-accounts/usable` liefert `{ "data": [...] }`.
Ohne `service_id` gilt die Benutzeridentität des Aufrufers; mit `service_id`
autorisiert der Service zuerst den Zugriff wie bei der Token-Verwaltung dieses
Dienstes und prüft dann ausschließlich dessen Identität.

Die neue Service-Methode `ListUsableVendorAccounts` verwendet
`VendorAccountsForRouting` als gemeinsame Quelle für Ressourcengruppen,
Bereitstellungen und Freigabe-Schalter. Nur aktive Konten kommen in die
Auswahl; Abonnements bleiben bei deaktivierter Abonnement-Nutzung ausgeblendet.
Temporäre Auslastung, Kontingentverbrauch, Modellnamen und die gegenwärtige
Token-Policy beeinflussen die Auswahl nicht: Hier wird diese Policy erst vergeben.

Die Antwort verwendet die bestehende geheime-freie minimale Kontoansicht.
`is_owner` wird für die ausgewertete Identität gesetzt. Ein Service besitzt
keine Konten. Verwaltungsrechte des Aufrufers verleihen ihm keine zusätzliche
Nutzung und werden nicht an einen Dienst weitergereicht.

Persönliche API-Tokens, Chat-Sitzungsrechte, Anbietergruppen und Service-Tokens
laden diese Liste anstelle der Verwaltungsliste. Gruppen filtern weiterhin nach
dem passenden Anbieter. Bereits gespeicherte Gruppenmitglieder bleiben mit
ihrem Status sichtbar und entfernbar; das reine Öffnen eines Editors verändert
keine gespeicherte Policy. Ein Ladefehler darf niemals auf die breitere
Verwaltungsliste zurückfallen. Die Speicher- und Routing-Prüfungen bleiben auch
bei nachträglich entzogenen Berechtigungen wirksam.

## Alternativen

- Ein Frontend-Filter auf `share_level` oder `is_owner` kann Verwaltungsrecht
  und Nutzungsrecht nicht unterscheiden und eignet sich nicht für Dienste.
- Ein Nutzbarkeitsfeld an der Verwaltungsliste beantwortet nur die Frage für
  den Betrachter; für Service-Tokens wäre dennoch eine eigene Abfrage nötig.
- Eine gemeinsame, identitätsbezogene Auswahlliste beantwortet beide Fälle
  mit derselben Prüfung wie das Routing und wird deshalb empfohlen.

## Prüfung und Dokumentation

Backend-Regressionstests decken Verwaltungsrecht ohne Bereitstellung, direkte
Benutzer- und Gruppenbereitstellung, Service-Bereitstellung unabhängig vom
Aufrufer, fremde Dienste, deaktivierte Konten sowie Freigabe- und Abo-Schalter
ab. HTTP-Tests prüfen Authentifizierung, Methoden und den Service-Zugriff.
Frontend-Tests prüfen die Nutzung der neuen API in allen betroffenen Editoren,
Gruppen-Anbieterfilter und das Verhalten bei fehlgeschlagenem Laden.

Die kanonischen Dokumente zu Anbieter-Konten und zur API-Oberfläche sowie die
OpenAPI-Beschreibung werden im selben Branch aktualisiert. Abschließend laufen
gezielte und vollständige Prüfungen einschließlich des verfügbaren lokalen
Sonar-Gates. Branch-Arbeitsdokumente werden vor dem PR entfernt.
