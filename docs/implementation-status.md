# Arbeitsstand: nutzbare Anbieter-Auswahl

- Branch: `fix/usable-vendor-options`, Basis `origin/main` `6168ae95` (inklusive Storage- und Strata-Merges).
- Benutzerwunsch: In Anbietergruppen und API-Token-Auswahl nur tatsächlich
  nutzbare Anbieter anbieten. Auslöser war ein verwaltbares Konto ohne
  Bereitstellung der Ressourcengruppe zur Nutzung.
- Diagnose abgeschlossen: `VendorAccountsForRouting` ist die kanonische
  Nutzungsprüfung. Alle Editoren laden bislang `ListVendorAccounts`, die breitere
  Verwaltungsmenge.
- Entwurf im branch-lokalen Spezifikationsordner abgelegt.
- Entwurf vom Benutzer mit „ok“ freigegeben. Umsetzung läuft testgetrieben.
- Vorherige fokussierte Tests für Freigaben und Token-Zugriff auf der Basis
  erfolgreich. Go 1.26.5 lokal vorhanden.
- Plan im branch-lokalen Planungsordner abgelegt. Backend-Service und HTTP-Endpunkt samt Regressionstests umgesetzt und grün. Frontend-Umstellung läuft; kanonische Dokumentation aktualisiert. Nächster Schritt: vollständige Prüfungen und unabhängiges Review.

- Backend-Entwurfs- und Qualitätsreview ohne Befunde abgeschlossen; zusätzliche
  Prüfungen für Token-Delegierte, Leseausfälle und leere Service-IDs ergänzt.
- Vollständiger Go-Lauf: Gateway-Paket grün; Portal-Guard verlangt die explizite
  Klassifizierung der neuen Service-Methode. Als lesender Routing-Grant klassifiziert.
- Sonar-Server läuft; nativer Scanner installiert. Coverage/Gate und Basis-E2E laufen.

- Frontend-Commit: `9b93b3ab`. Erweiterte Auswahl- und Anbieteransicht-Tests:
  1.116 erfolgreich; zusätzliche API/Service-Randfälle 42 erfolgreich.
  Build, ESLint und Prettier für die Änderungen erfolgreich.
- Alle 17 Basis-Browser-E2E-Tests erfolgreich. Vollständiges Portal-Paket nach
  Klassifizierung ebenfalls erfolgreich. Gateway-Connect vollständig grün.
- Neue Quelle des Backend-Zugriffs liefert minimale DTOs; reine Verwaltung
  bleibt von der Nutzungs-Auswahl getrennt. Service-IDs werden nicht auf die
  Identität des Verwalters zurückgeführt, auch nicht bei explizit leerem Wert.

- Abschließendes Qualitätsreview fand P2: neue aktive Auswahl darf gespeicherte
  Opt-ins zu vorübergehend deaktivierten Konten nicht löschen. Korrektur läuft:
  unveränderte Token-Policy beim PATCH auslassen; Auswahlantwort nennt zusätzlich
  die noch gewährten, vorübergehend inaktiven IDs zum Erhalt gespeicherter Einträge.
- Sonar-Standardlauf meldet bisher einen Fehler im unveränderten ResourceGroupsView-
  Test (Bereitstellungen), Diagnose nach vollständigem Testergebnis.
