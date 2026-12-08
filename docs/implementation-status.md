# Arbeitsstand: nutzbare Anbieter-Auswahl

- Branch: `fix/usable-vendor-options`, Basis `8c344b71`.
- Benutzerwunsch: In Anbietergruppen und API-Token-Auswahl nur tatsächlich
  nutzbare Anbieter anbieten. Auslöser war ein verwaltbares Konto ohne
  Bereitstellung der Ressourcengruppe zur Nutzung.
- Diagnose abgeschlossen: `VendorAccountsForRouting` ist die kanonische
  Nutzungsprüfung. Alle Editoren laden bislang `ListVendorAccounts`, die breitere
  Verwaltungsmenge.
- Entwurf: `docs/superpowers/specs/2026-12-08-usable-vendor-options-design.md`.
- Bisher nur Entwurf; keine Implementierung. Entwurfsfreigabe steht aus.
- Vorherige fokussierte Tests für Freigaben und Token-Zugriff auf der Basis
  erfolgreich. Go 1.26.5 lokal vorhanden.
- Nächster Schritt: Entwurf abstimmen, Implementierungsplan und TDD.
