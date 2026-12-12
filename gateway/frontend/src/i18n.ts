// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { formatRateX, isAudioConcurrencyLimit, type AudioConcurrencyLimit } from './audioFigures';

export type Locale = 'de' | 'en';

type PortalMessageValue =
  | string
  | ((a: string) => string)
  | ((a: string, b: string) => string)
  | ((a: string, b: number) => string)
  | ((a: number) => string)
  | ((a: number, b: number) => string)
  | ((a: number, b: string) => string)
  | ((a: AudioConcurrencyLimit | '') => string)
  | ((a: number, b: AudioConcurrencyLimit | '') => string)
  | ((a: number, b: number, c: number | null) => string)
  | ((a: number, b: number, c: number) => string)
  | ((a: string, b: string, c: string) => string)
  | ((a: string, b: string, c: string, d: string, e: boolean) => string)
  | ((a: string, b: number, c: number) => string)
  | ((a: string, b: number, c: number, d: number) => string);

// A measured startup in ms as the launch-spec form names it (#340), shared by
// runtimeSpecMeasuredStartup and the start of runtimeSpecAutoIdleTimeout. 0 is
// "nothing measured yet", never a startup of zero seconds.
function measuredStartupDe(startupMs: number): string {
  return startupMs > 0
    ? `Gemessene Startzeit: ${(startupMs / 1000).toLocaleString('de-DE', { maximumFractionDigits: 1, useGrouping: false })} s`
    : 'Startzeit noch nicht gemessen';
}

function measuredStartupEn(startupMs: number): string {
  return startupMs > 0
    ? `Measured startup: ${(startupMs / 1000).toLocaleString('en-US', { maximumFractionDigits: 1, useGrouping: false })} s`
    : 'Startup not measured yet';
}

// The real-time concurrency an audio ramp measured (#340), as a figure, in
// every language: only a ramp stopped by performance measured a ceiling (0:
// not even one stream kept up with real time); one stopped by resources or by
// its cap ended before the model ran out of speed, so its count is a lower
// bound. Without one of the three limits ('' -- or one this build does not
// know) no ramp result stands behind the count: it is unknown, never a lower
// bound. (A cell of the models catalog shows that as a dash.)
function audioConcurrencyFigure(
  k: number,
  limit: AudioConcurrencyLimit | '',
  words: { notRealtime: string; unknown: string },
): string {
  switch (limit) {
    case 'performance':
      return k > 0 ? String(k) : words.notRealtime;
    case 'resources':
    case 'cap':
      return `≥ ${k}`;
    default:
      return words.unknown;
  }
}

function audioFigureDe(k: number, limit: AudioConcurrencyLimit | ''): string {
  return audioConcurrencyFigure(k, limit, {
    notRealtime: 'nicht echtzeitfähig',
    unknown: 'unbekannt',
  });
}

function audioFigureEn(k: number, limit: AudioConcurrencyLimit | ''): string {
  return audioConcurrencyFigure(k, limit, { notRealtime: 'not real-time', unknown: 'unknown' });
}

// Why an audio ramp stopped, named once per language for the mapping editor's
// choice and the benchmark result line; '' (or a limit this build does not
// know) is unknown.
function audioLimitDe(limit: AudioConcurrencyLimit | ''): string {
  switch (limit) {
    case 'performance':
      return 'Leistung (gemessene Obergrenze)';
    case 'resources':
      return 'Ressourcen (Untergrenze: kein Platz für eine weitere Instanz)';
    case 'cap':
      return 'Höchstzahl erreicht (Untergrenze: Instanz- oder Messobergrenze)';
    default:
      return 'Unbekannt';
  }
}

function audioLimitEn(limit: AudioConcurrencyLimit | ''): string {
  switch (limit) {
    case 'performance':
      return 'Performance (a measured ceiling)';
    case 'resources':
      return 'Resources (a lower bound: no room for another instance)';
    case 'cap':
      return 'Cap reached (a lower bound: the instance or ramp maximum)';
    default:
      return 'Unknown';
  }
}

// What the count beside a limit is, said where the mapping editor asks for
// it: with performance a measured ceiling, whose 0 is "not real-time" even
// for one stream alone; with resources or the cap a lower bound, whose 0
// reads "≥ 0". Without a limit no count is saved at all.
function audioCountRequiredDe(limit: AudioConcurrencyLimit | ''): string {
  const what =
    'Gehört zur gewählten Begrenzung: die letzte Stufe, die mit der Echtzeit Schritt hielt, als ganze Zahl von 0 bis 2147483647.';
  switch (limit) {
    case 'performance':
      return `${what} Bei „Leistung“ ist sie eine gemessene Obergrenze: 0 = ${audioFigureDe(0, limit)}, schon ein einzelner Strom ist zu langsam.`;
    case 'resources':
    case 'cap':
      return `${what} Mit dieser Begrenzung ist sie eine Untergrenze, denn die Messung endete, bevor das Modell zu langsam wurde: 0 heißt „${audioFigureDe(0, limit)}“.`;
    default:
      return 'Ohne Begrenzung wird keine Echtzeit-Parallelität gespeichert: Wählen Sie zuerst, wodurch die Messung begrenzt war.';
  }
}

function audioCountRequiredEn(limit: AudioConcurrencyLimit | ''): string {
  const what =
    'Required with the chosen limit: the last level that kept up with real time, a whole number from 0 to 2147483647.';
  switch (limit) {
    case 'performance':
      return `${what} With Performance it is a measured ceiling: 0 = ${audioFigureEn(0, limit)}, even one stream alone is too slow.`;
    case 'resources':
    case 'cap':
      return `${what} With this limit it is a lower bound, since the measurement ended before the model ran out of speed: 0 reads "${audioFigureEn(0, limit)}".`;
    default:
      return 'Without a limit no real-time concurrency is saved: first choose what limited the measurement.';
  }
}

const de = {
  dashboard: 'Dashboard',
  chat: 'Chat',
  apiTokens: 'API-Tokens',
  usage: 'Aktivität',
  models: 'Modelle',
  servers: 'AI Server',
  users: 'Benutzer',
  tools: 'Tools',
  toolsIntro: 'Werkzeuge für Administratoren.',
  management: 'Management',
  portalNavigation: 'Portal Navigation',
  gatewayMetrics: 'Gateway metrics',
  requests24h: 'Requests 24h',
  tokens24h: 'Tokens 24h',
  healthyHosts: 'Server gesund',
  latencyP95: 'Latenz p95',
  welcome: 'Willkommen im On-Prem AI Gateway',
  welcomeTo: 'Willkommen im',
  gatewayCheck: 'Gateway prüfen',
  gatewayToken: 'Gateway-Token',
  loading: 'Laden...',
  // Generic retry label for ResourceFallback: "failed to load" is a THIRD
  // state next to "loading" and "loaded", and it needs an action, not just a
  // toast that scrolls away.
  resourceRetry: 'Erneut versuchen',
  portalError: 'Portal API Fehler',
  connectionLostTitle: 'Verbindung verloren',
  connectionLostBody: 'Verbindung zum Server verloren. Wiederverbindung läuft…',
  unknownUser: 'Benutzer wird geladen',
  errorAuthInvalidToken: 'Ungültiger Gateway-Token',
  errorPortalTokenNameRequired: 'Token-Name ist erforderlich',
  errorRequestFailed: 'Anfrage fehlgeschlagen',
  errorRequestBodyTooLarge:
    'Die Anfrage ist zu groß: Ein Größenlimit des Gateways oder eines vorgeschalteten Proxys hat sie abgelehnt.',
  requests24hDetail: 'Ihre Anfragen',
  tokens24hDetail: 'Ihre Tokens',
  healthyHostsDetail: 'gesund / gesamt',
  latencyP95Detail: 'über Ihre Anfragen',
  liveModelRoutes: 'Live Model Routes',
  liveModelRoutesSubtitle: 'Aktive Modellpfade, Provider und Server-Status im Überblick.',
  tableModel: 'Modell',
  tableModelType: 'Typ',
  tableProvider: 'Provider',
  tableHost: 'Server',
  tableStatus: 'Status',
  tableActions: 'Aktionen',
  tableServerId: 'Server-ID',
  tableName: 'Name',
  tableApis: 'Verfügbar über',
  // The two "Available via" cells that list no flavor (ModelList.tsx): an
  // images-only row without an image verdict gets the note, a row with no
  // flavor at all gets the chip.
  modelFlavorsNoImageVerdict: 'kein Bild-Urteil',
  modelFlavorsNoImageVerdictTooltip:
    'Bildanfragen werden abgelehnt, solange das Modell kein „image: yes“-Urteil hat. Bei einer Gruppe braucht jedes Mitglied eines.',
  modelFlavorsNone: 'keine',
  modelFlavorsNoneTooltipModel: 'Dieses Modell wird unter keiner API angeboten.',
  modelFlavorsNoneTooltipGroup:
    'Keines der Mitglieder dieser Gruppe wird unter einer API angeboten.',
  modelFlavorsNoneTooltipAdmin:
    'Prüfe die API-Varianten und Modi der Anwendung und, bei einem vom Server-Agent gestarteten Modell, seine Runtime-Spezifikation.',
  tableModelLoaded: 'Geladen',
  tableModelOffered: 'Angeboten',
  tableModelLoading: 'Lädt',
  tableModelVision: 'Vision',
  tableScope: 'Scope',
  tableRequest: 'Request',
  tableToken: 'Token',
  tableTokens: 'Tokens',
  tableLatency: 'Latenz',
  health: 'Health',
  healthHealthy: 'Gesund',
  healthDegraded: 'Eingeschränkt',
  healthUnhealthy: 'Nicht verfügbar',
  healthUnknown: 'Unbekannt',
  tableAgent: 'Agent',
  agentStatusActive: 'Aktiv',
  agentStatusInactive: 'Inaktiv',
  agentStatusUnconfigured: 'Kein Agent',
  statusActive: 'Aktiv',
  statusWatch: 'Beobachten',
  statusStandby: 'Standby',
  statusSuccess: 'Erfolgreich',
  statusError: 'Fehler',
  statusDisabled: 'Deaktiviert',
  statusExpired: 'Abgelaufen',
  statusMaintenance: 'Wartung',
  privacy: 'Datenschutz',
  imprint: 'Impressum',
  sourceCode: 'Quelltext',
  terms: 'Nutzungsbedingungen',
  chatIntro:
    'Chat mit den aktiven Gateway-Modellen — Antworten streamen live, mit Markdown und Bildanhängen.',
  chatModel: 'Modell',
  chatStreamLabel: 'Chatverlauf',
  emptyChatMessage: 'Noch keine Nachrichten.',
  messageLabel: 'Nachricht',
  mockResponsePrefix: 'Mock response for',
  send: 'Senden',
  userRole: 'Sie',
  assistantRole: 'Gateway',
  tokensIntro: 'Aktive Portal- und API-Schlüssel für Gateway-Zugriffe.',
  tokenCreate: 'Token erstellen',
  tokenEditTitle: 'Token bearbeiten',
  tokenCreatedName: 'Codex Portal Token',
  oneTimeSecret: 'Einmaliger Token',
  copied: 'Kopiert!',
  tokenListTitle: 'Token-Liste',
  usageIntro: 'Letzte Gateway-Anfragen mit Token-, Server- und Latenz-Metadaten.',
  usageTableTitle: 'Usage Metadaten',
  stubIntro: 'Dieser Bereich wird in einem Folgeplan ausgebaut.',
  signIn: 'Anmelden',
  signInIntro: 'Bitte mit E-Mail und Passwort am Portal anmelden.',
  emailLabel: 'E-Mail',
  passwordLabel: 'Passwort',
  loginButton: 'Anmelden',
  loginTotpTitle: 'Zwei-Faktor-Bestätigung',
  loginTotpIntro: 'Gib den 6-stelligen Code aus deiner Authenticator-App ein.',
  loginTotpEnrollTitle: 'Zwei-Faktor einrichten',
  loginVerifyButton: 'Bestätigen',
  logout: 'Abmelden',
  profile: 'Profil',
  changePassword: 'Passwort ändern',
  currentPasswordLabel: 'Aktuelles Passwort',
  newPasswordLabel: 'Neues Passwort',
  confirmPasswordLabel: 'Passwort bestätigen',
  changePasswordButton: 'Passwort ändern',
  changePasswordSuccess: 'Passwort wurde geändert.',
  setPasswordTitle: 'Passwort festlegen',
  setPasswordIntro: 'Lege ein Passwort für deinen Zugang fest.',
  setPasswordButton: 'Passwort speichern',
  setPasswordSuccess: 'Passwort gesetzt. Du bist jetzt angemeldet.',
  passwordMismatch: 'Die Passwörter stimmen nicht überein.',
  totpTitle: 'Zwei-Faktor (TOTP)',
  totpIntro: 'Schütze dein Konto mit einem zeitbasierten Einmalcode (TOTP).',
  totpStatusEnabled: 'Zwei-Faktor-Authentifizierung ist aktiv.',
  totpStatusDisabled: 'Zwei-Faktor-Authentifizierung ist nicht eingerichtet.',
  totpEnrollButton: 'Einrichten',
  totpEnrollScanHint:
    'Scanne den QR-Code mit deiner Authenticator-App und gib anschließend den 6-stelligen Code ein.',
  totpSecretLabel: 'Geheimschlüssel (manuelle Eingabe)',
  totpQrAlt: 'TOTP-QR-Code',
  totpCodeLabel: 'Authenticator-Code',
  totpConfirmButton: 'Aktivieren',
  totpConfirmSuccess: 'Zwei-Faktor-Authentifizierung ist jetzt aktiv.',
  totpCopySecret: 'Geheimschlüssel kopieren',
  totpDisableButton: 'Deaktivieren',
  totpDisableTitle: 'Zwei-Faktor deaktivieren',
  totpDisableHint: 'Gib zum Deaktivieren einen aktuellen Code ein.',
  totpDisableSuccess: 'Zwei-Faktor-Authentifizierung wurde deaktiviert.',
  usersIntro: 'Benutzer anlegen, Rollen setzen und Zugänge verwalten.',
  usersTableTitle: 'Benutzer',
  userCreate: 'Benutzer einladen',
  userCreateTitle: 'Neuen Benutzer einladen',
  tableEmail: 'E-Mail',
  tableRole: 'Rolle',
  roleAdmin: 'Admin',
  roleUser: 'Benutzer',
  statusInvited: 'Eingeladen',
  userInviteLink: 'Einladungslink (einmalig)',
  userInviteCopy: 'Einladungslink kopieren',
  userInviteEmailSent: (email: string) => `E-Mail an ${email} gesendet.`,
  userInviteEmailFailed: (err: string) =>
    err ? `E-Mail konnte nicht gesendet werden: ${err}` : 'E-Mail konnte nicht gesendet werden.',
  userActionDisable: 'Deaktivieren',
  userActionEnable: 'Aktivieren',
  userActionReinvite: 'Neu einladen',
  userActionEdit: 'Bearbeiten',
  userActionResetTotp: 'TOTP zurücksetzen',
  userResetTotpConfirmTitle: 'TOTP zurücksetzen?',
  userResetTotpConfirmBody:
    'Die Zwei-Faktor-Einrichtung des Benutzers wird gelöscht und alle Sitzungen werden beendet. Der Benutzer muss TOTP neu einrichten.',
  userResetTotpConfirm: 'Zurücksetzen',
  userResetTotpSuccess: 'TOTP wurde zurückgesetzt.',
  userInviteAdminGroupLabel: 'Verwaltungsgruppe',
  userInviteAdminGroupSelect: 'Verwaltungsgruppe wählen',
  userInviteNoAdminGroupHint:
    'Sie verwalten keine Verwaltungsgruppe, der Sie einen neuen Benutzer zuordnen könnten.',
  chatSettings: 'Einstellungen',
  chatSystemPrompt: 'System-Prompt',
  chatTemperature: 'Temperatur',
  chatMaxTokens: 'Max. Tokens',
  chatReasoningLevel: 'Reasoning',
  chatReasoningModelDefault: (label: string) => `Standard des Modells (${label})`,
  chatReasoningModelDefaultUnset: 'Standard des Modells',
  chatStop: 'Stopp',
  chatNewChat: 'Neuer Chat',
  chatRunAsTokenLabel: 'Als Token senden',
  chatRunAsNone: 'Ohne Token (Session)',
  chatModelFromToken: 'Model durch Token vorgegeben',
  chatModelsLoadingForToken: 'Modelle des Tokens werden geladen…',
  chatModelUnavailable: 'Modell derzeit nicht verfügbar',
  chatModelLoaded: 'Geladen (sofort verfügbar)',
  chatModelLoadedOn: 'Geladen auf',
  // Gates image INPUT (attaching an image to a prompt). It must not say "does
  // not support images": generating images and accepting them are ORTHOGONAL
  // capabilities, aggregated separately by the backend, so a model that
  // generates images may or may not also read them. On one that generates and
  // does not read, the old wording told the user that a model whose only
  // purpose is images does not support images. chatImageGeneratorNoInput below
  // is the image-model case -- it applies whether or not that model is also
  // vision-capable, because an image RUN carries no input image either way.
  chatImageModelUnsupported: 'Dieses Modell kann keine Bilder als Eingabe verarbeiten.',
  chatImageGeneratorNoInput:
    'Dieses Modell erzeugt Bilder und nimmt selbst keine Bilder als Eingabe entgegen.',
  // The composer of an image thread: the prompt field's label and the hint under
  // it. (A remaining-capacity line used to follow; images now live outside the
  // chat document, so there is no shared budget to state.)
  chatImagePromptLabel: 'Bildprompt',
  chatImageOnlyHint: 'Dieses Modell erzeugt Bilder. Dieser Thread nimmt nur Bildprompts an.',
  // The same field's hint, the attach button's tooltip and one refusal for a model
  // that ALSO edits (ADR-043 R1): an image attached to the turn is the image to
  // edit -- there is no mode to switch, so the hint says what the attachment
  // does. An edit has exactly one source image.
  chatImageEditHint:
    'Dieses Modell erzeugt und bearbeitet Bilder. Beschreiben Sie ein Bild, oder hängen Sie ein Bild an, um es zu bearbeiten.',
  chatAttachImageEdit: 'Bild zum Bearbeiten anhängen',
  chatImageEditSingleSource: 'Eine Bildbearbeitung nimmt genau ein Ausgangsbild.',
  // Two more refusals of the edit turn, both raised BEFORE anything is sent or
  // stored: an edit without a prompt (the endpoint answers images.prompt_required
  // only after the turn was stored), and a source in a format the edit route of
  // sd-server cannot read (png and jpeg only).
  chatImageEditPromptRequired:
    'Beschreiben Sie, wie das Bild bearbeitet werden soll, bevor Sie senden.',
  chatImageEditSourceType: 'Eine Bildbearbeitung nimmt ein PNG- oder JPEG-Bild.',
  // The refusal of a speech turn whose "Advanced" passthrough is not a JSON object,
  // raised BEFORE anything is sent or stored (the extra fields would otherwise be
  // dropped from the request without a word, with the Advanced section collapsed).
  chatAudioPassthroughInvalid:
    'Die erweiterten Felder müssen ein JSON-Objekt sein, zum Beispiel {"seed": 1}. Korrigieren Sie sie oder leeren Sie das Feld, bevor Sie senden.',
  // The refusal of a speech turn whose "Advanced" passthrough names a field the run sets
  // itself (model, input, stream, stream_format, response_format; matched ignoring case), raised
  // BEFORE anything is sent or stored. Names the field as the user wrote it.
  chatSpeechPassthroughReserved: (field: string) =>
    `Das Feld „${field}“ in den erweiterten Feldern ist reserviert: Der Lauf setzt model, input, stream, stream_format und response_format selbst. Entfernen Sie es, bevor Sie senden.`,
  // The same refusal for a transcription (speech-to-text) turn: its run sets model, file,
  // response_format and stream itself (matched ignoring case). Raised BEFORE anything is sent
  // or stored; names the field as the user wrote it. The not-a-JSON-object case reuses
  // chatAudioPassthroughInvalid above.
  chatTranscriptionPassthroughReserved: (field: string) =>
    `Das Feld „${field}“ in den erweiterten Feldern ist reserviert: Der Lauf setzt model, file, response_format und stream selbst. Entfernen Sie es, bevor Sie senden.`,
  // The composer of a speech (text-to-speech) thread: the prompt field's label and
  // the hint under it, and the attach button's tooltip (a speech run sends only the
  // text, so an image can never be attached -- whatever the model could read).
  chatSpeechPromptLabel: 'Text zum Sprechen',
  chatSpeechOnlyHint:
    'Dieses Modell spricht Text. Dieser Thread nimmt nur Text zum Sprechen an; die Antwort ist eine Audiodatei.',
  chatSpeechNoImageInput:
    'Dieses Modell spricht Text; eine Sprachsynthese nimmt keine Bilder als Eingabe entgegen.',
  // The speech-thread settings panel, shown in place of the text-chat controls. The
  // voice is a combobox over the voices the gateway has cached for the model, and
  // still free text (the hint says so, and only shows while there is a list), with the
  // model's own default as placeholder, never written; a blank speed leaves the
  // model's rate. The output is always WAV, so there is no format control, only the
  // static hint.
  chatSpeechVoice: 'Stimme',
  chatSpeechVoiceDefault: 'Standard (Modell)',
  chatSpeechVoiceHint: 'Eine Stimme aus der Liste wählen oder einen Namen eintippen',
  chatSpeechSpeed: 'Geschwindigkeit',
  // The language control of the speech settings, shown ONLY for a model the gateway says takes
  // a language. Free text (any code may be typed); an empty thread starts on the portal's
  // language unless the model detects the language itself. Blank is the model's own default.
  chatSpeechLanguage: 'Sprache',
  chatSpeechLanguageDefault: 'Standard (Modell)',
  chatSpeechLanguageHint:
    'ISO-639-1-Code der Sprache, in der gesprochen wird, zum Beispiel de oder en. Leer lassen für den Standard des Modells.',
  // The voice-design field of the speech settings, shown ONLY for a model the operator marked
  // speech_voice_design: a natural-language description of the voice, sent upstream as the
  // OpenAI-style `instructions`. Blank sends nothing.
  chatSpeechVoiceDescription: 'Stimmbeschreibung',
  chatSpeechVoiceDescriptionPlaceholder: 'z. B. eine ruhige, tiefe Männerstimme, leicht heiser',
  chatSpeechVoiceDescriptionHint:
    'Beschreibe die Stimme in eigenen Worten; das Modell gestaltet die Stimme danach. Leer lassen für die gewählte Stimme bzw. den Standard des Modells.',
  chatSpeechFormatHint: 'Das Audio wird immer als WAV zurückgegeben.',
  // The streaming toggle of the speech settings (ADR-068), shown ONLY for a model the gateway
  // says it can stream (it streams and its output rate is known). On by default: the audio
  // plays while it is generated, and the finished clip then appears as the file it always was.
  chatSpeechStream: 'Beim Erzeugen abspielen (Streaming)',
  chatSpeechStreamHint:
    'Das Modell liefert das Audio schon während der Erzeugung, und es wird sofort abgespielt. Das fertige Audio erscheint danach wie gewohnt als Datei.',
  // The answer-audio retention control of the speech settings (#281): a "keep audio answers"
  // checkbox (on by default) over a keep-all / keep-last-N choice whose count field exists only
  // for "keep last N". Unchecking is "do not store" and is selectable only while the thread
  // streams (the same gate as the streaming toggle above), which the hint says: a buffered
  // answer is only ever heard from storage. The count's message names what an unusable value
  // does meanwhile (every answer is kept), since it would otherwise fall through in silence.
  chatAudioKeep: 'Audio-Antworten behalten',
  chatAudioKeepAll: 'Alle behalten',
  chatAudioKeepLast: 'Letzte N behalten',
  chatAudioKeepLastCount: 'Zu behaltende Antworten (N)',
  chatAudioKeepHint:
    'Ausschalten, um Audio-Antworten gar nicht zu speichern. Das geht nur, solange die Antwort beim Erzeugen abgespielt wird (Streaming): Audio, das nicht gestreamt wird, lässt sich nur aus dem Speicher anhören und wird deshalb trotzdem behalten.',
  chatAudioKeepLastInvalid:
    'Geben Sie eine ganze Zahl ab 1 ein oder wählen Sie „Alle behalten“. Solange der Wert ungültig ist, werden alle Antworten behalten.',
  // The retroactive prune's confirm (#281): tightening the retention of a chat whose stored audio
  // exceeds it deletes that audio for good, so the stricter value waits here for a yes. `keep` is
  // the count it prunes to (0 = audio is no longer stored), `removed` how many answers lose their
  // audio; the answers' text stays either way. The two buttons apply it and drop it.
  chatAudioPrunePending: (keep: number, removed: number) => {
    const answers = removed === 1 ? 'Antwort' : 'Antworten';
    if (keep === 0) {
      return `Das gespeicherte Audio von ${removed} ${answers} wird unwiderruflich gelöscht, weil Audio nicht mehr gespeichert wird. Der Text bleibt erhalten.`;
    }
    const kept = keep === 1 ? 'Antwort' : 'Antworten';
    return `Das gespeicherte Audio von ${removed} älteren ${answers} wird unwiderruflich gelöscht, damit nur die letzten ${keep} ${kept} ihr Audio behalten. Der Text bleibt erhalten.`;
  },
  chatAudioPruneConfirm: 'Übernehmen und Audio löschen',
  chatAudioPruneDiscard: 'Verwerfen',
  // The collapsible "Advanced" section: extra request fields as a JSON object (the
  // OpenAI `instructions` field or a model-native option).
  chatSpeechAdvanced: 'Erweitert',
  chatSpeechPassthrough: 'Zusätzliche Anfragefelder (JSON)',
  chatSpeechPassthroughHint:
    'Ein JSON-Objekt mit zusätzlichen Feldern für die Sprachanfrage, zum Beispiel {"instructions": "Sprich langsam."} oder eine modellspezifische Option wie {"seed": 1}. Die Felder model, input, stream, stream_format und response_format sind reserviert (auch in anderer Groß-/Kleinschreibung): Steht eines davon hier, wird die Anfrage nicht gesendet. Haben Sie oben „Stimme“ oder „Geschwindigkeit“ eingestellt, gilt dieser Wert, nicht ein voice- oder speed-Feld hier. Leer lassen, um nichts Zusätzliches zu senden.',
  // The composer of a transcription (speech-to-text) thread: the audio input replaces the
  // text prompt. The group's label and the hint under it; the refusals of a send with no clip
  // (also the Send button's tooltip) and of a replay whose last user turn has none (a
  // transcription run reads that turn's audio and nothing else, so there would be nothing to
  // transcribe).
  chatTranscriptionInputLabel: 'Audio zum Transkribieren',
  chatTranscriptionOnlyHint:
    'Dieses Modell wandelt Sprache in Text um. Hängen Sie eine Audiodatei an oder nehmen Sie direkt im Browser auf; die Antwort ist das Transkript als Text.',
  chatTranscriptionNeedsAudio: 'Hängen Sie zuerst eine Audiodatei an oder nehmen Sie Audio auf.',
  chatTranscriptionReplayNoAudio:
    'Diese Nachricht enthält kein Audio, es gibt also nichts zu transkribieren. Hängen Sie eine Audiodatei an oder nehmen Sie Audio auf und senden Sie es als neue Nachricht.',
  // The audio clip of the turn, attached from a file or recorded: the attach button, the
  // preview of what is attached, its remove button, and the name a recording is shown under.
  chatAttachAudio: 'Audiodatei anhängen',
  chatAttachedAudio: 'Angehängtes Audio',
  chatRemoveAudio: 'Audio entfernen',
  chatAudioRecordingLabel: 'Aufnahme',
  // The indicator beside the attach controls while a clip is being converted to WAV in the
  // browser (it takes a moment for a long one); Send and the attach controls wait for it.
  chatTranscriptionConverting: 'Konvertiere Audio…',
  // The LIVE mode of the transcription composer (#266), offered only for a model the gateway
  // says can stream a transcription: the mic is streamed as the user speaks, and the text
  // appears while they talk. The mode switch (shown only beside that offer: otherwise the file
  // and the recorder are simply both there), the panel's label (what the streaming toggle of
  // the speech settings is to speech) and its hint, which says what a live recording is and
  // that no audio is kept.
  chatTranscriptionMode: 'Eingabeart',
  chatTranscriptionModeFile: 'Datei',
  chatTranscriptionModeRecord: 'Aufnahme',
  chatTranscriptionModeLive: 'Live',
  chatTranscriptionLive: 'Beim Sprechen transkribieren (Streaming)',
  chatTranscriptionLiveHint:
    'Das Modell wandelt Ihre Sprache schon während des Sprechens in Text um, und der Text erscheint sofort. Mit „Live-Aufnahme beenden“ wird das fertige Transkript in den Chat übernommen. Das Audio selbst wird nicht gespeichert.',
  // The controls and the state of a live recording: start and stop, the wait for the microphone
  // and the connection, the recording itself, the reconnect after the connection dropped (the
  // text so far is kept, and what was said while it was down is lost), and the transcript
  // that is shown while it runs (the region's name for assistive technology).
  chatTranscriptionLiveStart: 'Live-Aufnahme starten',
  chatTranscriptionLiveStop: 'Live-Aufnahme beenden',
  chatTranscriptionLiveConnecting: 'Verbinde…',
  chatTranscriptionLiveListening: 'Höre zu…',
  chatTranscriptionLiveReconnecting:
    'Die Verbindung wurde unterbrochen. Verbinde erneut… Was in der Zwischenzeit gesagt wird, geht verloren.',
  chatTranscriptionLiveTranscript: 'Live-Transkript',
  // After a failure that leaves a transcript behind: the button that keeps it as a turn of the
  // chat anyway, and the name the turn carries (a live recording has no clip to show).
  chatTranscriptionLiveUse: 'Transkript übernehmen',
  chatTranscriptionLiveTurn: 'Live-Aufnahme',
  // Why a live recording ended: anything unexpected, a browser or a model without live
  // transcription (the buffered clip still works), and a model that is already busy with another
  // live recording (it transcribes one at a time).
  chatTranscriptionLiveError:
    'Die Live-Transkription ist fehlgeschlagen. Versuchen Sie es erneut oder nehmen Sie stattdessen einen Clip auf.',
  chatTranscriptionLiveUnsupported:
    'Live-Transkription ist hier nicht verfügbar (Browser oder Modell). Nehmen Sie stattdessen einen Clip auf oder hängen Sie eine Audiodatei an.',
  chatTranscriptionLiveBusy:
    'Das Modell transkribiert gerade eine andere Live-Aufnahme. Versuchen Sie es in einem Moment erneut.',
  // Voice Chat (#312): a spoken conversation with the model on a text thread. The mode's switch
  // and what it is. The hint says that the microphone is paused while the answer is spoken: the
  // system cannot hear the user then, and the indicator below is how they SEE that.
  chatVoice: 'Sprachchat',
  chatVoiceHint:
    'Sprechen Sie mit dem Modell: Ihre Worte werden live transkribiert, die Antwort wird vorgelesen. Solange die Antwort gesprochen wird, ist das Mikrofon pausiert.',
  // The indicator of whether the system is listening: the region's name for assistive
  // technology, then one label per state of the conversation. Only "listening" is heard; every
  // other label says what the system is doing instead. While the answer is spoken the microphone
  // is paused (half-duplex), which the detail line says; idle is the state after a failed turn,
  // which the push-to-talk button gets the conversation out of.
  chatVoiceIndicator: 'Sprachchat-Status',
  chatVoiceStateOff: 'Aus',
  chatVoiceStateConnecting: 'Verbinde… Die Modelle werden geladen.',
  chatVoiceStateListening: 'Höre zu…',
  chatVoiceStateThinking: 'Denke nach…',
  chatVoiceStateSpeaking: 'Spreche…',
  chatVoiceStateDraining: 'Antwort wird zu Ende gesprochen…',
  chatVoiceStateIdle: 'Höre nicht zu',
  chatVoiceMicPaused:
    'Das Mikrofon ist pausiert, bis die Antwort zu Ende gesprochen ist. Sie werden gerade nicht gehört.',
  chatVoiceIdleHint: 'Halten Sie die Sprechtaste, um zu sprechen.',
  // The controls: push-to-talk (held while talking), cancelling the whole answer, dismissing a
  // refusal; and the names of the two regions of the turn in progress (what was said, and the
  // answer so far). Cancelling the answer and stopping its speech (chatVoiceStopPlayback, below)
  // are on screen together while it is spoken, and are worded apart: one abandons the whole
  // answer, the other only stops it being read aloud.
  chatVoicePushToTalk: 'Zum Sprechen gedrückt halten',
  chatVoiceCancel: 'Ganze Antwort abbrechen',
  chatVoiceDismiss: 'Schließen',
  chatVoiceTranscript: 'Ihre Worte',
  chatVoiceAnswer: 'Antwort',
  // The controls of the answer while it is heard (#315): pause and resume it, or stop its speech
  // (it is cut short and the microphone reopens). That is not cancelling the whole answer
  // (chatVoiceCancel), so it is worded as what it does. Beside push-to-talk, whenever the
  // conversation is on, the two mutes: the user's own microphone, with the indicator's words for a
  // user who is not heard because of it, and the answer's speakers (it plays on, silently; #326).
  chatVoicePlayback: 'Wiedergabe der Antwort',
  chatVoicePause: 'Pausieren',
  chatVoiceResume: 'Fortsetzen',
  chatVoiceMute: 'Antwort stumm schalten',
  chatVoiceUnmute: 'Antwort-Ton einschalten',
  chatVoiceStopPlayback: 'Vorlesen beenden',
  chatVoiceMicMute: 'Mikrofon stumm schalten',
  chatVoiceMicUnmute: 'Mikrofon einschalten',
  chatVoiceStatePaused: 'Antwort pausiert',
  chatVoiceStateMicMuted: 'Mikrofon stumm',
  chatVoiceMicMutedDetail:
    'Ihr Mikrofon ist stumm geschaltet, Sie werden nicht gehört. Schalten Sie es wieder ein, um zu sprechen.',
  // Why the switch is closed: the thread cannot do a spoken conversation (the chat model, or a
  // streaming transcription or speech model, is missing), or the models are still being checked.
  chatVoiceUnavailableLlm:
    'Wählen Sie ein verfügbares Chat-Modell (eines, das chatten kann), um den Sprachchat zu nutzen.',
  chatVoiceUnavailableAsr:
    'Für den Sprachchat wird ein Transkriptionsmodell mit Live-Streaming benötigt. Aktuell ist keines verfügbar.',
  chatVoiceUnavailableTts:
    'Für den Sprachchat wird ein Sprachmodell mit Streaming benötigt. Aktuell ist keines verfügbar.',
  chatVoiceUnavailableChecking: 'Die verfügbaren Sprachmodelle werden geprüft…',
  // The pickers of the conversation's models (#317): the transcription model that hears the user and
  // the speech model that answers aloud are the user's to pick; the chat model that answers is the
  // thread's own (picked with the model selector above), and is only named here. "Automatic" is
  // the default: a loaded model if one is on offer (it answers at once), else the first available
  // one -- the model, in either case, that the line under it names.
  chatVoiceAsrModel: 'Transkriptionsmodell',
  chatVoiceTtsModel: 'Sprachmodell',
  chatVoiceModelAuto: 'Automatisch (geladenes Modell bevorzugt)',
  chatVoiceModelUsing: (model: string) => `Verwendet: ${model}`,
  chatVoiceLlmNote: (model: string) =>
    `Das Chat-Modell ist das Modell dieses Chats: ${model}. Wählen Sie es oben in der Modellauswahl.`,
  // The voice system prompt of the thread (#314): the instruction a spoken conversation's runs
  // start from, pre-filled with the built-in one. It is the voice twin of the thread's own system
  // prompt (chatSystemPrompt), so its label says whose it is. The two are combined on a spoken
  // conversation's runs: the thread's own prompt leads (the persona and context) and this one is
  // added after it (the form of a spoken answer), which the hint says. Emptying the field means
  // the built-in prompt again.
  chatVoiceSystemPrompt: 'System-Prompt für den Sprachchat',
  chatVoiceSystemPromptHint:
    'Gilt für die Antworten des Sprachchats in diesem Chat. Dieser Prompt wird an den System-Prompt dieses Chats angehängt, der weiterhin Rolle und Kontext vorgibt. Der Standard verlangt kurze gesprochene Zusammenfassungen in Abschnitten (einen bei kurzen, mehrere bei langen Antworten) und die ausführliche Antwort als Text. Leer lassen, um den Standard zu verwenden.',
  // Puts the built-in prompt back into the field (the thread then stores no prompt of its own).
  chatVoiceSystemPromptReset: 'Auf Standard zurücksetzen',
  // The marker on the collapsed toggle of that section while the thread's voice prompt is its own,
  // not the built-in one (#326): the section is shut by default, so without it an edit would be
  // invisible. Short, because it sits beside the toggle's label; a screen reader says it as the
  // toggle's description.
  chatVoiceSystemPromptEdited: 'Angepasst',
  // The collapsed block of a spoken answer's summary (#314): the short part the user heard, kept
  // above the written detail and replayable from its own player. The label names what it holds.
  chatVoiceSpokenSummary: 'Gesprochene Zusammenfassung',
  // The play control that stands in for a spoken section's player once its stored audio is
  // gone (pruned, deleted): a click has the gateway speak that section's text again, so the label
  // says the audio is made anew, not replayed. chatVoiceResynthError is the inline line when that
  // fails -- the section's written text stays right there to read instead.
  chatVoiceResynth: 'Abspielen (neu erzeugen)',
  chatVoiceResynthError: 'Audio konnte nicht erzeugt werden.',
  // Why a conversation could not start or ended, by the gateway's portal.voice_chat_* code (the
  // gate that refuses the ticket) or by the kind of failure. A refusal is the gateway's answer to
  // the very same request, so it is repeated until the configuration changes: the operator's to
  // fix for the co-load one (co-residency settings and GPU budgets), the user's for the stored
  // speech settings (a text thread carries none of its own, so a new chat gets past it).
  chatVoiceErrorAsrUnavailable:
    'Das Transkriptionsmodell ist für den Sprachchat nicht nutzbar (nicht erreichbar, kein Live-Streaming oder nicht startbar).',
  chatVoiceErrorLlmUnavailable:
    'Das Chat-Modell ist für den Sprachchat nicht nutzbar (nicht erreichbar, kein Chat-Modell oder nicht startbar).',
  chatVoiceErrorTtsUnavailable:
    'Das Sprachmodell ist für den Sprachchat nicht nutzbar (nicht erreichbar, kein Streaming oder nicht startbar).',
  chatVoiceErrorCoLoad:
    'Die drei Modelle (Transkription, Chat, Sprache) lassen sich nicht gleichzeitig laden. Das hängt an der Server-Konfiguration (Koresidenz und GPU-VRAM-Budgets): Wählen Sie andere Transkriptions- oder Sprachmodelle oder wenden Sie sich an Ihren Administrator.',
  chatVoiceErrorAudioSettings:
    'Die zu diesem Chat gespeicherten Spracheinstellungen sind ungültig oder zu umfangreich. Nutzen Sie den Sprachchat in einem neuen Chat.',
  chatVoiceErrorTicket:
    'Der Sprachchat konnte nicht gestartet werden. Versuchen Sie es in einem Moment erneut.',
  // #340: voice_chat.no_realtime_model -- every model of a leg was measured slower than the real
  // time a conversation needs. The leg's own sentence when the gateway names the leg.
  chatVoiceErrorNoRealtimeModel:
    'Für den Sprachchat ist kein Modell schnell genug: Das Transkriptions- oder Sprachmodell hält laut Messung auf keinem Server mit der Echtzeit Schritt, die ein Gespräch braucht. Wählen Sie ein schnelleres Modell oder wenden Sie sich an Ihren Administrator.',
  chatVoiceErrorNoRealtimeAsr:
    'Das Transkriptionsmodell ist für den Sprachchat zu langsam: Es hält laut Messung auf keinem Server mit der Echtzeit Schritt, die ein Gespräch braucht. Wählen Sie ein schnelleres Transkriptionsmodell oder wenden Sie sich an Ihren Administrator.',
  chatVoiceErrorNoRealtimeTts:
    'Das Sprachmodell ist für den Sprachchat zu langsam: Es hält laut Messung auf keinem Server mit der Echtzeit Schritt, die ein Gespräch braucht. Wählen Sie ein schnelleres Sprachmodell oder wenden Sie sich an Ihren Administrator.',
  chatVoiceErrorRefused: 'Das Gateway hat den Sprachchat abgelehnt.',
  chatVoiceErrorUnsupported:
    'Der Sprachchat ist in diesem Browser nicht verfügbar: Er braucht einen aktuellen Browser, Zugriff auf das Mikrofon und eine sichere Verbindung (HTTPS).',
  chatVoiceErrorCapture:
    'Das Mikrofon oder die Audioverarbeitung ist ausgefallen. Schalten Sie den Sprachchat erneut ein.',
  chatVoiceErrorDropped:
    'Die Verbindung wurde unterbrochen. Schalten Sie den Sprachchat erneut ein.',
  chatVoiceErrorTurn:
    'Diese Antwort ist fehlgeschlagen. Halten Sie die Sprechtaste, um es erneut zu versuchen.',
  chatVoiceErrorDetails: 'Details',
  // Why a clip could not be attached (the picker's `accept` is only a hint, so the type is
  // checked again): a file that is not audio, its size (the backend stores up to 20 MB per
  // clip, counted on the WAV the browser converts it to), an empty file, audio the browser
  // cannot decode, or anything else.
  chatAudioError: 'Audio konnte nicht angehängt werden.',
  chatAudioErrorType:
    'Nicht unterstützter Dateityp. Hängen Sie eine Audiodatei an, zum Beispiel WAV, MP3, M4A, OGG oder WEBM.',
  chatAudioErrorSize: 'Audio ist zu groß (max. 20 MB).',
  chatAudioErrorEmpty: 'Die Audiodatei ist leer.',
  chatAudioErrorDecode: 'Diese Audiodatei konnte nicht verarbeitet werden.',
  // The in-browser recorder: the controls (record, stop, use or discard the take), the clock
  // and the preview player, the wait for the microphone permission, and why a recording could
  // not be made (permission refused, a browser without recording, anything else).
  chatRecordStart: 'Aufnahme starten',
  chatRecordStop: 'Aufnahme beenden',
  chatRecordUse: 'Aufnahme verwenden',
  chatRecordDiscard: 'Aufnahme verwerfen',
  chatRecordElapsed: 'Aufnahmedauer',
  chatRecordPreview: 'Vorschau der Aufnahme',
  chatRecordRequesting: 'Warte auf die Freigabe des Mikrofons…',
  chatRecordDenied:
    'Der Zugriff auf das Mikrofon wurde verweigert. Erlauben Sie ihn in den Einstellungen Ihres Browsers und versuchen Sie es erneut.',
  chatRecordUnsupported:
    'Dieser Browser kann hier nicht aufnehmen: Aufnahmen brauchen einen aktuellen Browser und eine sichere Verbindung (HTTPS). Hängen Sie stattdessen eine Audiodatei an.',
  chatRecordFailed:
    'Die Aufnahme ist fehlgeschlagen. Prüfen Sie das Mikrofon und versuchen Sie es erneut.',
  // The transcription-thread settings panel, shown in place of the text-chat controls. The
  // language is free text (an ISO-639-1 code) and a blank one is detected by the model; the
  // prompt is free text; a blank temperature leaves the model's own. The reply is always
  // text, so there is no format control, only the static hint. The collapsible "Advanced"
  // section holds a JSON object of extra request fields, and the refusals of one that is not
  // an object or has a field name a form cannot carry (the reserved-field refusal is
  // chatTranscriptionPassthroughReserved above).
  chatTranscriptionLanguage: 'Sprache',
  chatTranscriptionLanguageHint:
    'ISO-639-1-Code der gesprochenen Sprache, zum Beispiel de oder en. Leer lassen, damit das Modell sie erkennt.',
  chatTranscriptionPrompt: 'Hinweis (Prompt)',
  chatTranscriptionPromptHint:
    'Optionaler Text, der das Modell leitet, etwa mit der Schreibweise von Namen und Fachbegriffen aus dem Audio.',
  chatTranscriptionTemperature: 'Temperatur',
  chatTranscriptionDefault: 'Standard (Modell)',
  // The Diarized toggle (#295): off by default, a setting of the thread. It asks for a transcript
  // that says who spoke when. Only some models can tell speakers apart, so the hint promises
  // nothing: no speakers found (or one) is the ordinary transcript. A live recording is never
  // diarized (the diarizing endpoint does not stream), which the hint also says.
  chatTranscriptionDiarize: 'Sprecher unterscheiden (Diarisierung)',
  chatTranscriptionDiarizeHint:
    'Zeigt bei einer Datei oder Aufnahme, wer was gesagt hat. Das können nur manche Modelle; erkennt das Modell nur einen Sprecher oder keinen, erscheint das gewöhnliche Transkript. Bei der Live-Transkription gilt das nicht.',
  chatTranscriptionFormatHint: 'Die Antwort ist immer Text (das Transkript).',
  chatTranscriptionAdvanced: 'Erweitert',
  chatTranscriptionPassthrough: 'Zusätzliche Anfragefelder (JSON)',
  chatTranscriptionPassthroughHint: String.raw`Ein JSON-Objekt mit zusätzlichen Feldern für die Transkriptionsanfrage, zum Beispiel {"key": "value"} oder eine modellspezifische Option; jeder Wert behält seinen JSON-Typ. Die Felder model, file, response_format und stream sind reserviert (auch in anderer Groß-/Kleinschreibung): Steht eines davon hier, wird die Anfrage nicht gesendet. Feldnamen dürfen nicht leer sein und weder Steuerzeichen noch Anführungszeichen (") oder Backslashes (\) enthalten. Haben Sie oben „Sprache“, „Hinweis“ oder „Temperatur“ eingestellt, gilt dieser Wert, nicht ein gleichnamiges Feld hier. Leer lassen, um nichts Zusätzliches zu senden.`,
  chatTranscriptionPassthroughInvalid:
    'Die erweiterten Felder müssen ein JSON-Objekt sein, zum Beispiel {"key": "value"}. Korrigieren Sie sie oder leeren Sie das Feld, bevor Sie senden.',
  chatTranscriptionPassthroughBadKey: (field: string) =>
    String.raw`Der Feldname ${field} in den erweiterten Feldern ist ungültig: Namen dürfen nicht leer sein und weder Steuerzeichen noch Anführungszeichen (") oder Backslashes (\) enthalten. Korrigieren Sie ihn, bevor Sie senden.`,
  // The mask of an edit (inpainting): an optional PNG, the size of the source
  // image, whose transparent area marks the region to change. Its slot is next to
  // the attach button of an edit and needs the source image first.
  chatAttachMask: 'Maske anhängen',
  chatAttachMaskTooltip:
    'Maske anhängen (PNG in der Größe des Bildes): Der transparente Bereich markiert die Stelle, die bearbeitet wird',
  chatAttachedMask: 'Maske',
  chatRemoveMask: 'Maske entfernen',
  chatMaskNeedsSource:
    'Eine Maske braucht ein Ausgangsbild. Bitte hängen Sie zuerst das Bild an, das bearbeitet werden soll.',
  chatMaskErrorType: 'Eine Maske muss ein PNG-Bild sein.',
  // The image-thread settings panel: the generation knobs shown in place of the
  // text-chat controls. The "" options ("Standard …") send nothing and leave
  // sd-server on its own default; output_compression only applies to a lossy
  // Format (JPEG/WEBP), so its control appears only then.
  chatImageSize: 'Bildgröße',
  chatImageSizeDefault: 'Standard (Modell)',
  chatImageCount: 'Anzahl Bilder',
  chatImageOutputFormat: 'Format',
  chatImageFormatDefault: 'Standard (PNG)',
  chatImageCompression: 'Kompression',
  // The advanced sd-server knobs (Phase 1b), in a collapsible section. The
  // numeric fields are blank-able ("" = sd-server-Standard, chatImageAdvancedDefault
  // as placeholder); sampler/scheduler are dropdowns whose "" option is the same
  // label. CFG stays an acronym in both languages.
  chatImageAdvanced: 'Erweitert (sd-server)',
  chatImageAdvancedDefault: 'Standard (Modell)',
  chatImageNegativePrompt: 'Negativ-Prompt',
  chatImageSampler: 'Sampler',
  chatImageScheduler: 'Scheduler',
  chatImageSteps: 'Schritte',
  chatImageCFG: 'CFG',
  chatImageSeed: 'Seed',
  chatImageClipSkip: 'Clip Skip',
  // The EDIT knob (an image attached to the turn makes it an edit): how far the
  // result departs from the source image. Blank-able like the numerics above;
  // the tooltip states the sd-server default and who wants more.
  chatImageStrength: 'Stärke (Bearbeitung)',
  chatImageStrengthHint:
    'Wie stark eine Bildbearbeitung vom Ausgangsbild abweicht (0–1). Leer = sd-server-Standard (0,75). Modelle, die mit Referenzbildern bearbeiten, brauchen oft einen höheren Wert.',
  // The composer during an image run's wait (ADR-043 (d)): the pending label
  // and the static "nothing more is coming" sentence -- ImagePendingTurn's
  // only two announced strings (its clock is aria-hidden). Deliberately NOT
  // "Bild wird erzeugt": between dispatch and terminal the request may still
  // be queued for admission or waiting on a model load, during which "is
  // being generated" is false, while "waiting for image" holds for the
  // whole span and keeps the clock's referent unambiguous -- the wait, not
  // the work.
  chatImageRunPending: 'Warte auf Bild',
  chatImageNoIntermediateNews:
    'Keine Zwischenmeldungen – das Bild erscheint fertig oder gar nicht.',
  chatRegenerate: 'Neu generieren',
  chatEdit: 'Bearbeiten',
  chatSave: 'Speichern',
  chatCancel: 'Abbrechen',
  chatAttachImage: 'Bild anhängen',
  chatAttachedImage: 'Angehängtes Bild',
  chatDownloadImage: 'Bild herunterladen',
  // The per-image action on a generated image of an image thread whose model may be
  // edited: it makes THAT image the source of the next edit (the composer takes it
  // as the attached image; the user then says what to change).
  chatRefineImage: 'Dieses Bild verfeinern',
  chatGeneratedImage: 'Erzeugtes Bild',
  // Shown inline next to a generated image's download button when the saved
  // transcript's data URL does not decode -- a truncated/corrupted persisted
  // turn reaches exactly this. The whole point of this feature is to stop a
  // download from failing silently, so the user is told, not just logged to.
  chatImageDownloadError: 'Bild konnte nicht heruntergeladen werden.',
  // The audio twin of the image answer keys above, for a speech (text-to-speech) turn.
  // chatAudioRunPending words the WAIT, not the work (the same reasoning as
  // chatImageRunPending): the request may still be queued or waiting on a model load.
  // chatGeneratedAudio is the player's accessible name.
  chatAudioRunPending: 'Warte auf Audio',
  chatAudioNoIntermediateNews:
    'Keine Zwischenmeldungen – das Audio erscheint fertig oder gar nicht.',
  // The pending turn of a speech run that PLAYS its audio while it is generated (a streaming
  // model, ADR-068): instead of the silent wait above, which would be false while the user
  // is listening. The finished audio still appears in this bubble as the file it always was.
  chatAudioStreamLive: 'Wird beim Erzeugen abgespielt',
  chatAudioStreamLiveHint:
    'Das fertige Audio erscheint hier, sobald die Erzeugung abgeschlossen ist.',
  // The controls of that live bubble (#281). Mute is a toggle that silences only this tab's
  // playback (the run finishes and is saved as usual), so its label names the action the next
  // click does. Abort cancels the run itself while it is still generating (nothing is saved);
  // once the run has committed and only its streamed tail is still playing out, the same slot
  // becomes a plain Stop that just ends the playback (chatAudioStopPlayback) -- the saved answer
  // is untouched.
  chatAudioMute: 'Stumm schalten',
  chatAudioUnmute: 'Ton einschalten',
  chatAudioAbort: 'Erzeugung abbrechen',
  chatAudioStopPlayback: 'Wiedergabe stoppen',
  chatGeneratedAudio: 'Erzeugtes Audio',
  chatDownloadAudio: 'Audio herunterladen',
  // Inline next to the player, in two cases: the download itself failed, or the stored
  // reply could not be fetched for playback (a purged blob, a network error).
  chatAudioDownloadError: 'Audio konnte nicht heruntergeladen werden.',
  chatAudioLoadError: 'Audio konnte nicht geladen werden.',
  // The placeholder of an answer whose audio is gone -- pruned by the retention setting,
  // deleted, never stored, or aborted (#281). It is worded neutrally on purpose: the one
  // marker the stored answer carries does not say which of those happened. The bubble's
  // regenerate button reuses chatRegenerate.
  chatAudioNotStored: 'Das Audio dieser Antwort ist nicht gespeichert.',
  // The per-answer delete of a stored spoken answer's audio (#281): the trash icon on the answer's
  // action stack, and the inline confirm it opens in place of the icon (the question, then Delete
  // and the generic chatCancel). The question says what the audio's removal means -- final, but
  // the answer can be generated again, which is what the not-stored bubble then offers.
  chatAudioDelete: 'Audio löschen',
  chatAudioDeleteConfirm:
    'Audio dieser Antwort löschen? Das lässt sich nicht rückgängig machen – mit „Neu generieren“ kann es neu erzeugt werden.',
  chatAudioDeleteAction: 'Löschen',
  // The wait of a running transcription (speech-to-text) turn, the transcript twin of the
  // audio wait above: it words the WAIT (the request may still be queued or waiting on a model
  // load), and the sentence says no intermediate news is coming BEFORE the first text -- there
  // is nothing to count meanwhile. It is shown only until text arrives, and that is true on both
  // paths: a one-shot model answers the whole transcript at once, a streaming one starts filling
  // the turn in with its first delta, so the sentence promises neither "finished" nor "all at
  // once".
  chatTranscriptionRunPending: 'Warte auf Transkript',
  chatTranscriptionNoIntermediateNews:
    'Keine Zwischenmeldungen – das Transkript erscheint, sobald das Modell Text liefert.',
  // The speaker view of a diarized transcription turn (#295): who said what. A speaker is named by
  // its number -- 1, 2, ... in the order the speakers first spoke in THAT transcript -- not by the
  // id the model reported, which is an arbitrary string (it may be "0", "SPEAKER_01", or empty).
  chatTranscriptionSpeaker: (number: number) => `Sprecher ${number}`,
  // The name of the list of turns, for assistive technology.
  chatTranscriptionSpeakerView: 'Transkript nach Sprechern',
  chatReasoning: 'Denkprozess',
  chatReasoningActive: 'Denkt ...',
  chatImageError: 'Bild konnte nicht angehängt werden.',
  chatImageErrorType: 'Nur JPG, PNG, GIF oder WEBP werden unterstützt.',
  chatImageErrorSize: 'Bild ist zu groß (max. 20 MB).',
  chatImageErrorCount: 'Höchstens 5 Bilder pro Nachricht.',
  chatCopy: 'Kopieren',
  chatCharsUnit: 'Zeichen',
  chatCharsPerSecUnit: 'Zeichen/s',
  chatTokensPerSecUnit: 'Tokens/s',
  chatTtftLabel: 'TTFT',
  chatViewRaw: 'Quelltext anzeigen',
  chatViewRendered: 'Gerendert anzeigen',
  chatStreamingIndicator: 'Antwort läuft…',
  chatSidebarLabel: 'Chats',
  chatListEmpty: 'Noch keine Chats',
  chatUntitled: 'Ohne Titel',
  chatCopyId: 'Chat-ID kopieren',
  chatRename: 'Umbenennen',
  chatDelete: 'Chat löschen',
  chatDeleteConfirm: 'Diesen Chat löschen?',
  chatCollapseList: 'Chatliste einklappen',
  chatExpandList: 'Chatliste ausklappen',
  chatBusy: 'Bitte warten, bis die Antwort fertig ist.',
  errorAuthInvalidCredentials: 'E-Mail oder Passwort ist falsch',
  errorAuthCsrfRequired: 'Sicherheits-Header fehlt',
  errorAuthSessionInvalid: 'Sitzung ist abgelaufen',
  errorAuthSetPasswordTokenInvalid: 'Einladungslink ist ungültig oder abgelaufen',
  errorAuthPasswordTooWeak: 'Passwort muss mindestens 10 Zeichen haben',
  errorAuthTotpInvalid: 'Der eingegebene Code ist ungültig',
  errorTotpInvalidCode: 'Der eingegebene Code ist ungültig',
  errorTotpDisableForbidden: 'Zwei-Faktor kann in diesem Modus nicht deaktiviert werden',
  errorAdminUserConflict: 'Benutzer existiert bereits',
  errorAdminCannotDisableLastAdmin: 'Der letzte aktive Admin kann nicht entfernt werden',
  errorAdminUserNotFound: 'Benutzer nicht gefunden',
  errorPortalTokenRequired: 'Bitte ein Token auswählen',
  errorPortalTokenForbidden: 'Token ist nicht verwendbar',
  tokenNameLabel: 'Name',
  tokenScopesLabel: 'Scopes',
  tokenActionEdit: 'Bearbeiten',
  tokenActionDelete: 'Löschen',
  tokenActionEnable: 'Aktivieren',
  tokenActionDisable: 'Deaktivieren',
  tokenActionSave: 'Speichern',
  tokenActionCancel: 'Abbrechen',
  tokenDeleteConfirm: 'Token wirklich löschen?',
  tokenActionRotate: 'Neu erzeugen',
  tokenRotateConfirmTitle: 'Token neu erzeugen?',
  tokenRotateConfirmBody:
    'Der bisherige Token wird sofort ungültig. Ein neuer Token wird erzeugt und einmalig angezeigt.',
  tokenRotateConfirm: 'Neu erzeugen',
  errorPortalTokenNameConflict: 'Ein Token mit diesem Namen existiert bereits',
  errorPortalTokenStatusInvalid: 'Ungültiger Token-Status',
  errorPortalTokenNotFound: 'Token nicht gefunden',
  errorPortalTokenScopeInvalid: 'Ungültiger Token-Scope',
  errorPortalTokenScopeForbidden: 'Dieser Scope ist nicht erlaubt',
  serversIntro: 'AI Server anlegen, Domain und Besitzer verwalten.',
  storageServers: 'Storage-Server',
  storageServersIntro: 'Storage-Server anlegen, Domain und Besitzer verwalten.',
  storageServerListTitle: 'Storage-Server-Liste',
  serverRolesLabel: 'Rollen',
  serverRoleAi: 'KI-Server',
  serverRoleStorage: 'Storage-Server',
  serverRolesRequiredHint: 'Mindestens eine Rolle ist erforderlich.',
  serverRolesSave: 'Rollen speichern',
  serverRolesSaved: 'Rollen gespeichert.',
  serverListTitle: 'Server-Liste',
  serverCreate: 'Server anlegen',
  serverEditTitle: 'Server bearbeiten',
  serverNameLabel: 'Name',
  serverDomainLabel: 'Domain',
  serverPathSuffixLabel: 'Server-Pfad-Erweiterung',
  serverPathSuffixHelp: 'Wird an die Server-URL angehängt (optional).',
  serverAdminGroupLabel: 'Verwaltungsgruppe(n)',
  serverAdminGroupAuto: (name: string) => `Verwaltungsgruppe: ${name}`,
  serverAdminGroupSystemGroupLabel: 'System-Gruppe',
  serverAdminGroupSystemGroupAuto: (name: string) => `System-Gruppe: ${name}`,
  serverNoAdminGroupHint:
    'Du verwaltest keine Verwaltungsgruppe mit Server-Verwaltung — bitte einen Eigentümer/Mitverwalter bitten, dich hinzuzufügen.',
  serverAdminGroupsSectionTitle: 'Verwaltungsgruppen',
  serverAdminGroupsSave: 'Verwaltungsgruppen speichern',
  serverAdminGroupsSaved: 'Verwaltungsgruppen gespeichert.',
  serverEnergySection: 'Energie & Kosten',
  serverEnergySectionIntro: 'Optionale Angaben zur Strom- und Kostenzurechnung dieses Servers.',
  serverEnergySave: 'Energie & Kosten speichern',
  serverEnergySaved: 'Energie & Kosten gespeichert.',
  serverEstimatedWatts: 'Geschätzte Leistung (W)',
  serverEstimatedWattsHelp:
    'Typische Leistungsaufnahme des Servers unter Last (W). Dient der Energie-/Kostenschätzung, wenn keine Messwerte vorliegen. 0 = keine Schätzung.',
  serverIdleWatts: 'Leerlaufleistung (W)',
  serverIdleWattsHelp:
    'Leistungsaufnahme im Leerlauf (W). Wird abgezogen, um den anfrage-bedingten (marginalen) Verbrauch zu berechnen. 0 = automatisch.',
  serverPricePerKwh: 'Strompreis (pro kWh)',
  priceUnitLabel: 'Preis-Einheit',
  serverPue: 'PUE-Faktor',
  serverPueHelp:
    'Rechenzentrums-Faktor (PUE) für Kühlung/Infrastruktur, multipliziert auf die Server-Leistung. Z. B. 1,5 = +50 % Overhead. 0 = System-Standard.',
  serverNetbirdEnable: 'Server im NetBird-Netzwerk',
  serverNetbirdOnlyForcedNote:
    '„Nur NetBird-Transport“ ist aktiv — neue Server sind automatisch im NetBird-Netzwerk.',
  serverNetbirdOnlyPrecheckWarning:
    '„Nur NetBird-Transport“ ist aktiv: vorausgewählt. Ein Server außerhalb des NetBird-Netzwerks ist voraussichtlich nicht erreichbar.',
  serverNetbirdDomainAuto: 'Die Domain wird automatisch vom NetBird-Peer verwaltet.',
  serverNetbirdKeyTitle: 'NetBird Setup-Key',
  serverNetbirdKeyHint:
    'Dieser Setup-Key wird nur einmal angezeigt. Auf dem Server-Host mit dem NetBird-Client einlösen.',
  serverNetbirdError: (err: string) =>
    err
      ? `Server angelegt, aber NetBird-Einrichtung fehlgeschlagen: ${err}`
      : 'Server angelegt, aber NetBird-Einrichtung fehlgeschlagen.',
  serverNetbirdRegenerate: 'Setup-Key neu generieren',
  serverNetbirdRegenerateConfirm:
    'Einen neuen NetBird-Setup-Key generieren? Der Key wird einmalig angezeigt.',
  serverNetbirdEnroll: 'NetBird-Enrollment (Setup-Key)',
  serverNetbirdNotRegistered: 'Nicht registriert',
  serverNetbirdConnected: 'Verbunden',
  serverNetbirdDisconnected: 'Getrennt',
  serverNetbirdLinkTitle: 'NetBird-Verknüpfung',
  serverNetbirdEnabledLabel: 'NetBird aktiviert',
  serverNetbirdPeerId: 'Peer-ID',
  serverNetbirdGroupId: 'Gruppen-ID',
  serverNetbirdGroups: 'NetBird-Gruppen',
  serverNetbirdGroupsUnenrolled: 'Peer noch nicht registriert',
  serverNetbirdSetupKeyId: 'Setup-Key-ID',
  serverNetbirdLinkSave: 'Verknüpfung speichern',
  serverNetbirdLinkSaved: 'NetBird-Verknüpfung gespeichert.',
  serverNetbirdPeerPick: 'Peer aus NetBird wählen',
  serverNetbirdPeerInUse: 'Dieser NetBird-Peer ist bereits mit einem anderen Server verknüpft.',
  serverNetbirdPeerLinked: 'bereits verknüpft',
  serverNetbirdPeerDomainHint: (x: string) => `Domain wird: ${x}`,
  serverNetbirdDeletePeer: 'NetBird-Peer und Setup-Key mitlöschen',
  serverNetbirdPeerDeleteWarning:
    'Server gelöscht, aber die NetBird-Ressourcen (Peer/Setup-Key) konnten nicht vollständig entfernt werden.',
  serverNetbirdSetupCommand: 'Konsolenbefehl',
  serverNetbirdPeerManagedLabel: 'Als vom Gateway erstellten Peer behandeln',
  serverNetbirdPeerManagedHelp:
    'Steuert die Vorauswahl beim Löschen und ob ein neuer Setup-Key erstellt werden darf.',
  serverNetbirdPeerNotManaged:
    'Setup-Key kann nur für vom Gateway verwaltete Peers neu erstellt werden.',
  serverNetbirdPolicyExclude: 'Diesen Server von der Policy-Verwaltung ausschließen',
  serverNetbirdPolicyExcludeHelp:
    'Der Gateway verwaltet standardmäßig alle Server; dieser Server wird ausgenommen.',
  serverNetbirdPolicyInclude: 'Zugriffs-Policy dieses Servers vom Gateway verwalten',
  serverNetbirdPolicyIncludeHelp:
    'Der Gateway verwaltet standardmäßig nur ausgewählte Server; dieser Server wird aufgenommen.',
  serverNetbirdPolicyForcedNote:
    'Deny-by-default ist aktiv — dieser Server muss der Policy-Verwaltung hinzugefügt werden, sonst ist er nicht erreichbar.',
  serverNetbirdPolicyPrecheckNote:
    'Deny-by-default ist aktiv: vorausgewählt. Ohne Opt-in ist der Server voraussichtlich nicht erreichbar.',
  serverNetbirdPolicyOptOutDenyNote:
    'Deny-by-default ist aktiv: Opt-out entfernt die automatische Zugriffsregel — der Server ist dann voraussichtlich nicht erreichbar.',
  serverNetbirdOnlyPolicyWarning:
    '„Nur NetBird-Transport“ ist aktiv: Ein von der Policy-Verwaltung ausgeschlossener (bzw. nicht verwalteter) Server erhält keine automatische Zugriffsregel — dann besteht die Möglichkeit, dass das Gateway diesen Server nicht mehr erreichen kann.',
  serverNetbirdAllowPing: 'Ping erlauben',
  serverNetbirdPingExclude: 'Ping für diesen Server NICHT erlauben',
  serverStatusLabel: 'Status',
  serverManagedRuntimeOnlyLabel: 'Nur agent-gesteuerte Anwendungen zulassen',
  serverManagedRuntimeOnlyHelp:
    'Solange aktiv, lässt sich auf diesem Server nur eine server_agent-Anwendung anlegen; jeder andere Typ wird beim Anlegen abgelehnt. Zwei Punkte, die daraus nicht ersichtlich sind: Die Einstellung wirkt NICHT rückwirkend — bereits vorhandene Anwendungen dieses Servers laufen weiter und bleiben auf jeden Typ änderbar. Und sobald die eine server_agent-Anwendung existiert, verschwindet die Schaltfläche zum Anlegen dort vollständig, denn pro Server läuft genau ein Agent — es bleibt dann kein anlegbarer Typ übrig.',
  serverOwnersLabel: 'Besitzer',
  serverActionEdit: 'Bearbeiten',
  serverActionSave: 'Speichern',
  serverActionCancel: 'Abbrechen',
  serverActionDelete: 'Löschen',
  serverDeleteConfirm: 'Server wirklich löschen?',
  tableDomain: 'Domain',
  tableOwners: 'Besitzer',
  errorServerNotFound: 'Server nicht gefunden',
  errorServerForbidden: 'Nicht erlaubt',
  errorServerNameRequired: 'Server-Name ist erforderlich',
  errorServerDomainRequired: 'Domain ist erforderlich',
  errorServerStatusInvalid: 'Ungültiger Server-Status',
  errorServerOwnerInvalid: 'Ungültiger Besitzer',
  errorServerRoleRightMissing:
    'Dir fehlt das Recht für eine der Rollen dieses Servers (KI-Server bzw. Storage-Server verwalten).',
  errorServerRoleInUse:
    'Die Rolle ist in Gebrauch: KI-Server, solange der Server Anwendungen hat; Storage-Server, solange Storage-Jobs dieses Servers laufen oder warten.',
  errorServerRolesEmpty: 'Ein Server braucht mindestens eine Rolle.',
  errorServerRoleUnknown: 'Unbekannte Server-Rolle.',
  errorResourceGroupStorageProvisionForbidden:
    'Für den Storage-Zugriff brauchst du das Storage-Recht auf einem Storage-Server dieser Ressourcengruppe.',
  applications: 'Anwendungen',
  applicationsIntro: 'Anwendungen dieses Servers anlegen und verwalten.',
  modelMappings: 'Modell-Zuordnungen',
  modelMappingsIntro: 'Gateway-Modellnamen auf Anwendungs-Modellnamen abbilden.',
  applicationType: 'Typ',
  applicationTypeServerAgentTaken:
    'Pro Server läuft genau ein Agent — deshalb ist nur eine server_agent-Anwendung möglich. Dieser Server hat bereits eine: bearbeiten oder löschen Sie diese, statt eine zweite anzulegen.',
  applicationTypeManagedRuntimeOnly:
    'Dieser Server akzeptiert nur agent-gesteuerte Anwendungen — beim Anlegen ist deshalb nur server_agent möglich; das Formular ist bereits darauf eingestellt. Die Beschränkung gilt ausschließlich fürs Anlegen: bestehende Anwendungen dieses Servers bleiben auf jeden Typ änderbar.',
  // stable_diffusion_cpp's three diverging defaults (health mode, API
  // flavors, timeout) explained where the operator can see them -- the
  // values themselves are silent. See applicationTypeDefaults.ts.
  applicationTypeStableDiffusionCppNote:
    'stable-diffusion.cpp bedient nur Bildanfragen. Der Server bietet keinen /v1/health-Endpunkt, deshalb ist der Health-Check-Modus standardmäßig „Modell-Abgleich“ statt „Health-Pfad prüfen“; das Timeout ist standardmäßig 10 Minuten statt 30 Sekunden, weil eine Bilderzeugung deutlich länger dauert als eine Text-Antwort; und die API-Variante ist standardmäßig nur „openai_images“ statt openai/anthropic, damit dieser Server nicht als Text-Kandidat angeboten wird.',
  // audio_cpp's three diverging defaults (API flavors, timeout, health path)
  // explained where the operator can see them. Its health check MODE is not one
  // of them: it has a real health endpoint, at /health. See
  // applicationTypeDefaults.ts.
  applicationTypeAudioCppNote:
    'audio.cpp bedient nur Sprachsynthese-Anfragen. Das Timeout ist standardmäßig 10 Minuten statt 30 Sekunden, weil eine Synthese deutlich länger dauern kann als eine Text-Antwort; und die API-Variante ist standardmäßig nur „openai_audio“ statt openai/anthropic, damit dieser Server nicht als Text-Kandidat angeboten wird. Der Health-Check-Modus bleibt bei „Health-Pfad prüfen“, aber der Health-Pfad ist standardmäßig /health statt /v1/health, weil der Server /health beantwortet und /v1/health mit 404.',
  applicationTypeVllmSrNote:
    'vLLM Semantic Router wird hier nur im Engine-Modus unterstützt (vllm-sr serve <Modell> --engine); der Router-Modus wird nicht unterstützt. Jedes Modell muss am Listener freigegeben sein (listeners[].apis.systemone.models), und die api_keys des Listeners müssen auf den API-Schlüssel dieser Anwendung gesetzt sein. Der Listener beantwortet eine Anfrage, die länger als 30 s läuft, mit 504, sofern der Client nicht options.deadline_ms sendet. Die Gesundheit wird über /v1/systemone/models geprüft, weil /health am Verwaltungsport des Containers liegt. Der Standard-Port ist 8899, das Timeout 10 Minuten, die API-Variante nur „decisions“; Decisions-Durchreichen wird nicht angeboten. Ein nicht freigegebenes Modell beantwortet der Listener mit 404 systemone_not_published, was die Prüfung als „decision: no“ festhält; wird das Modell später freigegeben, das Urteil im Portal löschen (oder das Gateway neu starten), damit es erneut geprüft wird.',
  applicationTypeStrataNote:
    'Strata (Niko1221/Strata). Funktioniert mit `strata serve` und mit der LAN-Freigabe der Desktop-App (App-Port + 1). Den Strata-API-Schlüssel als Token dieser Anwendung setzen – die Freigabe verlangt ihn, und ein Strata ohne Schlüssel lehnt Hostnamen ab. Ein Modell pro Strata-Prozess. Ältere Strata-Versionen beantworten /v1/responses mit 404: dann den Responses-Modus auf „Umwandlung“ stellen.',
  applicationPort: 'Port',
  applicationScheme: 'Schema',
  applicationFlavors: 'API-Varianten',
  // Beschriftung des dritten Varianten-Kontrollkästchens. Anders als openai und
  // anthropic nennt sie neben dem API-Wert auch den Zweck, weil der Wert allein
  // nicht verrät, dass er die Bilderzeugung (/v1/images/generations) freischaltet.
  applicationFlavorOpenaiImages: 'openai_images (Bilderzeugung)',
  // Beschriftung des Kontrollkästchens der Variante decisions: nennt den Zweck
  // statt des API-Werts, weil „decisions“ allein nicht verrät, dass es die
  // System-One-Entscheidungen (/v1/systemone) freischaltet.
  applicationFlavorDecisions: 'Entscheidungen (System One)',
  // The fourth flavor checkbox's label, for the same reason as the third's: it
  // enables speech synthesis (/v1/audio/speech).
  applicationFlavorOpenaiAudio: 'openai_audio (Sprachsynthese)',
  // Steht unter den Varianten-Kontrollkästchen, wenn keines angehakt ist.
  // Eine leere Liste speichert das Backend als openai + anthropic -- das
  // Formular würde also etwas anderes speichern, als es zeigt.
  applicationFlavorsRequired:
    'Mindestens eine API-Variante muss ausgewählt sein. Ohne Auswahl würde die Anwendung als openai + anthropic gespeichert.',
  applicationNativeNote:
    'Für jeden Coding-Agent-Endpunkt lässt sich der Modus wählen: Deaktiviert, Umwandlung ins interne Format (/v1/chat/completions) oder Durchreichen im Originalformat. Der Endpunkt wird nur bedient, wenn die passende API-Variante (openai bzw. anthropic) aktiviert ist.',
  // Der Live-Timings-Schalter im gemeinsamen API-Varianten-Block. Beide
  // Formulare rendern denselben Block, deshalb tragen alle vier Texte --
  // wie applicationFlavors/applicationNativeNote daneben -- das
  // application*-Präfix, auch wenn der Auto-Hinweis nur auf der
  // Startvorgaben-Seite erscheint.
  applicationLiveTimings: 'Live-Timings vom Upstream anfordern',
  applicationLiveTimingsNote:
    'Setzt bei gestreamten Codex-Anfragen (/v1/responses) den llama.cpp-Parameter „timings_per_token“, damit die Laufenden Verbindungen eine vom Upstream gemeldete Tokens/s für die gesamte Anfrage zeigen statt einer hier abgeleiteten, sobald der Upstream erstmals eine Rate meldet. Solange dies aktiv ist, ist der aufgezeichnete Anfragetext nicht mehr exakt der gesendete.',
  applicationLiveTimingsUnsupportedNote:
    'Live-Timings sind nur für llama.cpp verfügbar. Für diesen Typ wird der Parameter nicht gesetzt, und ein noch gespeichertes Ja wird beim nächsten Speichern gelöscht.',
  applicationLiveTimingsDelegatedNote:
    'Bei diesem Typ entscheidet die Startvorgabe des Modells, nicht die Anwendung: Der Schalter steht unter „Runtime-Spezifikationen“ beim jeweiligen Modell. Wirksam wird er nur, wenn diese Startvorgabe tatsächlich einen llama.cpp-Server startet. Ein hier gespeicherter Wert würde beim Ausliefern ohnehin durch den der Startvorgabe ersetzt, deshalb gibt es hier keinen zweiten Schalter.',
  applicationLiveTimingsAutoNote:
    'Der Typ steht auf „Automatisch“: welche Art Server der Programmpfad startet, erkennt erst das Gateway. Ohne Häkchen entscheidet es selbst — eine neu angelegte llama.cpp-Startvorgabe bekommt Live-Timings, jede andere nicht, und eine bestehende Startvorgabe behält ihren gespeicherten Wert. Ein gesetztes Häkchen auf einer Startvorgabe, die nicht llama.cpp ist, wird beim Speichern abgelehnt — auch wenn es aus dem gespeicherten Wert stammt und niemand es angeklickt hat. Wird ein Speichern abgelehnt, bei dem es eigentlich um den Programmpfad ging: Häkchen entfernen und erneut speichern.',
  applicationResponsesMode: 'Codex (Responses-API)',
  applicationMessagesMode: 'Claude Code (Anthropic Messages)',
  applicationModeDisabled: 'Deaktiviert',
  applicationModeTranslate: 'Umwandlung',
  applicationModePassthrough: 'Durchreichen',
  applicationDecisionsMode: 'Entscheidungen (OpenAI Decisions)',
  applicationDecisionsModeAuto: 'Automatisch',
  applicationSystemOneMode: 'Entscheidungen (System One)',
  applicationDecisionsModeNote:
    'Gelten nur bei angehaktem decisions. OpenAI Decisions (/v1/decisions): Automatisch reicht an Upstreams durch, die es nativ beantworten, und wandelt sonst in System One um; Durchreichen ist für llama.cpp nicht verfügbar. System One (/v1/systemone): Automatisch reicht durch, wenn das Modell System One beantwortet, und wandelt sonst in OpenAI Decisions um, wenn das Modell dies beantwortet; Umwandlung ist für llama.cpp und vllm-sr nicht verfügbar. Ein OpenAI-Vendor-Konto mit API-Schlüssel bedient gpt-6-luna an beiden Decisions-Endpunkten (/v1/decisions durchgereicht, /v1/systemone umgewandelt).',
  applicationModeEmulate: 'Emulieren (Chat-Modell)',
  applicationDecisionEmulationNote:
    'Emulieren beantwortet Entscheidungen über das Chat-Modell des Servers. Die Wahrscheinlichkeiten sind geschätzt und nicht kalibriert. Tokens müssen dafür per decisions_emulation freigeschaltet sein, und die Antworten sind als emuliert markiert.',
  applicationLoadedModelsLegend: 'Geladene Modelle',
  applicationLoadedModelsPath: 'Status-Pfad',
  applicationLoadedModelsFormat: 'Format',
  applicationLoadedModelsNote:
    'Optionaler Pfad, den das Gateway abfragt, um zu erkennen, welche Modelle gerade geladen sind (z. B. /running bei llama-swap, /props bei llama.cpp, /v1/models bei vLLM). Leer lassen zum Deaktivieren. Ein Server-Agent, der geladene Modelle meldet, hat Vorrang.',
  applicationLoadedFormatAuto: 'Automatisch',
  applicationLoadedFormatOpenai: 'OpenAI (/v1/models)',
  applicationLoadedFormatLlamaSwap: 'llama-swap (/running)',
  applicationLoadedFormatLlamaCpp: 'llama.cpp (/props)',
  applicationLoadedFormatLitellm: 'LiteLLM (/health)',
  applicationLoadedFormatSdcpp: 'stable-diffusion.cpp (/sdapi/v1/sd-models)',
  applicationContextProbePath: 'Kontext-Probe-Pfad',
  applicationContextProbePathHelp:
    '„{model}“ wird durch den Upstream-Modellnamen ersetzt (nur geladene Modelle).',
  applicationContextProbeNote:
    'Optional. Endpoint für die Kontextgröße (llama.cpp „/props“). Leer = aus.',
  // server_agent: Das Gateway leitet die Werte der drei Sondenfelder selbst
  // ab, den Ladezustand aus /running des Agent-Routers und die Kontextgröße
  // je Modell über /upstream/{model}/props oder die Telemetrie des Agents.
  // Die Felder bleiben deaktiviert und werden beim Speichern geleert; dieser
  // Hinweis sagt, woher die Werte stattdessen kommen.
  applicationProbeFieldsDisabledNote:
    'Bei server_agent-Anwendungen leitet das Gateway Ladezustand und Kontextgröße selbst ab: den Ladezustand aus /running des Agent-Routers, die Kontextgröße je Modell aus dessen Runtime-Spezifikation (über /upstream/{model}/props oder die Telemetrie des Agents). Dieses Feld ist hier gesperrt und wird beim Speichern geleert.',
  applicationPathSuffixLabel: 'App-Pfad-Erweiterung',
  applicationApiTokenLabel: 'API-Token',
  applicationApiTokenNote:
    'Wird an den Upstream gesendet, nie zurückgegeben. Leer lassen, um den gespeicherten Token zu behalten.',
  applicationApiTokenSetPlaceholder: 'gesetzt',
  applicationApiTokenClear: 'Token löschen',
  applicationApiTokenHeaderLabel: 'Token-Header',
  applicationApiTokenHeaderHelp:
    'Leer = Authorization: Bearer; sonst der Header-Name (z. B. x-api-key).',
  applicationMetricsLegend: 'Metriken automatisch aktualisieren',
  applicationScheduledBenchmark: 'Geplanter Benchmark',
  applicationScheduledBenchmarkIntervalLabel: 'Benchmark-Intervall (Sekunden)',
  applicationOpportunisticMetrics: 'Opportunistische Aktualisierung (aus echtem Verkehr)',
  applicationMetricsNote:
    'Geplante Läufe starten nur bei leerem Server und überspringen gesperrte Metriken; opportunistische Aktualisierung schreibt die Geschwindigkeit aus echten Anfragen.',
  applicationAdvanced: 'Erweitert',
  applicationPriority: 'Priorität',
  applicationWeight: 'Gewichtung',
  applicationTimeout: 'Timeout (ms)',
  applicationAffinityTtl: 'Affinitäts-TTL (s)',
  applicationAdmissionQueueTimeout: 'Admission-Queue-Timeout (s)',
  applicationAdmissionQueueTimeoutHelp: '0 = warten bis der Client abbricht',
  applicationAlwaysReachable: 'Immer erreichbar',
  applicationHealthPath: 'Health-Pfad',
  applicationHealthMode: 'Health-Check-Modus',
  applicationHealthModePath: 'Health-Pfad prüfen',
  applicationHealthModeModelSync: 'Modell-Abgleich',
  applicationHealthModeNote:
    'Modell-Abgleich prüft die Erreichbarkeit über den Modell-Endpunkt und gleicht die Modelle bei jeder Prüfung automatisch ab.',
  applicationHealthIntervalLabel: 'Health-Check-Intervall',
  applicationHealthIntervalDefault: 'Standard (Systemeinstellung)',
  applicationHealthIntervalCustom: 'Benutzerdefiniert',
  applicationHealthIntervalSecondsLabel: 'Intervall (Sekunden)',
  applicationHealthIntervalNote:
    'Verwendet das Intervall aus den Systemeinstellungen (folgt Änderungen dort automatisch).',
  applicationHealthIntervalCurrent: 'Aktuell',
  applicationReachable: 'Erreichbar',
  applicationUnreachable: 'Nicht erreichbar',
  applicationReachableNever: 'Noch nicht geprüft',
  applicationProxyStatus: 'HTTPS-Proxy',
  applicationProxied: 'Proxied',
  applicationNotProxied: 'Nicht proxied',
  applicationProxyChipExcluded: 'Ausgenommen',
  applicationProxyLegend: 'HTTPS-Proxy',
  applicationProxyExcluded: 'Nicht Teil des Proxys (http/https verwalte ich selbst)',
  applicationProxyExcludedNote:
    'Das Gateway richtet für diese Anwendung keinen TLS-Proxy-Listener ein und ändert ihr Schema nie. http oder https wählen Sie oben selbst.',
  applicationProxyModeActiveNote: 'Der Agent dieses Servers betreibt den TLS-Proxy des Gateways.',
  applicationProxyModeOffNote:
    'Der Agent meldet cert_mode=off/files: er betreibt zurzeit keinen TLS-Proxy. Die Einstellung wird gespeichert und wirkt, sobald er in den Proxy-Modus wechselt.',
  applicationProxyModeUnknownNote:
    'Der Agent hat seinen cert_mode noch nicht gemeldet — normal kurz nach einem Gateway-Neustart oder bevor sein erstes Zertifikat installiert ist. Die Einstellung wird unabhängig davon gespeichert.',
  applicationProxyOutOfScopeNote:
    'Dieser Server ist nicht im Geltungsbereich des HTTPS-Umschalters — das Gateway betreibt hier keinen TLS-Proxy und ändert kein Anwendungsschema. (Zertifikate → HTTPS-Umschaltung, oder die Include/Exclude-Einstellung des Servers.)',
  applicationSchemeManagedNote:
    'Das Gateway setzt dieses Feld selbst: http, bis der TLS-Proxy des Agents bestätigt ist, danach https.',
  applicationProxyOwnTLSWarning: (domain: string) =>
    `Das Gateway prüft Ihr Zertifikat gegen den System-Truststore und die interne CA und erwartet es gültig für ${domain}.`,
  applicationProxyPortExcluded:
    'TLS-Proxy-Port: keiner — diese Anwendung ist vom Proxy ausgenommen.',
  applicationProxyPort: (port: number) => `TLS-Proxy-Port: ${port} (vom Gateway vergeben).`,
  applicationProxyPortUnassigned:
    'TLS-Proxy-Port: noch nicht vergeben — das Gateway vergibt ihn, sobald der Agent das nächste Mal seine Routen abruft (bis zu 15 min über POST, bis zu 6 h über WebSocket).',
  mappingGatewayName: 'Gateway-Modellname',
  mappingAppName: 'Anwendungs-Modellname',
  // Helper text under the read-only Anwendungs-Modellname on the agent runtime's
  // Modell-Zuordnung tab: the runtime spec owns that name (it is the spec's
  // upstream_model, what ${MODEL} expands to), so it is edited there.
  mappingAppNameReadOnly: 'Wird in der Runtime-Spezifikation bearbeitet (${MODEL}).',
  tableEndpoint: 'Endpoint',
  applicationCreate: 'Anwendung anlegen',
  applicationEdit: 'Bearbeiten',
  applicationSave: 'Speichern',
  applicationCancel: 'Abbrechen',
  applicationDelete: 'Löschen',
  applicationManage: 'Anwendungen',
  applicationDeleteConfirm: 'Anwendung wirklich löschen?',
  mappingCreate: 'Zuordnung anlegen',
  mappingEditTitle: 'Zuordnung bearbeiten',
  mappingEdit: 'Bearbeiten',
  mappingSave: 'Speichern',
  mappingCancel: 'Abbrechen',
  mappingDelete: 'Löschen',
  mappingManage: 'Modell-Zuordnungen',
  mappingDeleteConfirm: 'Zuordnung wirklich löschen?',
  mappingMetricsSection: 'Leistungsmetriken',
  mappingMetricsHint:
    'Optional. 0 = unbekannt. Spätere Benchmarks füllen diese Werte automatisch, sofern nicht gesperrt.',
  mappingContextSize: 'Kontextgröße',
  mappingEnergyWhPerToken: 'Energie (Wh/Token)',
  mappingGenTokensPerSecond: 'Tokens/s (Generierung)',
  mappingPromptTokensPerSecond: 'Tokens/s (Prompt)',
  mappingLoadTimeMs: 'Ladezeit (ms)',
  mappingIsMtp: 'MTP-Modell',
  mappingVisionCapable: 'Vision-Modell',
  // Die drei Zustände der Capability-Auswahl. "Unbekannt" ist der leere Wert:
  // keine Festlegung, im Speicher gar keine Zeile.
  mappingCapabilityUnknown: 'Unbekannt',
  mappingCapabilityYes: 'Ja',
  mappingCapabilityNo: 'Nein',
  // Was "Unbekannt" für DIESE Capability konkret bedeutet -- bewusst
  // unterschiedlich, weil die Erkennung es ist: Vision kommt von selbst
  // zurück, MTP nicht.
  // Task 6 (2026-09-10): Task 1 hat den festen MTP-Bonus des Scorers
  // gestrichen; dieser Hinweis darf seither keine Wirkung auf die
  // Server-Auswahl mehr behaupten. Der Chip ist reine Anzeige/
  // Operator-Vorbelegung (siehe legacyMTPCapabilityRow, Backend).
  mappingIsMtpUnknownHint:
    'Unbekannt = keine Festlegung. MTP wird nicht neu erkannt — an einer bestehenden Zuordnung prüft es nichts. Dieser Chip ist rein informativ und hat keinen Einfluss auf die Server-Auswahl.',
  mappingVisionCapableUnknownHint:
    'Unbekannt = keine Festlegung. Automatisch neu erkannt wird Vision nur, wenn der Upstream wirklich ein llama.cpp-/props-Dokument liefert (Sekunden bis rund 30 s); bei Router-, vLLM- oder Ollama-Upstreams bleibt es unbestimmt, bis es jemand setzt.',
  mappingImageCapable: 'Bilderzeugung',
  mappingImageCapableUnknownHint:
    'Unbekannt: für dieses Mapping ist nicht festgelegt, ob es Bilder erzeugt. Automatisch erkannt wird das in drei Fällen: bei einer stable-diffusion.cpp-Anwendung, die das Gateway direkt erreicht (mit dem nächsten Health-Check, rund 30 s), bei einem stable-diffusion.cpp-Modell, das der Server-Agent startet (Agent 0.7.4 oder neuer), sobald es einmal gelaufen ist, und bei einem Ollama-Modell, das der Server-Agent startet, sobald Ollama für dieses Modell die Fähigkeit „image“ meldet (dann nur als Ja). Eine Startkonfiguration, die noch nie gelaufen ist, hat noch kein Ergebnis, und eine Bildanfrage startet sie nicht: dort „Angeheftet (nie beenden)“ ankreuzen, sie einmal starten oder dies auf Ja setzen. Überall sonst setze es auf Ja, um die Bilderzeugung für dieses Modell freizugeben.',
  // Bildbearbeitung ist KEIN erkanntes Merkmal, sondern vom Gateway aus der
  // Bilderzeugung abgeleitet (Bilderzeugung = Ja und kein „Nein“ hier). Darum
  // gibt es nur zwei Auswahlen: Unbekannt (= abgeleitet) und Nein (die
  // Ausnahme des Betreibers); ein „Ja“ würde nichts ändern.
  mappingImageEdit: 'Bildbearbeitung',
  mappingImageEditUnknownHint:
    'Unbekannt = aus der Bilderzeugung abgeleitet: Ein Modell, das Bilder erzeugt, nimmt auch Bildbearbeitungen an (/v1/images/edits). Setze „Nein“ für eine Zuordnung, die keine Bildbearbeitung bedienen soll, zum Beispiel einen Upstream ohne /v1/images/edits. Die Bilderzeugung bleibt davon unberührt. Ein „Ja“ gibt es nicht, weil das Gateway es bereits ableitet.',
  // Sprachsynthese und Transkription sind erkannte Merkmale wie die
  // Bilderzeugung: Ein „Nein“ steht nur dem Probe-Schreiber zu und wird hier
  // nie angeboten. Ein vom Server-Agent gestartetes Audio-Modell erhält sein
  // Ergebnis seit Server-Agent 0.9.1 aus dessen eigener Abfrage von /v1/models;
  // „Ja“ ist dort der Override des Betreibers und der Ausweg bei einem älteren
  // Agent oder einem nicht gelisteten Modell.
  mappingSpeechCapable: 'Sprachsynthese',
  mappingSpeechCapableUnknownHint:
    'Unbekannt: für dieses Mapping ist nicht festgelegt, ob es Sprache synthetisiert. Das wird automatisch aus dem Feld „task“ in /v1/models des audio.cpp-Servers erkannt: durch das Gateway mit dem nächsten Health-Check bei einem statischen Server, den es direkt erreicht, und durch den Server-Agent (ab Version 0.9.1) bei einem Modell, das er startet. Wo das noch kein Ergebnis geliefert hat, etwa bei einem älteren Agent oder einem Modell, das die Auflistung nicht nennt, setze es auf Ja, um die Sprachsynthese freizugeben. Ein hier gesetztes Ja hat Vorrang vor der automatischen Erkennung.',
  // Die Verfeinerungen der Sprachsynthese und Transkription: audio.cpp setzt
  // sie selbst aus Modus und Task in /v1/models; ein „Nein“ ist dem Probe
  // vorbehalten. Jede andere Engine (sglang_omni hat keine Abfrage) braucht das
  // manuelle Ja.
  mappingSpeechStreaming: 'Sprachsynthese gestreamt',
  mappingSpeechStreamingUnknownHint:
    'Unbekannt: Eine Sprachanfrage mit stream=true wird als einmalige, gepufferte Antwort beantwortet. Bei audio.cpp setzt das Gateway bzw. der Server-Agent dies selbst aus dem Feld „mode“ in /v1/models („streaming“). Andere Engines wie sglang_omni werden nicht abgefragt: Setze es dort auf Ja, damit das Gateway die Sprachausgabe als Stream weiterreicht.',
  mappingSpeechClone: 'Benötigt Referenzstimme (Klon)',
  mappingSpeechCloneHint:
    'Ja kennzeichnet ein Modell, das Sprache nur in einer mitgeschickten Referenzstimme erzeugt. Es schaltet KEIN Stimmklonen frei: Das Modell wird aus der Sprachmodell-Auswahl des Portal-Chats ausgeblendet, weil eine Chat-Anfrage keine Referenzstimme mitschicken kann (außer das Gateway hat für das Modell vorkonfigurierte Stimmen gefunden). Bei audio.cpp wird es automatisch aus dem Feld „task“ in /v1/models („clon“) gesetzt; setze es nur für das Modell einer anderen Engine auf Ja, das eine Referenzstimme verlangt.',
  mappingSpeechVoiceDesign: 'Stimmdesign (Stimmbeschreibung)',
  mappingSpeechVoiceDesignHint:
    'Ja kennzeichnet ein Modell, das eine Stimmbeschreibung in natürlicher Sprache annimmt (Voice Design): Der Sprach-Composer des Portal-Chats bietet dann ein Feld „Stimmbeschreibung“ an und schickt den Text als „instructions“ an das Modell. Keine Engine-Abfrage setzt dies; nötig ist es für Engines ohne Capability-Abfrage wie sglang_omni, etwa für Ming-3.0-tts-0.5B mit Voice-Design-Unterstützung.',
  mappingTranscriptionStreaming: 'Transkription gestreamt',
  mappingTranscriptionStreamingUnknownHint:
    'Unbekannt: Eine Transkription mit stream=true wird als einmalige, gepufferte Antwort beantwortet. Bei audio.cpp setzt das Gateway bzw. der Server-Agent dies selbst aus dem Feld „mode“ in /v1/models („streaming“). Andere Engines wie sglang_omni werden nicht abgefragt: Setze es dort auf Ja, damit das Gateway das Transkript als Stream weiterreicht.',
  mappingDecisionCapable: 'Entscheidungen (System One)',
  mappingDecisionCapableUnknownHint:
    'Unbekannt: für dieses Mapping ist nicht festgelegt, ob es System-One-Entscheidungen liefert. Das ermittelt die Prüfung der Entscheidungsmodelle automatisch. Wo sie noch kein Ergebnis geliefert hat, setze es auf Ja, um POST /v1/systemone für dieses Modell freizugeben. Ein hier gesetztes Ja hat Vorrang vor der automatischen Erkennung.',
  mappingDecisionOpenaiCapable: 'Entscheidungen (OpenAI Decisions)',
  mappingDecisionOpenaiCapableUnknownHint:
    'Unbekannt: für dieses Mapping ist nicht festgelegt, ob sein Upstream OpenAI Decisions nativ beantwortet. Das ermittelt die Prüfung der Entscheidungsmodelle automatisch. Wo sie noch kein Ergebnis geliefert hat, setze es auf Ja, um POST /v1/decisions für dieses Modell durchzureichen. Ein hier gesetztes Ja hat Vorrang vor der automatischen Erkennung.',
  mappingTranscriptionCapable: 'Transkription',
  mappingTranscriptionCapableUnknownHint:
    'Unbekannt: für dieses Mapping ist nicht festgelegt, ob es Audio transkribiert. Das wird automatisch aus dem Feld „task“ in /v1/models des audio.cpp-Servers erkannt („asr“ steht für Transkription): durch das Gateway mit dem nächsten Health-Check bei einem statischen Server, den es direkt erreicht, und durch den Server-Agent (ab Version 0.9.1) bei einem Modell, das er startet. Wo das noch kein Ergebnis geliefert hat, etwa bei einem älteren Agent oder einem Modell, das die Auflistung nicht nennt, setze es auf Ja, um die Transkription freizugeben. Ein hier gesetztes Ja hat Vorrang vor der automatischen Erkennung.',
  // Embedding und Reranker sind keine erkannten Merkmale: Nichts im Gateway
  // prüft sie, und kein Paar ist reserviert -- darum bieten beide Steuerungen,
  // wie Vision, alle drei Zustände an, und das Urteil des Betreibers ist die
  // einzige Quelle. Sie legen die Rolle des Modells fest (Vektor-Encoder bzw.
  // Reranker statt Textgenerator), siehe DeriveRole im Backend.
  mappingEmbeddingCapable: 'Embedding-Modell',
  mappingEmbeddingCapableUnknownHint:
    'Unbekannt = keine Festlegung. Das Gateway erkennt Embedding-Modelle nicht selbst; automatisch gesetzt wird es nur bei einem Ollama-Modell, das der Server-Agent startet und für das Ollama die Fähigkeit „embedding“ meldet. Überall sonst setze es auf Ja, um das Modell als Embedding-Modell (Vektor-Encoder, kein Textgenerator) zu kennzeichnen. Das Gateway leitet daraus die Rolle des Modells ab.',
  mappingRerankCapable: 'Reranker-Modell',
  mappingRerankCapableUnknownHint:
    'Unbekannt = keine Festlegung. Das Gateway erkennt Reranker-Modelle nicht; sie werden ausschließlich vom Betreiber gekennzeichnet. Setze es auf Ja, um das Modell als Reranker (bewertet Anfrage-Dokument-Paare, kein Textgenerator) zu kennzeichnen. Das Gateway leitet daraus die Rolle des Modells ab.',
  mappingRealtimeCapable: 'Realtime (WebSocket)',
  mappingRealtimeCapableUnknownHint:
    'Unbekannt = kein Urteil hinterlegt. Das Gateway erkennt Realtime-Modelle nicht selbst. /v1/realtime leitet ein Modell nur weiter, wenn hier Ja steht, auf einem sglang_omni-Server, der mit --enable-realtime gestartet wurde und dessen Agent mindestens 0.20.0 ist.',
  // Reasoning-Stufen eines Mappings (llama.cpp, vLLM, llama-swap, Strata):
  // automatisch aus /props erkannt, für Strata eingebaut, oder vom Betreiber
  // festgelegt.
  mappingReasoning: 'Reasoning-Stufen',
  mappingReasoningModeAuto: 'automatisch',
  mappingReasoningModeLevels: 'Stufen festlegen',
  mappingReasoningModeNone: 'kein Reasoning',
  mappingReasoningLevels: 'Angebotene Stufen',
  mappingReasoningDefault: 'Standard-Stufe',
  mappingReasoningDefaultUnset: 'Wie Vorlage (nicht gesetzt)',
  mappingReasoningDefaultHint: 'Wird gesendet, wenn ein Client keine Stufe angibt.',
  mappingReasoningLevelsRequired: 'Wähle mindestens eine Stufe.',
  mappingReasoningOffOnly: '„Aus“ darf nicht die einzige Reasoning-Stufe sein.',
  mappingReasoningSourceProbed: (date: string) =>
    `automatisch erkannt (llama.cpp) · erkannt am ${date}`,
  mappingReasoningSourceManual: 'manuell',
  mappingReasoningSourceBuiltin: 'Strata-Standard',
  mappingReasoningUnknownHint:
    'Noch nichts erkannt: Neuere llama.cpp-Versionen melden ihre Stufen in /props, ältere Backends und vLLM nicht. Über llama-swap oder einen Agent-Router wird ein Modell nur geprüft, solange es geladen ist; ein nie geladenes Modell bleibt unerkannt. Ohne Stufen leitet das Gateway keine angefragte Reasoning-Stufe weiter; lege sie dann hier fest.',
  mappingReasoningDetected: (levels: string) => `Erkannte Stufen: ${levels}`,
  mappingReasoningDetectedNone: 'Erkannte Stufen: keine',
  mappingReasoningBuiltinLevels: (levels: string) =>
    `Von Strata dokumentierte Stufen: ${levels}. Ohne angefragte Stufe entscheidet Strata.`,
  mappingReasoningDefaultMark: (label: string) => `${label} (Standard)`,
  reasoningLevelOff: 'Aus',
  reasoningLevelMinimal: 'Minimal',
  reasoningLevelLow: 'Niedrig',
  reasoningLevelMedium: 'Mittel',
  reasoningLevelHigh: 'Hoch',
  reasoningLevelXhigh: 'Sehr hoch',
  reasoningLevelMax: 'Maximal',
  mappingMetricsLocked: 'Metriken gesperrt',
  mappingMaxConcurrency: 'Max. Parallelität',
  mappingRecommendedConcurrency: 'Empfohlene Parallelität',
  mappingGenTpsAtCapacity: 'Tokens/s (max. Kapazität)',
  // #340: die Audio-Metriken, neben den Text-Metriken und unter derselben Sperre.
  mappingAudioMetricsSection: 'Audio-Metriken',
  mappingAudioMetricsHint:
    'Optional. Bei × Echtzeit und der Zeit bis zur ersten Ausgabe heißt leer oder 0 „nicht gemessen“. Die Audio-Messung (Geschwindigkeit, Kapazität, Beide) füllt diese Werte, sofern die Metriken nicht gesperrt sind. Die Echtzeit-Parallelität gilt nur zusammen mit ihrer Begrenzung und gehört dann dazu: Bei „Leistung“ ist sie eine gemessene Obergrenze, und 0 heißt „nicht echtzeitfähig“ (schon ein einzelner Strom ist zu langsam); bei „Ressourcen“ und „Höchstzahl erreicht“ ist sie eine Untergrenze, und 0 heißt „≥ 0“. „Unbekannt“ löscht beide.',
  mappingAudioRateX: '× Echtzeit (ein Strom)',
  mappingAudioTtfaMs: 'Zeit bis zur ersten Ausgabe (ms)',
  mappingAudioRealtimeConcurrency: 'Echtzeit-Parallelität',
  mappingAudioRealtimeConcurrencyRequired: (limit: AudioConcurrencyLimit | '') =>
    audioCountRequiredDe(limit),
  mappingAudioConcurrencyLimit: 'Begrenzt durch',
  mappingAudioConcurrencyLimitUnknown: audioLimitDe(''),
  mappingAudioConcurrencyLimitPerformance: audioLimitDe('performance'),
  mappingAudioConcurrencyLimitResources: audioLimitDe('resources'),
  mappingAudioConcurrencyLimitCap: audioLimitDe('cap'),
  mappingProbeContext: 'Kontextgröße ermitteln',
  mappingProbeContextRunning: 'Wird ermittelt…',
  mappingProbeContextFailed: 'Kontextgröße konnte nicht ermittelt werden',
  mappingContextProbePending:
    'Die Ermittlung der Kontextgröße dauert länger als erwartet; starte sie erneut, sobald der Server wieder frei ist.',
  // Why the context probe is disabled for an images-only mapping: the probe
  // loads the model with a chat prompt, which the gateway refuses for it.
  mappingProbeContextImagesOnly:
    'Nicht verfügbar: Dieses Modell erzeugt nur Bilder (seine API-Varianten nennen openai_images, aber weder openai noch anthropic). Die Kontextgröße wird mit einem Chat-Prompt ermittelt, den ein Bildmodell nicht beantwortet.',
  mappingProbeContextDecisionsOnly:
    'Nicht verfügbar: Dieses Modell liefert nur Entscheidungen (seine API-Varianten nennen decisions, aber weder openai noch anthropic). Die Kontextgröße wird mit einem Chat-Prompt ermittelt, den ein reines Entscheidungsmodell nicht beantwortet.',
  mappingProbeContextAudioOnly:
    'Nicht verfügbar: Dieses Modell stellt nur Audio bereit (seine API-Varianten nennen openai_audio, aber weder openai noch anthropic). Die Kontextgröße wird mit einem Chat-Prompt ermittelt, den ein reines Audio-Modell nicht beantwortet.',
  runtimeAdmin: 'Agent-gesteuerte Runtime',
  runtimeSpecs: 'Runtime-Spezifikationen',
  runtimeSpecEdit: 'Runtime-Spezifikation bearbeiten',
  runtimeSpecBinary: 'Programmpfad',
  // RuntimeSpec Type: der explizite Backend-Typ ('' = Automatisch aus dem
  // Programmpfad erkennen), plus die zwei Pfad-Overrides. Die drei
  // schreibgeschützten Echos direkt darunter zeigen, worauf der Agent das
  // tatsächlich auflöst -- auch im Automatik-Modus.
  runtimeSpecType: 'Typ',
  runtimeSpecTypeAuto: 'Automatisch (aus Programmpfad erkennen)',
  runtimeSpecTypeVllm: 'vLLM',
  runtimeSpecTypeLlamaCpp: 'llama.cpp',
  runtimeSpecTypeTgi: 'TGI',
  runtimeSpecTypeOllama: 'Ollama',
  runtimeSpecTypeStableDiffusionCpp: 'stable-diffusion.cpp',
  runtimeSpecTypeVllmSr: 'vLLM Semantic Router',
  runtimeSpecTypeSglang: 'SGLang',
  runtimeSpecTypeSglangOmni: 'sglang-omni',
  runtimeSpecTypeStrata: 'Strata',
  runtimeSpecTypeAudioCpp: 'audio.cpp',
  runtimeSpecTypeCustom: 'Benutzerdefiniert',
  runtimeSpecMetricsPath: 'Metrics-Pfad (Override)',
  runtimeSpecMetricsPathHelp: 'Leer = Standardpfad des erkannten/gewählten Typs verwenden.',
  runtimeSpecContextProbePath: 'Context-Probe-Pfad (Override)',
  runtimeSpecContextProbePathHelp: 'Leer = Standardpfad des erkannten/gewählten Typs verwenden.',
  runtimeSpecEffectiveType: 'Effektiver Typ',
  runtimeSpecResolvedMetricsPath: 'Aufgelöster Metrics-Pfad',
  runtimeSpecResolvedContextProbePath: 'Aufgelöster Context-Probe-Pfad',
  runtimeSpecArgs: 'Argumente',
  runtimeSpecEnv: 'Umgebungsvariablen',
  runtimeSpecWorkDir: 'Arbeitsverzeichnis',
  runtimeSpecGpus: 'GPUs',
  runtimeSpecVram: 'VRAM (MB)',
  runtimeSpecVramTotal: 'VRAM gesamt',
  runtimeSpecRam: 'RAM',
  runtimeSpecIdleTimeout: 'Leerlauf-Timeout (s)',
  runtimeSpecStartupTimeout: 'Start-Timeout (s)',
  runtimeSpecPinned: 'Angeheftet (nie beenden)',
  runtimeSpecEnabled: 'Aktiviert',
  // #340: several instances (processes) of one spec on its server.
  runtimeSpecReplicable: 'Mehrere Instanzen',
  runtimeSpecReplicableHint:
    'Sind alle laufenden Instanzen ausgelastet, startet der Agent eine weitere – nur in freie Ressourcen, ohne ein anderes Modell zu verdrängen. Jede Instanz lauscht auf ihrem eigenen Port, daher muss der Listen-Port 0 sein. „Angeheftet“ hält Instanz 0 am Laufen.',
  runtimeSpecMinInstances: 'Mindestanzahl Instanzen',
  runtimeSpecMaxInstances: 'Höchstanzahl Instanzen',
  runtimeSpecMaxInstancesUnlimited:
    'Leer = unbegrenzt: Instanzen kommen hinzu, solange freie Ressourcen und das Prozesslimit des Servers es erlauben.',
  runtimeSpecInstanceParallelism: 'Parallele Anfragen pro Instanz',
  // A warning, never a refusal: the minimum stays as saved.
  runtimeSpecMinExceedsRealtime:
    'Die Mindestanzahl liegt über der für dieses Modell gemessenen Echtzeit-Parallelität: Sind so viele Instanzen gleichzeitig ausgelastet, hält mindestens eine nicht mehr mit der Echtzeit Schritt. Das ist nur ein Hinweis – die Einstellung bleibt gültig.',
  // The measured startup (measured for every spec), shown on its own while
  // the box is ticked on a spec not STORED with instances.
  runtimeSpecMeasuredStartup: (startupMs: number) => measuredStartupDe(startupMs),
  // The measured startup and the idle timeout the gateway actually pushes to
  // the agent for the STORED spec: the larger of the manual value and the one
  // derived from the startup, so it is named as the one in effect. 0 in effect
  // is "never unloaded" (an agent without instance support keeps the manual 0).
  runtimeSpecAutoIdleTimeout: (seconds: number, startupMs: number) =>
    `${measuredStartupDe(startupMs)} · wirksamer Leerlauf-Timeout: ${
      seconds > 0 ? `${seconds} s` : 'keiner – nie entladen'
    }`,
  runtimeSpecIdleTimeoutNever: 'nie entladen',
  runtimeSpecIdleTimeoutOverrideHint:
    'Bei mehreren Instanzen auf einem Agenten mit Instanzunterstützung: 0 = keine manuelle Vorgabe – der Gateway leitet den Leerlauf-Timeout aus der gemessenen Startzeit ab. Ein Wert hier gilt, sobald er über dem automatischen liegt. Ein Agent ohne Instanzunterstützung behält 0 als „nie entladen“.',
  // The role-grouped co-residency editor.
  runtimeCoresidency: 'Koresidenz',
  runtimeCoresidencyHint:
    'Legen Sie fest, welche Modell-Prozesse gleichzeitig auf demselben Server laufen dürfen – unabhängig davon, welche GPUs sie belegen. Was Sie nicht festlegen, folgt dem Standard des Servers.',
  coresidencyModeLabel: 'Standard für nicht festgelegte Paare',
  coresidencyModeOptOut: 'Erlaubt (Opt-out)',
  coresidencyModeOptIn: 'Nicht erlaubt (Opt-in)',
  coresidencyDefaultAllowedHint:
    'Standard = erlaubt: Zwei Modelle dürfen zusammen laufen, solange Sie das Paar nicht ausdrücklich verbieten. Ihre ausdrücklichen Einstellungen bleiben beim Umschalten erhalten.',
  coresidencyDefaultDeniedHint:
    'Standard = nicht erlaubt: Zwei Modelle laufen nur zusammen, wenn Sie das Paar ausdrücklich erlauben. Ihre ausdrücklichen Einstellungen bleiben beim Umschalten erhalten.',
  coresidencyVerdictAllow: 'Erlaubt',
  coresidencyVerdictForbid: 'Verboten',
  coresidencyVerdictDefaultAllowed: 'Standard (erlaubt)',
  coresidencyVerdictDefaultDenied: 'Standard (nicht erlaubt)',
  coresidencySearch: 'Modelle suchen',
  coresidencyModelList: 'Modelle',
  coresidencyExceptions: (n: number) =>
    n === 1 ? '1 ausdrückliche Einstellung' : `${n} ausdrückliche Einstellungen`,
  coresidencyDetailHint:
    'Mit welchen Modellen darf dieses Modell gleichzeitig laufen? Eine Gruppe setzt alle ihre Modelle auf einmal; einzelne Modelle können davon abweichen.',
  coresidencyRoleAsr: 'Spracherkennung (ASR)',
  coresidencyRoleTts: 'Sprachausgabe (TTS)',
  coresidencyRoleImage: 'Bild',
  coresidencyRoleEmbedding: 'Embedding',
  coresidencyRoleReranker: 'Reranker',
  coresidencyRoleChat: 'Chat',
  coresidencyRoleOther: 'Sonstige',
  coresidencyGroupSize: (n: number) => (n === 1 ? '1 Modell' : `${n} Modelle`),
  coresidencyGroupMixed: 'gemischt',
  coresidencyFromGroup: 'von Gruppe',
  coresidencyGroupControl: (role: string) => `Alle Modelle der Gruppe ${role}`,
  coresidencyMemberControl: (name: string) => `Koresidenz mit ${name}`,
  coresidencyGroupToggle: (role: string) => `Gruppe ${role} ein- oder ausklappen`,
  coresidencyNeedTwo:
    'Mindestens zwei Startkonfigurationen werden benötigt, um die Koresidenz zu verwalten.',
  coresidencyNoMatch: 'Kein Modell passt zur Suche.',
  coresidencyResize: 'Breite der Modellliste ändern',
  coresidencySaving:
    'Die vorige Änderung wird gerade gespeichert – gleich nimmt die Ansicht wieder Änderungen an.',
  coresidencyFileMode:
    'Schreibgeschützt: Der Agent verwaltet seine Prozesse aus seiner eigenen lokalen Datei. Die Koresidenz wird dort gepflegt, nicht hier.',
  runtimeLimits: 'Runtime-Limits',
  runtimeLimitsIntro:
    'Pro-GPU-VRAM-Budgets und die maximale Zahl gleichzeitig laufender Prozesse für diesen Server festlegen.',
  runtimeGpuBudget: 'GPU-VRAM-Budget (MB)',
  runtimeMaxProcesses: 'Max. gleichzeitige Prozesse',
  runtimeGpuDriftWarning:
    'Die Hardware an diesem GPU-Index hat sich seit der Budget-Anlage verändert (z. B. durch ein Treiber-Update oder Hardware-Tausch); der Server bleibt dadurch weiterhin in Betrieb.',
  runtimeGpuDriftIconLabel: 'GPU-Hardware-Warnung',
  runtimeGpuDriftExpected: 'Erwartet',
  runtimeGpuDriftCurrent: 'Aktuell',
  runtimeLiveStatus: 'Live-Status',
  // Task 6 (probe-reachability-and-model-status): whether the agent's last
  // per-model /metrics and context probe actually reached the server -- so an
  // operator who forgot llama.cpp's --metrics flag sees it instead of
  // silently reading a 0 everywhere. "na" (this runtime type has no such
  // endpoint, e.g. Ollama has no /metrics) is deliberately worded and coloured
  // apart from "unreachable" (a path IS configured but the last probe
  // failed) -- conflating them would make a healthy Ollama model look broken.
  runtimeProbesColumn: 'Sondierungen',
  runtimeProbeMetricsPrefix: 'M',
  runtimeProbeContextPrefix: 'C',
  runtimeProbeStateOk: 'Erreichbar',
  runtimeProbeStateUnreachable: 'Nicht erreichbar',
  runtimeProbeStateNa: 'Nicht zutreffend',
  runtimeProbeStateRouter: 'Router-Modus',
  runtimeProbeTooltipOk: 'Der Endpunkt ist erreichbar und wird abgefragt.',
  runtimeProbeTooltipUnreachable:
    'Dieser Endpunkt ist aktuell nicht erreichbar. Prüfen Sie die Serverargumente bzw. den konfigurierten Endpunkt (z. B. --metrics bei llama.cpp).',
  runtimeProbeTooltipNa: 'Dieser Runtime-Typ bietet diesen Endpunkt nicht.',
  runtimeProbeTooltipRouter:
    'Dieser Server läuft im Multi-Modell-Router-Modus von llama.cpp; dieser Endpunkt kann für den Server als Ganzes nicht antworten. Pro-Modell-Werte liegen unter /v1/models.',
  runtimeStateStopped: 'Gestoppt',
  runtimeStateStarting: 'Startet…',
  runtimeStateRunning: 'Läuft',
  runtimeStateDraining: 'Wird geleert',
  runtimeStateBackoff: 'Wartet nach Absturz',
  runtimeStateStartFailed: 'Start fehlgeschlagen',
  runtimeStateCrashed: 'Abgestürzt',
  runtimeStatePendingVram: 'Wartet auf VRAM',
  runtimeStateNotPermitted: 'Nicht zulässig',
  runtimeLastError: 'Letzter Fehler',
  runtimeForceStart: 'Start erzwingen',
  runtimeForceStop: 'Stopp erzwingen',
  runtimeClearOverride: 'Übersteuerung aufheben',
  // Die Prozess-Aktionen einer Live-Status-Zeile. „Starten“ und „Stoppen“
  // wirken einmal und schreiben nichts; „anheften“ setzt die dauerhafte
  // Übersteuerung.
  runtimeStart: 'Starten',
  runtimeStop: 'Stoppen',
  runtimePinRunning: 'Laufend anheften',
  runtimePinStopped: 'Gestoppt anheften',
  runtimeStartMore: 'Startet eine weitere Instanz dieses Modells',
  runtimeStartForceStopped: 'Gestoppt angeheftet – erst Übersteuerung aufheben',
  runtimeStartMaxInstances: (max: number) =>
    max === 1
      ? 'Die eine Instanz, die diese Startvorgabe erlaubt, ist bereits belegt (läuft, startet oder fährt noch herunter). Abwarten, bis eine heruntergefahren ist, oder die Höchstanzahl Instanzen anheben.'
      : `Alle ${max} Instanzen, die diese Startvorgabe erlaubt, sind bereits belegt (laufen, starten oder fahren noch herunter). Abwarten, bis eine heruntergefahren ist, oder die Höchstanzahl Instanzen anheben.`,
  runtimeStopProtected:
    'Diese Instanz hält die Startvorgabe am Laufen; der Agent würde sie sofort wieder starten. Auswege: Übersteuerung aufheben, Mindestanzahl Instanzen senken, „Angeheftet“ abwählen oder die Admin-Übersteuerung der Startvorgabe auf „Stopp erzwingen“ setzen.',
  runtimeStopFeatureMissing:
    'Der Agent dieses Servers kann keine einzelne Instanz stoppen: Ihm fehlt die Funktion „runtime_stop“ (ab Agent 0.17.0). Den Agenten aktualisieren.',
  runtimeStopHigherDraining:
    'Eine höhere Instanz dieses Modells wird noch geleert. Instanzen werden von der höchsten an gestoppt; „Stoppen“ geht hier wieder, sobald sie gestoppt ist.',
  runtimeStartFeatureMissing:
    'Der Agent dieses Servers kann keine weitere Instanz starten: Ihm fehlt die Funktion „runtime_instances“ (ab Agent 0.16.0). Den Agenten aktualisieren.',
  runtimeStartedRunning: (target: string) => `„${target}“ läuft.`,
  runtimeStartedStarting: (target: string) =>
    `„${target}“ startet. Die Statuszeilen zeigen den Fortschritt.`,
  runtimeStopStopping: (target: string) => `„${target}“ wird gestoppt.`,
  runtimeStopStopped: (target: string) => `„${target}“ ist bereits gestoppt.`,
  runtimeManagedLocally: 'Wird lokal vom Agenten verwaltet (Datei-Modus)',
  runtimeManagedOnlyBanner: 'Dieser Server akzeptiert nur agent-gesteuerte Anwendungen.',
  runtimeManagedOnlyCreateBlocked:
    'Die server_agent-Anwendung dieses Servers ist bereits angelegt, und pro Server läuft genau ein Agent — es lässt sich hier also keine weitere Anwendung mehr anlegen. Bearbeiten oder löschen Sie die vorhandene.',
  runtimeIneffectiveSpecs:
    'Diese Runtime-Spezifikationen liegen im Gateway (Reiter „Runtime-Spezifikationen“ dieser Anwendung) und haben keine Wirkung, solange der Agent seine Prozesse aus seiner eigenen lokalen Datei verwaltet. Sie werden nicht gelöscht und greifen wieder, sobald die Konfigurationsquelle des Agenten zurück auf „Gateway“ gestellt wird. Im Datei-Modus sind sie hier weder einsehbar noch bearbeitbar.',
  runtimeTimeoutWarning:
    'Das Anwendungs-Timeout ist kürzer als der längste Start-Timeout einer aktivierten Spezifikation; ein kalter Modellstart schlägt dadurch fehl.',
  runtimeBinaryPathOsMismatchWarning:
    'Mindestens ein Programmpfad passt nicht zum Betriebssystem, das der Agent dieses Servers meldet (z. B. ein Windows-Pfad wie „C:\\…“ auf einem Linux-Server oder umgekehrt). Der Agent wird den Prozess ablehnen. Der Pfad wird nicht blockiert – gemeldet wird nur, was die Telemetrie hergibt.',
  runtimeFlavorNotOnApplicationWarning:
    'Eine Runtime-Spezifikation nennt eine API-Variante, die ihre Anwendung nicht deklariert. Diese Variante hat keine Wirkung.',
  runtimeTextOnStableDiffusionWarning:
    'Eine Runtime-Spezifikation für stable-diffusion.cpp nennt eine Text-API-Variante (openai oder anthropic) oder gar keine Variante. sd-server hat keinen Chat-Endpunkt, deshalb schlagen Textanfragen an ihr Modell fehl.',
  runtimeTextOnVllmSrWarning:
    'Eine Runtime-Spezifikation für vLLM Semantic Router nennt eine Text-API-Variante (openai oder anthropic). Der Worker bedient nur POST /v1/systemone, deshalb schlagen Textanfragen an sein Modell fehl.',
  runtimeNoAudioOnSglangOmniWarning:
    'Die Runtime-Spezifikation für sglang-omni nennt keine Variante openai_audio. Deshalb werden Sprachsynthese- und Transkriptionsanfragen nicht an sie geleitet.',
  runtimeSpecsIntro: 'Startkonfigurationen der Modell-Zuordnungen dieser Anwendung verwalten.',
  runtimeSpecCreate: 'Spezifikation anlegen',
  runtimeSpecEditAction: 'Bearbeiten',
  runtimeSpecDelete: 'Spezifikation löschen',
  runtimeSpecDeleteConfirm:
    'Runtime-Spezifikation wirklich löschen? Die Modell-Zuordnung bleibt erhalten.',
  runtimeSpecDeleteStateLoading:
    'Löschen ist gesperrt, solange noch nicht bekannt ist, ob für diese Zuordnung eine Runtime-Spezifikation existiert – die Abfrage läuft noch.',
  runtimeSpecDeleteStateUnknown:
    'Löschen ist gesperrt: Die Runtime-Spezifikation dieser Zuordnung konnte nicht geladen werden, daher ist unbekannt, ob eine existiert. Über „Bearbeiten“ erneut laden.',
  // The Modell-Zuordnung TAB label. Same string as the spec form's section
  // heading below, and deliberately so: it is the operator's own word for the
  // mapping table, which now has its own tab left of the launch specs.
  runtimeMappingTab: 'Modell-Zuordnung',
  runtimeMappingCreateHint:
    'Neue Modelle werden im Reiter „Runtime-Spezifikationen“ angelegt — Zuordnung und Spezifikation entstehen dort zusammen.',
  // The spec form's first heading. It is no longer "the mapping": the status
  // select moved to the Modell-Zuordnung tab and the gateway name is
  // read-only here, so what is left in that block are two model NAMES.
  runtimeSpecModelSection: 'Modell-Namen',
  runtimeSpecGatewayNameReadOnly: 'Wird im Reiter „Modell-Zuordnung“ bearbeitet.',
  runtimeSpecConfigSection: 'Startkonfiguration',
  runtimeSpecListenPort: 'Listen-Port',
  runtimeSpecListenPortHelp: '0 = automatisch einen freien Port wählen',
  runtimeSpecHealthPath: 'Health-Pfad',
  runtimeSpecHealthTimeout: 'Health-Timeout (s)',
  runtimeSpecAdmissionWaitTimeout: 'Wartezeit bis Zulassung (s)',
  runtimeSpecAdminState: 'Admin-Übersteuerung',
  runtimeSpecRamEstimate: 'RAM-Schätzung (MB)',
  runtimeSpecRamEstimateHint:
    'Ihre Schätzung des Arbeitsspeichers (RAM) auf dem Host, den dieser Prozess belegt, in MB. Ein Wert gilt für die ganze Spec, nicht pro GPU. 0 bedeutet „unbekannt“, nicht „braucht keinen RAM“. Der Agent misst den tatsächlichen RAM-Verbrauch, sobald der Prozess läuft; die Tabelle zeigt den größeren der beiden Werte.',
  runtimeSpecSetVisibleDevices: 'GPU-Zuweisung erzwingen',
  // The single-word states the table column shows, so an operator reads the
  // enforcement mechanism at a glance: off, or via arguments, or via env var.
  runtimeSpecVisibleDevicesValueOff: 'AUS',
  runtimeSpecVisibleDevicesValueArgs: 'Argumente',
  runtimeSpecVisibleDevicesValueEnv: 'Umgebungsvariable',
  runtimeSpecSetVisibleDevicesHint:
    'Ohne diese Option sind die GPU-Zeilen unten nur eine Angabe: Sie steuern die Zulassungs-Rechnung und die VRAM-Messung, hindern den Prozess aber nicht daran, auf einer anderen Karte zu landen – die Buchhaltung ist dann falsch, ohne dass irgendetwas warnt. Aktiviert setzt der Agent die zur erkannten Hardware passende Variable (CUDA_VISIBLE_DEVICES bei NVIDIA, ROCR_VISIBLE_DEVICES bei AMD; bei Apple oder ohne erkannte GPU nichts) auf genau diese Indizes. Wichtig: Der Kindprozess nummeriert danach ab 0 – bei den Karten 3 und 4 sieht er die Geräte 0 und 1. Argumente, die eine Gerätenummer nennen (--main-gpu, --tensor-split), beziehen sich ab dann auf diese Nummerierung, die GPU-Zeilen hier dagegen weiterhin auf die des Hosts.',
  runtimeSpecVisibleDevicesMode: 'Sichtbarkeit erzwingen über',
  runtimeSpecVisibleDevicesModeEnv: 'Umgebungsvariable',
  runtimeSpecVisibleDevicesModeArgs: 'Per Argument oder Config-Datei',
  runtimeSpecVisibleDevicesModeArgsHint:
    'In diesem Modus setzt der Agent keine Sichtbarkeits-Variable; die Spezifikation selbst schränkt die Karten ein. Schreiben Sie dazu einen Geräte-Platzhalter in die Argumente oder in eine Config-Datei – für llama.cpp je nach Build ${CUDA_DEVICES}, ${VULKAN_DEVICES} oder ${METAL_DEVICES}, oder das allgemeine ${DEVICES}, das mit dem Geräte-Backend der Spezifikation gerendert wird (auf einem Cluster-Head die RPC-Geräte zuerst); es wird zu den ausgewählten Karten in der angegebenen Reihenfolge expandiert (z. B. CUDA2,CUDA3). Für einen Server, der seine Kartenliste selbst nimmt (etwa Strata mit "gpu" in der Config-Datei), zählen auch ${HOST_GPU_IDS} und ${HOST_GPU_IDS_MAIN_LAST} (Host-Nummerierung). Mindestens einer dieser Platzhalter muss vorhanden sein. ${FIRST_LOCAL_DEVICE} und ${CUDA_FIRST_DEVICE}/${VULKAN_FIRST_DEVICE}/${METAL_FIRST_DEVICE} nennen nur das erste Gerät (für -mmdev) und zählen hier nicht.',
  // Runtime-Spec API Token: the MODE controls only -- the header-source
  // select + inherited-header display is below.
  runtimeSpecApiTokenMode: 'API-Token-Modus',
  runtimeSpecApiTokenModeApp: 'App-Token verwenden',
  runtimeSpecApiTokenModeSet: 'Operator setzt',
  runtimeSpecApiTokenModeRandom: 'Zufällig (vom Gateway erzeugt)',
  runtimeSpecApiTokenModeOff: 'Aus',
  runtimeSpecApiTokenAppUnsetHint:
    'Die Anwendung hat keinen API-Token hinterlegt — die Authentifizierung ist für diese Zuordnung ausgeschaltet (wie bei der Anwendung selbst).',
  runtimeSpecApiTokenLabel: 'API-Token',
  runtimeSpecApiTokenNote:
    'Leer lassen, um den gespeicherten Token zu behalten. „Token löschen“ leert ihn.',
  runtimeSpecApiTokenSetPlaceholder: 'gesetzt',
  runtimeSpecApiTokenClear: 'Token löschen',
  runtimeSpecApiTokenSetIndicator: 'Token: gesetzt',
  runtimeSpecApiTokenUnsetIndicator: 'Token: nicht gesetzt',
  runtimeSpecApiTokenRandomHint:
    'Der Gateway erzeugt und verwaltet diesen Token selbst; der Wert wird nirgendwo angezeigt und kann nur rotiert, nicht ausgelesen werden.',
  runtimeSpecApiTokenRotate: 'Neu erzeugen (rotieren)',
  runtimeSpecApiTokenRotatePending: 'Wird beim Speichern neu erzeugt',
  // Runtime-Spec API Token header source: which header carries the token
  // from the mode block above.
  runtimeSpecApiTokenHeaderSource: 'Header-Quelle',
  runtimeSpecApiTokenHeaderSourceApp: 'Von der Anwendung übernehmen',
  runtimeSpecApiTokenHeaderSourceCustom: 'Eigener Header',
  runtimeSpecApiTokenHeaderInheritedLabel: 'Übernommener Header',
  runtimeSpecApiTokenHeaderDefault: 'Authorization: Bearer (Standard)',
  runtimeSpecApiTokenHeaderLabel: 'Header-Name',
  runtimeSpecApiTokenHeaderHelp:
    'Leer = Authorization: Bearer; sonst der Header-Name (z. B. x-api-key).',
  runtimeSpecApiTokenHeaderMismatchWarning:
    'Der eigene Header muss exakt dem entsprechen, was das Backend erwartet — bei einem Backend, das nur „Authorization: Bearer“ akzeptiert, bleibt diese Zuordnung sonst effektiv unauthentifiziert.',
  // Runtime-Spec API Token operator guidance: the per-backend variable
  // table + the Args-leak warning + the structural unsupported-backend
  // note. Shown whenever the mode is not 'off'.
  runtimeSpecApiTokenBackendHint:
    'Referenziere den Token in der Modellserver-Konfiguration als „${API_TOKEN}“ — bevorzugt in Env, alternativ in Args (siehe Tabelle):',
  runtimeSpecApiTokenTableBackend: 'Backend',
  runtimeSpecApiTokenTableEnv: 'Env',
  runtimeSpecApiTokenTableArgs: 'Args',
  runtimeSpecApiTokenTableClient: 'Client-Header',
  runtimeSpecApiTokenArgsReadableMark: '⚠ auslesbar',
  runtimeSpecApiTokenRowVllmBackend: 'vLLM',
  runtimeSpecApiTokenRowVllmEnv: 'VLLM_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowVllmArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowVllmClient: 'Authorization: Bearer',
  runtimeSpecApiTokenRowLlamaCppBackend: 'llama.cpp (`llama-server`)',
  runtimeSpecApiTokenRowLlamaCppEnv: 'LLAMA_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowLlamaCppArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowLlamaCppClient: 'Authorization: Bearer (oder X-Api-Key)',
  runtimeSpecApiTokenRowTgiBackend: 'TGI (HF)',
  runtimeSpecApiTokenRowTgiEnv: 'API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowTgiArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowTgiClient: 'Authorization: Bearer',
  runtimeSpecApiTokenRowStrataBackend: 'Strata (`strata serve`)',
  runtimeSpecApiTokenRowStrataEnv: 'STRATA_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowStrataArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowStrataClient: 'Authorization: Bearer (oder x-api-key)',
  runtimeSpecApiTokenArgsLeakWarning:
    'Der Token steht damit als Klartext in der Prozessliste (ps aux, /proc/<pid>/cmdline) und unter Umständen in den Startprotokollen des Modellservers selbst — verwende stattdessen die Umgebungsvariable (Env).',
  runtimeSpecApiTokenBackendBanner:
    'Nicht jeder Modellserver erzwingt einen eingehenden Token: Ollama hat keine native Authentifizierung, LM Studio nur einen GUI-Schalter, llama-swap nur „apiKeys“ in seiner YAML. Für diese Backends sichert dieser Token nichts — stelle sicher, dass dein Modellserver den Token tatsächlich prüft.',
  runtimeSpecApiTokenBackendBannerOllamaHint:
    'Diese Spec startet vermutlich Ollama (laut Programmpfad) — siehe Hinweis oben.',
  runtimeSpecApiTokenBackendBannerLlamaSwapHint:
    'Diese Spec startet vermutlich llama-swap (laut Programmpfad) — siehe Hinweis oben.',
  runtimeSpecVramMeasured: 'Gemessenes VRAM (vom Agenten)',
  runtimeSpecRamMeasured: 'Gemessenes RAM (vom Agenten)',
  // Die dritte Zahl in einer GPU-Zeile, und die einzige, die dieses Formular
  // nur ANBIETET: die VRAM-Messung des Benchmarks. „Übernehmen“ füllt damit
  // Ihr Schätzfeld, schreibt aber nichts – gespeichert wird erst mit
  // „Speichern“.
  runtimeSpecVramBenchmark: 'Benchmark-Messung (MB)',
  runtimeSpecVramApply: 'Übernehmen',
  runtimeSpecVramApplyHint:
    '„Übernehmen“ füllt nur das Feld „VRAM (MB)“ dieser Zeile; gespeichert wird die Zahl erst mit „Speichern“. Drei Zahlen mit drei Bedeutungen: Ihre Schätzung (editierbar, gehört Ihnen), die Messung des Agenten (nur lesbar, gehört dem Agenten) und die Messung des Benchmarks (nur lesbar, gehört dem Lauf).',
  runtimeSpecVramBenchmarkFrom: 'Messung vom',
  runtimeSpecVramBenchmarkSourceDelta: 'Differenz vor/nach dem Laden',
  runtimeSpecVramBenchmarkSourceMeasured: 'Per-Prozess-Messung des Agenten während des Laufs',
  // Was der Vergleich der beim Lauf aufgezeichneten Karten-Kennung mit der
  // Karte ergeben hat, die jetzt auf diesem Index sitzt. Nie ein blankes
  // „geprüft“: „nicht prüfbar“ ist keine bestandene Prüfung, und Name +
  // Gesamtgröße unterscheiden zwei identische Karten nicht.
  runtimeSpecVramCardVerifiedUuid: 'Karte per UUID als dieselbe bestätigt.',
  runtimeSpecVramCardVerifiedNameTotal:
    'Karte nur per Name und Gesamtgröße bestätigt: zwei identische Karten sind so nicht unterscheidbar.',
  runtimeSpecVramCardUnverifiable:
    'Nicht prüfbar, ob das noch dieselbe Karte ist: der Lauf hat keine Kennung aufgezeichnet, oder dieser Server hat für diesen Index gerade keine Hardware gemeldet. Die Zahl gilt damit für den GPU-Index – nicht für eine nachgewiesene Karte.',
  runtimeSpecVramCardDrift:
    'Die Karte auf diesem GPU-Index ist nicht die gemessene: die Nummerierung hat sich seit der Messung verändert (Treiber-Update oder Hardware-Tausch). Die Zahl wird deshalb nicht angeboten – messen Sie erneut.',
  runtimeSpecGpuIndex: 'GPU-Index',
  runtimeSpecGpuPick: 'Gemeldete GPU',
  runtimeSpecGpuPickPlaceholder: 'Karte auswählen …',
  runtimeSpecGpuNoTelemetry:
    'Dieser Server hat noch keine GPUs gemeldet – GPU-Index bitte manuell eintragen.',
  runtimeSpecGpuAdd: 'GPU hinzufügen',
  runtimeSpecGpuRemove: 'Entfernen',
  runtimeSpecAgentTooOldArgs:
    'Der verbundene Agent kann den Geräte-Platzhalter nicht auflösen (benötigt Version 0.4.0 oder neuer) – der Prozess würde nicht starten.',
  runtimeSpecAgentTooOldOrder:
    'Die gewählte GPU-Reihenfolge wird ignoriert, bis der Agent auf Version 0.4.0 oder neuer aktualisiert ist.',
  runtimeSpecMetalNonMacos:
    '${METAL_DEVICES} funktioniert nur auf einem macOS-Host; der verbundene Agent läuft auf einem anderen Betriebssystem.',
  runtimeSpecEnvHint:
    'Secrets nicht direkt eintragen – mit ${AGENT_ENV:NAME} aus der Umgebung des Agenten auflösen; ${PORT} wird durch den zugewiesenen Port ersetzt, ${MODEL} durch den Anwendungs-Modellnamen dieser Zuordnung. ${DEVICES}, ${FIRST_LOCAL_DEVICE} und ${CUDA_FIRST_DEVICE}/${VULKAN_FIRST_DEVICE}/${METAL_FIRST_DEVICE} nennen die GPU-Zeilen als Gerätenamen; ${RPC_SERVERS} und ${RPC_DEVICES} gibt es nur auf einem Cluster-Head. ${HOST_GPU_IDS_MAIN_LAST} nennt die Kartennummern des Hosts in deklarierter Reihenfolge, die zuerst eingetragene Karte (Hauptkarte) steht zuletzt. Platzhalter gelten auch in den Argumenten. PATH, HOME, USERPROFILE, LOCALAPPDATA, SYSTEMROOT, WINDIR und ${AGENT_ENV:OP_AGENT_*} sind reserviert.',
  runtimeSpecEnvReserved:
    'PATH, HOME, USERPROFILE, LOCALAPPDATA, SYSTEMROOT, WINDIR (in jeder Schreibweise) und Verweise auf ${AGENT_ENV:OP_AGENT_*} sind reserviert und können hier nicht verwendet werden.',
  runtimeSpecPlaceholderInvalid:
    'Ungültiger Platzhalter (gemeint ist vermutlich ${PORT} oder ${AGENT_ENV:NAME})',
  runtimeSpecConfigFiles: 'Konfigurationsdateien',
  runtimeSpecConfigFilesHint:
    'Der Agent schreibt diese Dateien vor jedem Start in ein eigenes Verzeichnis dieser Spezifikation; ${CONFIG_DIR} liefert den Pfad dazu (in Argumenten, Umgebung und Dateiinhalt). ${PORT} und ${MODEL} werden auch im Inhalt ersetzt. Keine Secrets eintragen – die Dateien liegen unverschlüsselt auf dem Zielsystem; ${API_TOKEN} und ${AGENT_ENV:NAME} sind hier nicht erlaubt. Höchstens 16 Dateien zu je 64 KiB.',
  runtimeSpecConfigFileName: 'Dateiname',
  runtimeSpecConfigFileNamePlaceholder: 'z. B. models.ini',
  runtimeSpecConfigFileContent: 'Inhalt',
  runtimeSpecConfigFileAdd: 'Datei hinzufügen',
  runtimeSpecConfigFileRemove: 'Datei entfernen',
  strataImportOpen: 'Run-Konfiguration importieren',
  strataImportHint:
    'Fügen Sie die JSON-Datei ein, die `strata launch` geschrieben hat (%LOCALAPPDATA%\\Strata\\launch\\<name>.json). Sie wird zur Konfigurationsdatei strata.json; GPU-Reihenfolge, Startup-Timeout und Modellname werden vorgeschlagen.',
  strataImportLabel: 'Run-Konfiguration (JSON)',
  strataImportApply: 'Importieren',
  strataImportCancel: 'Abbrechen',
  strataImportErrorInvalidJson: 'Das ist kein gültiges JSON-Objekt.',
  strataImportErrorMissingExe: 'Das Feld "exe" fehlt.',
  strataImportErrorMissingArgs: 'Das Feld "args" fehlt oder ist keine Liste.',
  strataImportWarnLayerSplit:
    'layer_split ist positionsabhängig: Eine andere GPU-Reihenfolge ändert seine Bedeutung.',
  strataImportWarnApiKey:
    'api_key wurde nicht übernommen: Der Schlüssel gehört in das Token der Spec, nicht in die Datei.',
  strataImportWarnLogFilesCapped:
    'Mehr als 4 Replikate: Nur die Logs der ersten 4 wurden als Log-Dateien eingetragen.',
  strataImportWarnEngineLogNeedsAgent:
    'Der Agent dieses Servers meldet „runtime_log_files“ nicht: „log“ bleibt wie im Run-Config, und es wird keine Log-Datei eingetragen. Das Engine-Log kann angezeigt werden, sobald der Agent Version 0.26.0 oder neuer hat; dann den Import wiederholen.',
  strataImportDone: 'Importiert: strata.json, GPU-Reihenfolge und Startup-Timeout wurden gesetzt.',
  strataImportTooLarge: 'Die importierte Datei überschreitet das Limit von 64 KiB.',
  strataImportNoFreeSlot: 'Es ist kein Platz für eine weitere Konfigurationsdatei (Maximum 16).',
  runtimeSpecConfigFileNameBlank: 'Der Dateiname fehlt.',
  runtimeSpecConfigFileNameInvalid: String.raw`Der Name muss ein einzelner Dateiname sein: keine Pfadtrenner (/ \), kein „.“ oder „..“, kein Doppelpunkt, keine Steuerzeichen.`,
  runtimeSpecConfigFileNameDuplicate:
    'Dateinamen müssen eindeutig sein; Groß- und Kleinschreibung wird nicht unterschieden.',
  runtimeSpecConfigFileTooLarge: 'Die Datei ist größer als 64 KiB.',
  runtimeSpecConfigFileSecretPlaceholder:
    'Der Inhalt darf weder ${API_TOKEN} noch ${AGENT_ENV:…} enthalten – die Datei wird unverschlüsselt geschrieben. Secrets über Umgebung oder Argumente übergeben.',
  runtimeSpecAgentNoConfigFiles:
    'Der verbundene Agent meldet „runtime_config_files“ nicht (benötigt Version 0.10.0 oder neuer): Er schreibt diese Dateien nicht, und ${CONFIG_DIR} wird nicht ersetzt.',
  runtimeSpecLogFiles: 'Log-Dateien',
  runtimeSpecLogFilesHint:
    'Der Agent liest diese Dateien mit und zeigt sie im Log-Dialog als eigene Reiter. Der Pfad beginnt mit ${CONFIG_DIR}/… (das Verzeichnis dieser Spezifikation; ${CONFIG_DIR} wird in Konfigurationsdateien unter Windows mit / geschrieben) oder ist absolut; außerhalb von ${CONFIG_DIR} muss der Agent das Verzeichnis lokal freigeben. Erlaubt sind die nicht geheimen Platzhalter wie ${PORT} und ${MODEL}; ${API_TOKEN} und ${AGENT_ENV:NAME} sind hier nicht erlaubt. Höchstens 4 Dateien.',
  runtimeSpecLogFileName: 'Name des Log-Streams',
  runtimeSpecLogFileNamePlaceholder: 'z. B. server',
  runtimeSpecLogFilePath: 'Pfad der Log-Datei',
  runtimeSpecLogFilePathPlaceholder: 'z. B. ${CONFIG_DIR}/server.log',
  runtimeSpecLogFileAdd: 'Log-Datei hinzufügen',
  runtimeSpecLogFileRemove: 'Log-Datei entfernen',
  runtimeSpecLogFileNameBlank: 'Der Name fehlt.',
  runtimeSpecLogFileNameInvalid:
    'Der Name darf 1 bis 32 Zeichen haben: Buchstaben, Ziffern, „.“, „_“ und „-“.',
  runtimeSpecLogFileNameReserved: '„process“ ist für die Prozessausgabe reserviert.',
  runtimeSpecLogFileNameDuplicate:
    'Namen müssen eindeutig sein; Groß- und Kleinschreibung wird nicht unterschieden.',
  runtimeSpecLogFilePathBlank: 'Der Pfad fehlt.',
  runtimeSpecLogFilePathTooLong: 'Der Pfad ist länger als 1024 Bytes.',
  runtimeSpecLogFilePathControl: 'Der Pfad darf keine Steuerzeichen enthalten.',
  runtimeSpecLogFilePathSecret:
    'Der Pfad darf weder ${API_TOKEN} noch ${AGENT_ENV:…} enthalten – er wird unverschlüsselt übertragen und angezeigt.',
  runtimeSpecLogFilePathNotAbsolute:
    'Der Pfad muss absolut sein oder mit ${CONFIG_DIR} und einem Pfadtrenner beginnen.',
  runtimeSpecLogFilePathIsConfigFile:
    'Der Pfad ist eine der Konfigurationsdateien dieser Spezifikation in ${CONFIG_DIR}: Der Agent entfernt eine Log-Datei dort vor dem Start und würde die Konfigurationsdatei löschen. Wählen Sie einen anderen Dateinamen.',
  runtimeSpecAgentNoLogFiles:
    'Der verbundene Agent meldet „runtime_log_files“ nicht (benötigt Version 0.26.0 oder neuer): Er liest diese Log-Dateien nicht mit. Speichern ist trotzdem möglich.',
  runtimeSpecArgsHint:
    'Ein Argument pro Zeile – Leerzeichen trennen hier nichts. Ein Schalter und sein Wert sind zwei Zeilen; ein Pfad mit Leerzeichen bleibt eine. Den Port nicht fest eintragen: Bei Listen-Port 0 vergibt ihn der Agent, ${PORT} setzt ihn ein.',
  runtimeSpecArgsExample: '--port\n${PORT}\n-m\nC:\\Program Files\\models\\Qwen3-27B-Q4.gguf',
  runtimeSpecArgsExampleSdcpp:
    '--listen-port\n${PORT}\n--diffusion-model\n/srv/models/flux1-dev.safetensors\n--vae\n/srv/models/ae.safetensors\n--clip_l\n/srv/models/clip_l.safetensors\n--t5xxl\n/srv/models/t5xxl_fp16.safetensors',
  runtimeSpecTypeStableDiffusionCppNote:
    'sd-server lauscht auf --listen-port (Standard 1234), nicht auf --port. Gewichte sind wörtliche Dateipfade – ${MODEL} ist ein Modellname, kein Pfad. Der Health-Pfad ist standardmäßig /v1/models, weil der Server /health mit 404 beantwortet. Unter „API-Varianten“ hier nur „openai_images (Bilderzeugung)“ ankreuzen und openai sowie anthropic abwählen; an der übergeordneten server_agent-Anwendung muss „openai_images (Bilderzeugung)“ ebenfalls angekreuzt sein.',
  runtimeSpecTypeAudioCppNote:
    'audiocpp_server liefert nur Sprachsynthese. Unter „API-Varianten“ hier nur „openai_audio (Sprachsynthese)“ ankreuzen und openai sowie anthropic abwählen; an der übergeordneten server_agent-Anwendung muss „openai_audio (Sprachsynthese)“ ebenfalls angekreuzt sein.',
  runtimeSpecTypeVllmSrNote:
    'vllm-srun startet vLLM Semantic Router als Worker. Startvorlage: serve ${MODEL} --device cuda:0 --host 127.0.0.1 --port ${PORT} (Gerät 0, weil die GPU durch die sichtbaren Geräte neu zugeordnet wird). vllm-srun aus einem Checkout des festgelegten Commits (vllm-project/semantic-router@4ec449f358ce7805228fb341bdc55ea5211707fd) installieren (pip install ./src/model-runtime) und dessen venv in runtime_allow_binary_dirs aufnehmen. Der erste Start lädt das Modell herunter – den Start-Timeout entsprechend erhöhen. Der Worker hat keine Authentifizierung und muss auf Loopback bleiben. Das Portal warnt, wenn der Worker eine api_version mit einer anderen als der unterstützten Hauptversion meldet. Unter „API-Varianten“ hier nur „decisions“ ankreuzen; an der übergeordneten server_agent-Anwendung muss „decisions“ ebenfalls angekreuzt sein. Decisions-Durchreichen wird nicht angeboten.',
  runtimeSpecTypeSglangNote:
    'SGLang bedient Chat über /v1/chat/completions. Startvorlage: serve ${MODEL} --host 127.0.0.1 --port ${PORT} --enable-metrics. Auf einer geteilten Karte --mem-fraction-static setzen, denn der automatische Standard belegt den Großteil des Speichers. Mit --api-key bleiben /health und /metrics offen, /v1/models verlangt dann aber den Schlüssel, sodass die Kontextabfrage nichts liest. Chat-Bilder nimmt das Gateway nur als data:-, http://- oder https://-URL an, einen Pfad auf dem Modell-Host lehnt es ab. Steht Codex (Responses-API) oder Claude Code (Anthropic Messages) auf „Durchreichen“, prüft das Gateway diese Anfragen (/v1/responses, /v1/messages) nicht; mit „Umwandlung“ gilt die Prüfung auch für sie. Unter Windows im WSL-Ausführungsmodus starten. Bei einer reinen Wheel-Installation (uv-venv ohne CUDA-Toolkit) in env CUDA_HOME=<venv>/lib/python3.12/site-packages/nvidia/cu13 und LIBRARY_PATH=/usr/lib/wsl/lib setzen, build-essential und ninja-build in der Distribution installieren (PATH ist reserviert, das ninja der venv wird nicht gefunden) und die CUDA-Hinweise aus sgl-project/sglang#49209 befolgen. env-Werte expandiert keine Shell: absolute Pfade angeben.',
  runtimeSpecTypeSglangOmniNote:
    'sglang-omni bedient Chat, Sprachsynthese und Transkription. Startvorlage: serve --model-path ${MODEL} --model-name ${MODEL} --host 127.0.0.1 --port ${PORT}. --host 127.0.0.1 beibehalten: sglang-omni prüft keine Anmeldung und lauscht standardmäßig auf 0.0.0.0. Sprache und Transkription brauchen manuelle Fähigkeitsurteile, und an der übergeordneten server_agent-Anwendung muss „openai_audio (Sprachsynthese)“ ebenfalls angekreuzt sein. Stimmreferenzen und Chat-Bilder werden nur inline als data:-URL angenommen, eine Bildbearbeitung nur mit hochgeladener Quelldatei. Audio im Chat (input_audio, modalities/audio) reicht das Gateway nicht weiter: Den Chat von sglang-omni erreichen nur Text und Inline-Bilder. Für /v1/realtime --enable-realtime anhängen und das Fähigkeitsurteil „realtime“ auf Ja setzen. Unter Windows im WSL-Ausführungsmodus starten. Bei einer reinen Wheel-Installation (uv-venv ohne CUDA-Toolkit) in env CUDA_HOME=<venv>/lib/python3.12/site-packages/nvidia/cu13 und LIBRARY_PATH=/usr/lib/wsl/lib setzen, build-essential und ninja-build in der Distribution installieren (PATH ist reserviert, das ninja der venv wird nicht gefunden) und die CUDA-Hinweise aus sgl-project/sglang#49209 befolgen. env-Werte expandiert keine Shell: absolute Pfade angeben.',
  runtimeSpecTypeStrataNote:
    'Strata (`strata serve`) bedient Chat über die OpenAI- und die Anthropic-API. Bei einer neuen Spezifikation setzt diese Auswahl die Startvorlage ein: serve --config ${CONFIG_DIR}/strata.json --host 127.0.0.1 --port ${PORT} --output jsonl --shutdown-timeout 3, dazu STRATA_API_KEY=${API_TOKEN} in env. --host 127.0.0.1 beibehalten: Der Agent erreicht den Server über Loopback. Als Programm den absoluten Pfad von strata.cmd eintragen (C:\\Users\\<user>\\AppData\\Local\\Strata\\terminal\\current\\bin\\strata.cmd) und ihn auf dem Agent in runtime_allowed_binaries aufnehmen. Die Laufkonfiguration als Konfigurationsdatei strata.json hinterlegen, ohne api_key – der Schlüssel kommt aus env. Der Import schreibt die Kartenliste als "gpu": "${HOST_GPU_IDS_MAIN_LAST}" in strata.json (strata serve hat kein --gpu). Sichtbare Geräte ausgeschaltet lassen: gpu erwartet die Kartennummern des Hosts, die Hauptkarte zuletzt. Der Start-Timeout beträgt 960 s und liegt damit über der Zeit, die Strata selbst auf die Engine wartet (900 s); den Timeout der übergeordneten server_agent-Anwendung auf mindestens 960000 ms setzen, sonst warnt das Portal, dass ein Kaltstart abgebrochen wird. Chat-Bilder nimmt das Gateway nur als data:-, http://- oder https://-URL an.',
  runtimeSpecArgsCommandLine:
    'Diese Zeile enthält mehrere Schalter und sieht damit aus wie eine komplette Kommandozeile. Hier ist jede Zeile genau ein Argument – so eingefügt wird das Ganze als ein einziges Argument übergeben und vom Programm abgelehnt. Bitte auf je eine Zeile pro Schalter und pro Wert aufteilen',
  runtimeSpecArgsHardcodedPort:
    'Der Listen-Port steht auf 0, der Agent vergibt den Port also selbst und prüft genau diesen. Ein fest eingetragener Port lässt den Prozess woanders lauschen, der Health-Check schlägt fehl und der Start wird als fehlgeschlagen verbucht. Statt der Zahl ${PORT} eintragen – oder den Listen-Port oben auf diesen Wert setzen',
  runtimeSpecArgsEdgeWhitespace:
    'Diese Zeilen beginnen oder enden mit einem Leerzeichen. Im Feld ist das unsichtbar, im Wert steht es trotzdem: Ein Dateiname endet dann auf ein Leerzeichen, die Datei wird nicht gefunden, und die Meldung sieht genauso aus, als fehle sie. Wenn das Leerzeichen gewollt ist, bitte so lassen – sonst entfernen. Unten mit · (Leerzeichen) und → (Tabulator) markiert:',
  runtimeSpecArgsBlankLine:
    'Diese Zeilen bestehen nur aus Leerzeichen. Sie werden nicht übersprungen, sondern unverändert als Argument übergeben – als Argument aus Leerzeichen. Wenn das gewollt ist, bitte so lassen – sonst die Zeile leeren oder löschen. Unten mit · (Leerzeichen) und → (Tabulator) markiert:',
  runtimeSpecPartialFailure:
    'Die Modell-Zuordnung wurde gespeichert, die Spezifikation jedoch nicht',
  runtimeSpecFlavorsRequired:
    'Mindestens eine API-Variante muss ausgewählt sein. Ohne Auswahl würde die Startkonfiguration als openai + anthropic gespeichert.',
  // The launch-spec form's hints under the flavor controls: they say in the
  // form what RuntimeWarnings reports once the spec is saved.
  runtimeSpecFlavorsNotOnApplicationHint:
    'Die Anwendung deklariert mindestens eine angehakte API-Variante nicht. Eine solche Variante hat für diese Startkonfiguration keine Wirkung, solange sie bei der Anwendung fehlt.',
  runtimeSpecTextFlavorsOnStableDiffusionHint:
    'sd-server hat keinen Chat-Endpunkt. Für eine stable-diffusion.cpp-Startkonfiguration nur „openai_images (Bilderzeugung)“ anhaken.',
  runtimeAreaPlaceholder: 'Dieser Bereich wird in einem folgenden Ausbauschritt ergänzt.',
  runtimeStatusUnknown: 'Unbekannt',
  // Task 22: Live-Status, Admin-Übersteuerungen, Datei-Modus (schreibgeschützt).
  runtimeStreamConnecting: 'Live-Datenstrom wird verbunden…',
  runtimeStreamOpen: 'Live-Datenstrom verbunden',
  runtimeStreamOffline: 'Live-Datenstrom unterbrochen',
  runtimeStreamError:
    'Live-Datenstrom unterbrochen — diese Anzeige kann veraltet sein. Es ist nicht bekannt, welche Prozesse gerade laufen.',
  runtimeStatusEmpty: 'Der Agent meldet aktuell keinen verwalteten Modellprozess.',
  runtimeStatusSince: 'Seit',
  runtimeStatusInstance: 'Instanz',
  runtimeInstancesSummary: (running: number, min: number, max: number | null) =>
    `${running} ${running === 1 ? 'läuft' : 'laufen'} · min ${min} · max ${max ?? '∞'}`,
  runtimeStatusPid: 'PID',
  runtimeStatusPort: 'Port',
  runtimeStatusInFlight: 'Laufende Anfragen',
  runtimeStatusRestarts: 'Neustarts',
  runtimeLastErrorAt: 'Zeitpunkt',
  runtimeLastErrorExitCode: 'Exit-Code',
  runtimeLastErrorFailures: 'Fehlversuche',
  runtimeLastErrorStderr: 'stderr (Auszug)',
  runtimeLastErrorLogFile: (name: string) => `Log-Datei „${name}“ (Auszug)`,
  runtimeRestart: 'Neu starten',
  // Task 22, Fix-Runde 2 (N-Accepted): der Hover-Grund fuer eine
  // ausgegraute Aktion. Nach einem erfolgreichen Neustart ist genau dieser
  // Zustand der Ruhezustand der Zeile, also begegnet er jedem Betreiber.
  runtimeRestartUnavailable:
    'Neu starten ist in diesem Zustand nicht möglich: Es läuft kein Prozess, der gestoppt werden könnte, und der Agent würde niemals „gestoppt“ melden — der Neustart würde in eine Zeitüberschreitung laufen und die Übersteuerung „Stopp erzwingen“ zurücklassen. Stattdessen „Starten“ verwenden.',
  // Neu starten ist auch gesperrt, wenn die Zeile selbst neu gestartet werden
  // könnte, eine andere Instanz desselben Modells aber in einem Zustand ruht,
  // aus dem der Agent sie nie „gestoppt“ melden würde.
  runtimeRestartUnavailableInstance:
    'Neu starten ist gerade nicht möglich: Eine andere Instanz dieses Modells wartet oder wurde abgelehnt („Wartet auf VRAM“ oder „Nicht zulässig“). Sie hat keinen Prozess, der gestoppt werden könnte, und der Agent würde sie niemals „gestoppt“ melden — der Neustart würde in eine Zeitüberschreitung laufen und die Übersteuerung „Stopp erzwingen“ zurücklassen.',
  runtimeRestartStopping: 'Neustart: wird gestoppt…',
  runtimeRestartClearing: 'Neustart: Übersteuerung wird aufgehoben…',
  runtimeRestartTimeout:
    'Neustart-Zeitüberschreitung: Der Prozess hat sich nicht innerhalb der Wartezeit gestoppt. Die Übersteuerung „Stopp erzwingen“ ist weiterhin aktiv und muss von Hand aufgehoben werden.',
  runtimeRestartVanished:
    'Neustart abgebrochen: Der Prozess wird nicht mehr gemeldet (Spezifikation gelöscht?). Die Übersteuerung „Stopp erzwingen“ wurde nicht aufgehoben — im Reiter „Runtime-Spezifikationen“ prüfen und dort von Hand aufheben, falls die Spezifikation noch existiert.',
  // Task 22, Fix-Runde 1.
  runtimeRestartClearTimeout:
    'Neustart: Das Aufheben der Übersteuerung wurde nicht innerhalb der Zeitgrenze abgeschlossen. „Stopp erzwingen“ kann weiterhin aktiv sein — im Reiter „Runtime-Spezifikationen“ prüfen und dort von Hand aufheben.',
  runtimeWriteTimeout:
    'Die Anfrage wurde nicht innerhalb der Zeitgrenze abgeschlossen. Ob die Übersteuerung übernommen wurde, ist unbekannt — die Seite neu laden, um den aktuellen Stand zu sehen.',
  runtimeModeUnknown:
    'Der Betriebsmodus dieses Servers konnte nicht ermittelt werden (die Abfrage ist fehlgeschlagen). Solange das so ist, bleibt dieser Bildschirm vollständig schreibgeschützt — es ist unbekannt, ob Änderungen hier überhaupt wirksam würden.',
  runtimeModeUnknownShort: 'Nicht verfügbar, solange der Betriebsmodus unbekannt ist.',
  // Task 22b (Batch C, C1): die drei uebrigen Ressourcen dieses Bildschirms
  // hatten fuer eine fehlgeschlagene Abfrage keinen eigenen Zustand -- sie
  // meldeten dauerhaft „Laden…“. Jede Meldung nennt die Folge, nicht nur den
  // Fehler: alle drei Schreibvorgaenge ersetzen die VOLLSTAENDIGE Liste.
  runtimeMappingsUnavailable:
    'Die Modell-Zuordnungen dieser Anwendung konnten nicht geladen werden. Solange das so ist, lässt sich kein gemeldeter Prozess einem Modell zuordnen, und im Reiter „Live-Status“ stehen keine Übersteuerungen zur Verfügung.',
  runtimeCoresidencyUnavailable:
    'Die Co-Residency-Regeln konnten nicht geladen werden. Der Editor bleibt deshalb ausgeblendet: Eine Änderung schreibt das vollständige Dokument (Modus und alle Paare), und aus einem nicht geladenen würde sie bereits gespeicherte Paare löschen.',
  runtimeBudgetsUnavailable:
    'Die GPU-Budgets konnten nicht geladen werden. Das Formular bleibt deshalb ausgeblendet: Speichern schreibt die vollständige Budgetliste, und aus einer nicht geladenen Liste würde es bereits gespeicherte Budgets löschen.',
  runtimeWarningsUnavailable:
    'Die Hinweise zu dieser Anwendung konnten nicht geladen werden. „Keine Hinweise“ ist hier deshalb keine Aussage.',
  // Task 22b (Batch C, Fix-Runde 1, C4/M7): eine fehlgeschlagene AKTUALISIERUNG
  // ist eine andere Tatsache als eine fehlgeschlagene Erstabfrage -- die zuvor
  // geladenen Daten sind weiterhin vorhanden. Die Texte oben behaupteten in
  // diesem Fall, es sei nichts geladen und nichts möglich; beides war falsch.
  runtimeMappingsStale:
    'Die Modell-Zuordnungen konnten nicht aktualisiert werden. Angezeigt wird — und zugeordnet wird gegen — die zuletzt geladene Liste; sie kann veraltet sein.',
  runtimeCoresidencyStale:
    'Die Co-Residency-Regeln konnten nicht aktualisiert werden. Der Editor bleibt deshalb ausgeblendet: Eine Änderung schreibt das vollständige Dokument (Modus und alle Paare), und das zuletzt geladene ist möglicherweise nicht mehr aktuell.',
  runtimeBudgetsStale:
    'Die GPU-Budgets konnten nicht aktualisiert werden. Das Formular bleibt deshalb ausgeblendet: Speichern schreibt die vollständige Budgetliste, und die zuletzt geladene ist möglicherweise nicht mehr aktuell.',
  runtimeWarningsStale:
    'Die Hinweise konnten nicht aktualisiert werden. Angezeigt wird der zuletzt geladene Stand.',
  // Task 22b (Batch C, C5): das Backend weist einen doppelten GPU-Index ab,
  // ohne zu sagen, welcher es ist -- hier wird er benannt, vor dem Schreiben.
  runtimeGpuIndexDuplicate: 'Ein GPU-Index ist mehrfach vergeben',
  runtimeStatusUpstream: 'Vom Agenten gemeldet',
  runtimeStatusNameMismatch:
    'Der Agent meldet einen anderen Modellnamen als die Gateway-Zuordnung.',
  runtimeStatusUnresolvedShort: 'Nicht zuordenbar',
  runtimeStatusUnresolved:
    'Dieser Prozess lässt sich keiner Modell-Zuordnung dieser Anwendung zuordnen (der Datenstrom gilt für den ganzen Server, die Zuordnungen nur für diese Anwendung). Deshalb sind hier keine Übersteuerungen möglich.',
  runtimeAgentNeverReported:
    'Für diesen Server sind Runtime-Spezifikationen konfiguriert, aber es liegt noch keine Agent-Telemetrie vor: Der Agent hat sich noch nie gemeldet. Die Spezifikationen bleiben wirkungslos, bis der Agent auf diesem Server installiert und verbunden ist.',
  // "laden", nicht "auswerten": derselbe Satz führt inzwischen auch die
  // Codes an, die vor dem Auswerten entstehen (Datei fehlt, Datei nicht
  // lesbar). Der Feldname auf der Leitung bleibt `parse_error`.
  runtimeParseError: 'Der Agent konnte seine lokale Konfigurationsdatei nicht laden.',
  runtimeParseErrorJsonSyntax: 'Die Datei ist kein gültiges JSON.',
  runtimeParseErrorDuplicateSpecId: 'Zwei Einträge in der Datei haben dieselbe Spec-ID.',
  runtimeParseErrorInvalidConfigFileName:
    'Ein Eintrag enthält in „config_files“ einen ungültigen oder doppelten Namen – nötig ist je Spezifikation ein eindeutiger, einzelner Dateiname ohne Pfad.',
  runtimeParseErrorInvalidLogFiles:
    'Ein Eintrag enthält in „log_files“ einen ungültigen, doppelten oder reservierten Namen oder einen unzulässigen Pfad.',
  runtimeParseErrorFileMissing: 'Am konfigurierten Pfad liegt keine Datei.',
  runtimeParseErrorReadFailed:
    'Die Datei ist vorhanden, ließ sich aber nicht lesen — Eigentümer und Berechtigungen prüfen.',
  runtimeParseErrorUnknown: 'Der Grund wurde nicht übermittelt.',
  runtimeConfigUnavailable: 'Die gemeldete Konfiguration ist deshalb nicht verfügbar.',
  runtimeConfigUnrecognised:
    'Teile der gemeldeten Konfiguration haben ein unbekanntes Format und werden nicht angezeigt.',
  runtimeFeatureMismatch:
    'Für diesen Server sind Runtime-Spezifikationen konfiguriert, aber der Agent meldet die Funktion „runtime_manager“ nicht. Die Spezifikationen bleiben wirkungslos, bis der Agent aktualisiert wird.',
  // T3, Live-Protokoll eines verwalteten Modellprozesses. Jede Meldung sagt,
  // WARUM das Fenster leer ist -- ein unerklaert leeres Fenster ist von „dieses
  // Modell gibt nichts aus“ nicht zu unterscheiden, und genau das ist die
  // Frage, die der Betreiber hier beantworten will.
  runtimeLogs: 'Protokoll',
  runtimeLogsTitle: 'Prozessausgabe',
  // #340: every instance of a spec writes into its one log buffer; "Gesamt"
  // shows it with every line's instance prefixed, each instance's tab only
  // that instance's lines.
  runtimeLogsAllInstances:
    'Der Reiter „Gesamt“ zeigt die Ausgabe aller Instanzen dieser Startvorgabe: Jede Zeile beginnt mit [#k], wobei k die Nummer ihrer Instanz ist. Der Reiter einer Instanz zeigt nur deren Ausgabe, ohne Präfix. Fehlende Ausgabe wird in jedem Reiter gemeldet, weil sie keiner Instanz zugeordnet werden kann.',
  runtimeLogsTabsLabel: 'Instanzen',
  runtimeLogsTabAll: 'Gesamt',
  runtimeLogsTabInstance: (k: number) => `Instanz ${k}`,
  runtimeLogsInstanceEmpty: (k: number) =>
    `Von Instanz ${k} enthält der vorgehaltene Verlauf noch keine Ausgabe: Sie hat seit Beginn des vorgehaltenen Verlaufs nichts geschrieben, oder ihre Ausgabe wird nicht mehr vorgehalten. Neue Ausgabe erscheint hier, sobald sie eintrifft.`,
  runtimeLogsIntro:
    'Standardausgabe und Standardfehlerausgabe des Modellprozesses – bei mehreren Instanzen die jeder Instanz –, so wie sie geschrieben wurden. Der Agent hält sie im Arbeitsspeicher vor (auch über einen Absturz hinaus) und überträgt sie nur, solange dieses Fenster offen ist. Nichts davon wird gespeichert — weder auf der Festplatte noch in der Datenbank.',
  runtimeLogsWaiting: 'Verbindung wird aufgebaut…',
  runtimeLogsEmptyBuffer:
    'Der Agent hat für dieses Modell nichts vorgehalten. Das ist keine Aussage darüber, ob der Prozess etwas ausgegeben hat: Der Puffer liegt ausschließlich im Arbeitsspeicher des Agenten und geht bei einem Neustart des Agenten verloren.',
  runtimeLogsUnsupported:
    'Der Agent dieses Servers meldet die Funktion „runtime_logs“ nicht. Er wird die Anfrage nie beantworten — dieses Fenster bliebe dauerhaft leer. Den Agenten aktualisieren.',
  runtimeLogsOffline:
    'Zu diesem Server besteht derzeit keine Live-Verbindung, über die eine Übertragung angefordert werden könnte. Mögliche Gründe: Der Agent läuft nicht, er ist nicht erreichbar, oder er ist auf die Übertragungsart „post“ eingestellt — die hat keine Gegenrichtung vom Gateway zum Agenten.',
  runtimeLogsDisconnected:
    'Die Verbindung zum Datenstrom wurde unterbrochen. Es wird erneut verbunden; danach wird der vorgehaltene Verlauf neu geladen.',
  runtimeLogsProcessStarted: (pid: number) => `Prozess gestartet (PID ${pid})`,
  runtimeLogsProcessExited: (code: number) => `Prozess beendet (Exit-Code ${code})`,
  runtimeLogsDropped: (bytes: number) => `[${bytes} Byte Ausgabe fehlen hier]`,
  runtimeLogsTrimmed: (bytes: number) =>
    `Ältere Ausgabe wird in dieser Ansicht nicht mehr angezeigt (${bytes} Byte). Das Fenster erneut öffnen, um den vom Agenten vorgehaltenen Verlauf wieder vollständig zu laden.`,
  runtimeLogsProcessStartFailed: 'Prozess nicht gestartet',
  // #430: die Quellen-Zeile und die Marker und Zustände einer deklarierten
  // Log-Datei. Der Agent sendet nur die Art des Ereignisses (eine geschlossene
  // Menge); der Wortlaut ist unserer. Ein Zustand nennt die Einstellung, nie
  // einen Pfad.
  runtimeLogsSourceLabel: 'Quelle',
  runtimeLogsSourceProcess: 'Prozess',
  runtimeLogsFileIntro: (name: string) =>
    `Die Zeilen, die der Modellprozess in die Log-Datei „${name}“ schreibt – bei mehreren Instanzen die jeder Instanz –, so wie sie geschrieben wurden. Der Agent liest die Datei mit, hält die Zeilen im Arbeitsspeicher vor (auch über einen Absturz hinaus) und überträgt sie nur, solange dieses Fenster offen ist. Nichts davon wird vom Gateway gespeichert — weder auf der Festplatte noch in der Datenbank.`,
  runtimeLogsFileOpened: 'Datei geöffnet',
  runtimeLogsFileRotated: 'Datei rotiert – weiter in der neuen Datei',
  runtimeLogsFileTruncated: 'Datei gekürzt – erneut ab ihrem Anfang gelesen',
  runtimeLogsFileLineCut: 'Zeile gekürzt: länger als 16 KiB, der Rest der Zeile fehlt',
  runtimeLogsFileStale:
    'Die Datei des vorigen Laufs ließ sich nicht entfernen – gelesen wird ab ihrem bisherigen Ende',
  runtimeLogsFileWaiting:
    'Die Datei gibt es (noch) nicht. Der Agent prüft weiter, ob sie angelegt wird, und zeigt ihren Inhalt hier, sobald der Modellprozess sie anlegt.',
  runtimeLogsFileNotPermitted:
    'Der Agent liest diese Datei nicht: Ihr Pfad liegt nach dem Auflösen von Verknüpfungen nicht in einem erlaubten Verzeichnis, oder sie ist keine gewöhnliche Datei – etwa eine Verknüpfung oder eine Datei mit mehr als einem Hardlink. Erlaubt sind ${CONFIG_DIR} und die Verzeichnisse der Agent-Einstellung „runtime_allowed_log_dirs“ auf dem AI-Server.',
  runtimeLogsFileBinary:
    'Die Datei enthält überwiegend Binärdaten statt Text. Der Agent hat das Mitlesen für diesen Lauf eingestellt.',
  runtimeLogsFileMissing:
    'Der Lauf ist beendet, ohne dass die Datei je angelegt wurde. Prüfen Sie, ob der Pfad dem entspricht, wohin der Modellserver sein Log schreibt.',
  runtimeLogsFileUnsupported:
    'Der Agent dieses Servers meldet die Funktion „runtime_log_files“ nicht (benötigt Version 0.26.0 oder neuer). Er liest keine Log-Dateien mit — dieser Reiter bliebe dauerhaft leer. Den Agenten aktualisieren.',
  runtimeLogsFileEmpty:
    'Aus dieser Datei enthält der vorgehaltene Verlauf noch nichts. Neue Zeilen erscheinen hier, sobald der Modellprozess sie schreibt.',
  // Der tatsächlich ausgeführte Befehl, direkt an der Startmarkierung der
  // jeweiligen Generation. Der Betreiber hat eine Vorlage geschrieben; ${PORT},
  // ${MODEL}, ${HOST_GPU_IDS} und ${AGENT_ENV:NAME} werden erst beim Start
  // aufgelöst -- genau in dieser Lücke sitzt der Fehler meistens.
  runtimeCommandTitle: 'Ausgeführter Befehl',
  runtimeCommandIntro:
    'Genau das hat der Agent für diesen Prozess gestartet, mit allen beim Start aufgelösten Platzhaltern. Die aufgeführten Umgebungsvariablen sind die vollständige Umgebung des Prozesses — sie ersetzt die des Agenten, sie ergänzt sie nicht. Bewusst ohne „Kopieren“-Schaltfläche: der Port war kurzlebig und ist inzwischen veraltet, und in einer Shell eingefügt wäre dies nicht derselbe Befehl.',
  runtimeCommandStartFailedHint:
    'Dieser Versuch hat keinen Prozess erzeugt: der Aufruf selbst ist gescheitert. Es gibt daher keine Ausgabe — der Befehl hier ist alles, was vorliegt. Binärdatei und Arbeitsverzeichnis zuerst prüfen.',
  runtimeCommandNotRetained:
    'Der Agent hat seinen vorgehaltenen Verlauf vollständig gesendet, und dieser beginnt ohne Startmarkierung: Er hält die Startmarkierung dieser Generation nicht mehr vor und damit auch nicht ihren ausgeführten Befehl — das heißt nicht, dass keiner gemeldet wurde. Erneutes Öffnen bringt ihn nicht zurück; späteren Generationen liegt ihr Befehl weiterhin bei.',
  runtimeCommandTrimmedHere:
    'Die angezeigte Ausgabe beginnt ohne Startmarkierung, weil diese Ansicht ihre eigenen ältesten Einträge entfernt hat — nicht, weil der Agent sie nicht mehr vorhält. Das Fenster erneut öffnen, um den vom Agenten vorgehaltenen Verlauf neu zu laden: Hält er die Startmarkierung dieser Generation noch, kommt ihr ausgeführter Befehl mit.',
  runtimeCommandMasked:
    'Werte aus „${AGENT_ENV:NAME}“ werden als genau dieser Platzhalter angezeigt, niemals als Wert — der Platzhalter nennt die Variable, die auf dem AI-Server nachzusehen ist. Diese genaue Maskierung gilt für den hier gemeldeten Befehl. Ein Modellserver, der beim Start seine eigene Befehlszeile oder Umgebung ausgibt, schreibt den aufgelösten Wert in seine Ausgabe: Ein Agent ab Version 0.26.0 ersetzt dort, in den Log-Dateien und im Fehlerauszug auf der Runtime-Seite wörtliche Vorkommen der Geheimnisse, die er selbst eingesetzt hat, ab 8 Bytes Länge ebenfalls durch ihren Platzhalter. Nicht erkannt werden kodierte Formen (URL, Base64, JSON-escaped), über Zeilen verteilte oder kürzere Werte und alles, was ein älterer Agent sendet — deshalb gehört ein Geheimnis als „${AGENT_ENV:NAME}“ nach „env“ und niemals als Klartext in ein Argument.',
  runtimeCommandEnvRedacted:
    'Dieser Agent bezieht seine Startspezifikationen aus einer lokalen Datei. Deshalb wird jeder Wert, den die Spezifikation selbst unter „env“ setzt, vollständig zurückgehalten: Der Schlüssel bleibt sichtbar, der Wert wird durch eine Maske ersetzt. Das ist dieselbe Grenze, die der Bericht des Agenten an das Gateway bereits zieht — eine lokale Datei ist das Dokument des Betreibers und darf einen Wert im Klartext enthalten. Es gibt hier keinen Platzhalter und nichts nachzuschlagen. Argumente fallen nicht darunter: Ein Argument wird so gemeldet, wie es geschrieben wurde.',
  runtimeCommandTruncated:
    'Der Befehl war zu lang, um vollständig gemeldet zu werden: einzelne Argumente oder Umgebungsvariablen fehlen hier.',
  runtimeCommandBinary: 'Binärdatei',
  runtimeCommandArgs: 'Argumente (eines pro Zeile)',
  runtimeCommandArgsNone: 'keine',
  runtimeCommandWorkDir: 'Arbeitsverzeichnis',
  runtimeCommandWorkDirInherited:
    'nicht gesetzt — der Prozess übernimmt das Arbeitsverzeichnis des Agenten',
  runtimeCommandEnv: 'Umgebung (vollständig)',
  runtimeCommandEnvNone: 'leer',
  runtimeCommandUnknown: 'unbekannt',
  runtimeAgentVersion: 'Agent-Version',
  runtimeAgentFeatures: 'Gemeldete Funktionen',
  runtimeReportCollectedAt: 'Gemeldet am',
  modelGroups: 'Modellgruppen',
  modelGroupCreate: 'Gruppe anlegen',
  modelGroupEditTitle: 'Gruppe bearbeiten',
  modelGroupGatewayName: 'Gruppenname',
  modelGroupDisplayName: 'Anzeigename',
  modelGroupStatus: 'Status',
  modelGroupMode: 'Failover-Modus',
  modelGroupModeSticky: 'Sticky (Mitglied behalten)',
  modelGroupModeClimb: 'Aufsteigen (climb up)',
  modelGroupModeHelp:
    'Aufsteigen: Sobald ein höher priorisiertes Modell geladen ist, wird darauf gewechselt; das Gateway wärmt es dafür im Hintergrund vor. Sticky: beim gewählten Mitglied bleiben, solange es verfügbar ist.',
  modelGroupMembers: 'Mitglieder (Priorität)',
  modelGroupAddMember: 'Mitglied hinzufügen',
  modelGroupMemberCount: 'Mitglieder',
  modelGroupEdit: 'Bearbeiten',
  modelGroupDelete: 'Löschen',
  modelGroupDeleteConfirm: 'Diese Gruppe löschen?',
  modelGroupSave: 'Speichern',
  modelGroupCancel: 'Abbrechen',
  modelGroupEmpty: 'Noch keine Modellgruppen.',
  modelGroupNameConflict: 'Der Name ist bereits vergeben (Modell oder Gruppe).',
  modelGroupMoveUp: 'Nach oben',
  modelGroupMoveDown: 'Nach unten',
  modelGroupRemoveMember: 'Mitglied entfernen',
  modelGroupChip: 'Gruppe',
  modelGroupTraversal: 'Untergruppen-Suche',
  modelGroupTraversalDepth: 'Tiefensuche',
  modelGroupTraversalBreadth: 'Breitensuche',
  modelGroupTraversalRoundRobin: 'Rundlauf',
  modelGroupTraversalHelp:
    'Reihenfolge, in der die Modelle aus Untergruppen für den Failover durchsucht werden.',
  modelGroupCycleError: 'Zyklus: eine Gruppe kann sich nicht selbst enthalten.',
  modelGroupLoadedOnly: 'Nur geladene Modelle',
  modelGroupLoadedOnlyHelp:
    'Bedient nur Mitglieder, die bereits geladen sind. Ist nirgends etwas geladen, wird doch geladen.',
  modelGroupMemberOrder: 'Reihenfolge',
  modelGroupMemberOrderPriority: 'Priorität',
  modelGroupMemberOrderSpeed: 'Geschwindigkeit',
  modelGroupMemberOrderHelp:
    'Priorität: die manuelle Reihenfolge. Geschwindigkeit: das gemessen schnellste Mitglied zuerst.',
  modelGroupClimbSpeedMargin: 'Wechsel-Schwelle (%)',
  modelGroupClimbSpeedMarginHelp:
    'Nur bei Reihenfolge „Geschwindigkeit“: So viel schneller muss ein Mitglied sein, damit eine laufende Sitzung wechselt. Leer übernimmt den Vorgabewert (20); eine eingetragene 0 bedeutet „keine Schwelle“.',
  modelGroupMinTokensPerSecond: 'Mindestgeschwindigkeit (Tokens/s)',
  modelGroupMinTokensPerSecondHelp:
    'Langsamere Kandidaten werden übersprungen. 0 oder leer schaltet die Mindestgeschwindigkeit ab.',
  modelGroupMinSpeedFallback: 'Wenn nichts erreicht wird',
  modelGroupMinSpeedFallbackError: 'Fehler melden',
  modelGroupMinSpeedFallbackIgnore: 'Ohne Mindestgeschwindigkeit fortfahren',
  modelGroupMinSpeedFallbackHelp:
    'Was passiert, wenn kein Kandidat die Mindestgeschwindigkeit erreicht: Anfrage mit Fehler ablehnen oder ohne die Mindestgeschwindigkeit bedienen.',
  modelVisibility: 'Sichtbarkeit',
  modelVisibilityShown: 'Sichtbar',
  modelVisibilityHidden: 'Ausgeblendet',
  modelVisibilityLocked: 'Gesperrt',
  modelVisibilityHelp:
    'Ausgeblendet: nicht gelistet, aber direkt anfragbar. Gesperrt: nicht gelistet und nur über eine Gruppe erreichbar.',
  modelsIntro:
    'Verfügbare Modelle, wo sie geladen sind und auf welchen Servern sie angeboten werden.',
  modelsEmpty: 'Keine Modelle verfügbar (kein erreichbarer Server).',
  modelDetailsAction: 'Details',
  runBenchmark: 'Benchmark',
  benchmarkAll: 'Alle benchmarken',
  benchmarking: 'Benchmark läuft…',
  benchmarkDone: 'Benchmark abgeschlossen',
  benchmarkFailed: 'Benchmark fehlgeschlagen',
  benchmarkLive: 'Live',
  benchmarkProgress: 'Fortschritt',
  benchmarkHistory: 'Benchmark-Verlauf',
  benchmarkHistoryEmpty: 'Noch keine Benchmarks',
  benchmarkRunAt: 'Zeitpunkt',
  runCapacityBenchmark: 'Kapazität messen',
  benchmarkCapacityAll: 'Kapazität (alle)',
  benchmarkCurrentConcurrency: 'Nebenläufigkeit',
  benchmarkMaxConcurrency: 'Max. Nebenläufigkeit',
  benchmarkRecommendedConcurrency: 'Empfohlen',
  benchmarkGenTpsAtCapacity: 'tok/s bei Kapazität',
  benchmarkVision: 'Vision',
  benchmarkCapacityRuns: 'Kapazitäts-Messungen',
  benchmarkVisionRuns: 'Vision-Messungen',
  // The speech (text-to-speech) benchmark's history section. A speech run measures no chat
  // tokens: its figures are the synthesis time, the real-time factor (synthesis time over
  // the length of the audio; below 1 is faster than real time) and the time to the first
  // response byte. That last one INCLUDES any model start -- the benchmark's request does
  // not stream and an agent-launched model is started behind it -- so its label and note
  // say so rather than calling it a streamed time to first audio.
  benchmarkSpeechRuns: 'Sprachsynthese-Messungen',
  benchmarkSpeechTtft: 'Zeit bis zum ersten Byte (inkl. Modellstart)',
  benchmarkSpeechWall: 'Synthesezeit',
  benchmarkSpeechRtf: 'Echtzeitfaktor',
  benchmarkSpeechByteRate: 'Ausgaberate',
  benchmarkSpeechTtftNote:
    'Die Messung streamt nicht: Das Audio kommt erst nach der ganzen Synthese, und ein vom Agenten gestartetes Modell wird hinter der Anfrage geladen. Die Zeit bis zum ersten Byte umfasst daher Synthese und einen etwaigen Modellstart, nicht die Zeit bis zum ersten gestreamten Audio.',
  // #340: die Audio-Messung eines Audio-Modells über Geschwindigkeit,
  // Kapazität und Beide -- die Ergebniszeile und die Verlaufsabschnitte.
  benchmarkAudioResult: (rate: number, ttftMs: number) =>
    formatRateX(rate) +
    ' Echtzeit' +
    (ttftMs > 0 ? `, erste Ausgabe nach ${Math.round(ttftMs)} ms` : ''),
  benchmarkAudioLoadTime: (ms: number) => `Ladezeit ${ms} ms`,
  benchmarkAudioCapacityResult: (k: number, limit: AudioConcurrencyLimit | '') =>
    isAudioConcurrencyLimit(limit)
      ? `Echtzeit-Parallelität: ${audioFigureDe(k, limit)} – ${audioLimitDe(limit)}`
      : `Echtzeit-Parallelität: ${audioFigureDe(k, '')}`,
  benchmarkAudioRuns: 'Audio-Messungen',
  benchmarkAudioCapacityRuns: 'Audio-Kapazitäts-Messungen',
  benchmarkAudioColSlowest: 'Langsamster Strom (× Echtzeit)',
  benchmarkAudioColMean: 'Mittelwert (× Echtzeit)',
  benchmarkAudioColWall: 'Laufzeit (ms)',
  benchmarkAudioColRtf: 'Echtzeitfaktor (Laufzeit ÷ Audiodauer)',
  benchmarkMemoryObserved: 'Speicher beobachtet',
  benchmarkColConcurrency: 'Parallel',
  benchmarkColAggregateTps: 'Gesamt tok/s',
  benchmarkColLatency: 'Latenz (ms)',
  benchmarkColErrors: 'Fehler',
  benchmarkLevelStop: 'Stopp',
  benchmarkArea: 'Benchmark',
  benchmarkScope: 'Umfang',
  benchmarkScopeServer: 'Ganzer Server',
  benchmarkScopeApplication: 'Anwendung',
  benchmarkScopeMapping: 'Modell',
  benchmarkType: 'Typ',
  benchmarkTypeSpeed: 'Geschwindigkeit',
  benchmarkTypeCapacity: 'Kapazität',
  benchmarkTypeBoth: 'Beide',
  benchmarkTypeVision: 'Vision',
  benchmarkStart: 'Benchmark starten',
  benchmarkServerBusy: 'Server gerade in Benutzung',
  benchmarkRunning: 'Benchmark läuft',
  benchmarkLastCompleted: 'Zuletzt abgeschlossen',
  // An images-only mapping does not answer the chat prompt that speed,
  // capacity, both and vision send: on the model scope those types are
  // disabled, on the application and server scopes the mapping is skipped,
  // and a finished run names what it did not measure.
  benchmarkImagesOnlyHint:
    'Dieses Modell erzeugt nur Bilder: Seine API-Varianten nennen openai_images, aber weder openai noch anthropic. Geschwindigkeit, Kapazität, Beide und Vision messen mit einem Chat-Prompt, den ein Bildmodell nicht beantwortet, und sind deshalb gesperrt.',
  benchmarkDecisionsOnlyHint:
    'Dieses Modell liefert nur Entscheidungen: Seine API-Varianten nennen decisions, aber weder openai noch anthropic. Geschwindigkeit, Kapazität, Beide und Vision senden einen Chat-Prompt, den ein reines Entscheidungsmodell nicht beantwortet, und sind deshalb gesperrt.',
  benchmarkAudioOnlyHint:
    'Dieses Modell stellt nur Audio bereit: Seine API-Varianten nennen openai_audio, aber weder openai noch anthropic. Geschwindigkeit, Kapazität und Beide messen hier seine Audio-Leistung (× Echtzeit, erste Ausgabe, Echtzeit-Parallelität). Vision misst mit einem Chat-Prompt, den ein reines Audio-Modell nicht beantwortet, und ist deshalb gesperrt.',
  benchmarkResultSkippedImagesOnly: 'übersprungen – erzeugt nur Bilder, kein Chat-Prompt gesendet',
  benchmarkResultSkippedDecisionsOnly:
    'übersprungen – liefert nur Entscheidungen, kein Chat-Prompt gesendet',
  benchmarkResultSkippedAudioOnly: 'übersprungen – erzeugt nur Audio, kein Chat-Prompt gesendet',
  benchmarkResultSkippedNotSpeech: 'übersprungen – kein Sprachsynthese-Modell, nichts gesendet',
  benchmarkResultSkippedSpeechClone:
    'übersprungen – ein Stimmklon-Modell braucht eine Referenzstimme, nichts gesendet',
  benchmarkResultSkippedClusterHead:
    'übersprungen – ein RPC-Cluster-Head startet nur mit seinen Mitgliedern, nichts gesendet',
  benchmarkResultLoadTimeNotMeasured: 'Ladezeit nicht gemessen',
  benchmarkNotMeasured: 'Nicht gemessen',
  // Die VRAM-Messung: ein eigener Lauf mit eigenem Endpunkt, der jedes
  // agent-gesteuerte Modell auf dem Server anhält, genau eines lädt und eine
  // Zahl MELDET – er schreibt keines der beiden VRAM-Felder. Zwei Regeln
  // stecken in diesen Texten: 0 heißt in diesem Feature immer „unbekannt“ und
  // niemals „null MB“, und „kein Ergebnis“ nennt jedes Mal die nächste
  // Handlung, weil sie sich je Grund unterscheidet.
  benchmarkTypeVram: 'VRAM',
  benchmarkTypeVramHint:
    'Nur im Umfang „Modell“: die Messung hält jedes agent-gesteuerte Modell auf diesem Server an (force_stopped), lädt dann genau dieses eine Modell, misst und stellt anschließend alle Overrides wieder her.',
  benchmarkVramRunningNote:
    'Der Server wird für die Messung geleert: jedes agent-gesteuerte Modell steht währenddessen auf force_stopped und wird nach dem Lauf wiederhergestellt.',
  benchmarkVramResultTitle: 'Ergebnis der VRAM-Messung',
  benchmarkVramRuns: 'VRAM-Messungen',
  benchmarkVramIsolationConfirmed: 'Isolation nachgewiesen',
  benchmarkVramIsolationUnconfirmed: 'Isolation nicht nachgewiesen',
  benchmarkVramIsolationProofAcknowledged:
    'Nachweis: der Agent hat gemeldet, genau diese Konfiguration angewendet zu haben – die Modelle waren also nachweislich angehalten, nicht nur vermutlich.',
  benchmarkVramIsolationProofBindDelay:
    'Nachweis: dieser Agent meldet nicht, welche Konfiguration er angewendet hat (ältere Version). Der Lauf hat deshalb ein vollständiges Abfrageintervall abgewartet und danach keinen laufenden Prozess mehr gesehen – ein Rückschluss aus dem Fehlen eines Prozesses, kein direkter Nachweis. Ein Agent-Update macht diese Messung schneller und belastbarer.',
  benchmarkVramIsolationProofUnknown:
    'Ein Isolationsnachweis, den dieser Portal-Build nicht kennt.',
  benchmarkVramNoReport:
    'Der Lauf hat die Messphase nicht erreicht: es wurde nichts angehalten und nichts gemessen.',
  benchmarkVramDrained: 'Angehaltene Launch-Specs',
  benchmarkVramDrainedNote:
    'Diese Specs wurden für die Messung auf force_stopped gesetzt (oder der Lauf hat es versucht) und danach wiederhergestellt. Stirbt der Gateway zwischen Anhalten und Wiederherstellen, bleiben die angehaltenen Specs angehalten, bis der Gateway wieder startet: Dann entfernt er die Overrides selbst.',
  // Ein manueller Geschwindigkeits- oder Beide-Lauf mit einem server_agent-Ziel
  // hebt für seine Dauer jedes Pinning dieser Anwendung auf und hält vor der
  // Messung jedes Agent-Ziels die laufenden Modelle an. Diese Hinweise nennen
  // die betroffenen Specs, im Lauf und danach.
  benchmarkUnpinnedDuringRun:
    'Diese Runtime-Spezifikationen sind für diesen Lauf vorübergehend nicht gepinnt (oder sind es möglicherweise) und werden danach wieder gepinnt:',
  benchmarkUnpinnedAfterRun:
    'Diese Runtime-Spezifikationen waren für den Lauf nicht gepinnt und sind wieder gepinnt, außer während des Laufs gelöschte und solche, deren Anwendung nicht mehr server_agent ist:',
  benchmarkRepinFailed:
    'Diese Runtime-Spezifikationen sind nach dem Lauf möglicherweise noch nicht wieder gepinnt. Prüfen Sie sie im Runtime-Bereich und pinnen Sie sie dort bei Bedarf von Hand:',
  benchmarkStoppedForMeasurement:
    'Diese Runtime-Spezifikationen hat der Lauf vor einer Messung gestoppt (oder es versucht). Gepinnte starten nach dem Lauf wieder, alle anderen bei ihrer nächsten Anfrage:',
  benchmarkVramRestoreFailed:
    'Diese Specs stehen möglicherweise weiterhin auf force_stopped und müssen dann von Hand zurückgesetzt werden. Der Gateway versucht es außerdem bei seinem nächsten Start erneut.',
  benchmarkVramRestoreTakenOver:
    'Bei diesen Specs hat die Wiederherstellung das force_stopped des Laufs nicht vorgefunden und sie deshalb unberührt gelassen: Entweder haben die eigenen Schreibzugriffe des Laufs das Anhalten für sie nie gespeichert oder schon wieder aufgehoben, oder ein Schreibzugriff, den der Lauf nicht sperren kann, hat den Override während des Laufs geändert – ein anderer Gateway-Prozess auf derselben Datenbank oder eine Änderung, die genau beim Start des Laufs gespeichert wurde. Sie standen bei der Wiederherstellung NICHT auf force_stopped, und es gibt nichts von Hand zurückzusetzen. Prüfen Sie nur, ob der jetzt gesetzte Override der gewünschte ist.',
  benchmarkVramWarnings: 'Einschränkungen',
  benchmarkVramWarningNonManaged:
    'Dieser Server betreibt außerdem aktive Anwendungen, die der Agent nicht anhalten kann. Solange deren Verbrauch konstant bleibt, fällt er aus der Differenz heraus; ändert er sich während der Messung, ist die Zahl unzuverlässig.',
  benchmarkVramWarningPostTransport:
    'Der Agent hat keine offene WebSocket-Verbindung. Jeder Override erreicht ihn deshalb erst mit seiner nächsten Abfrage: das Anhalten der Modelle hat entsprechend später überhaupt erst begonnen, und der Server war dadurch länger blockiert.',
  benchmarkVramWarningUndeclaredGpu:
    'Das Modell hat auch auf einer GPU Speicher belegt, die diese Launch-Spec nicht deklariert – ohne set_visible_devices sieht der Prozess alle Karten. Die Zahlen je Karte sind korrekt, aber die Spec beschreibt das Modell unvollständig: legen Sie die fehlende GPU-Zeile an und messen Sie erneut.',
  benchmarkVramWarningResidencyUnknown:
    'Der Lauf konnte nicht prüfen, ob der eigene Prozess dieses Modells schon wieder lief, bevor der Lauf es geladen hat: Die Liste der laufenden Modelle beim Agenten (/running oder ein über die API gesetzter loaded_models_path) ließ sich nicht abfragen. Die Basis wurde gemessen, während alle Modelle des Agenten angehalten waren; die Zahl enthält diesen Prozess also in jedem Fall. Lief er schon, hat ihn eine Anfrage direkt an den Agenten oder der Pin des Modells gestartet, und eine solche Anfrage kann die Messung beeinflusst haben. Stellen Sie sicher, dass sonst nichts Anfragen an dieses Modell sendet, und messen Sie im Zweifel erneut.',
  benchmarkVramWarningFirstGenerationNotMeasured:
    'Das Modell erzeugt nur Bilder und wurde deshalb gestartet, ohne etwas zu generieren. Speicher, den der Server erst bei der ersten Generierung belegt, fehlt in dieser Zahl – sie kann zu niedrig sein.',
  benchmarkVramWarningUnknown: 'Eine Einschränkung, die dieser Portal-Build nicht kennt.',
  benchmarkVramColIndex: 'GPU',
  benchmarkVramColBaseline: 'Basis (MB)',
  benchmarkVramColDelta: 'Differenz (MB)',
  benchmarkVramColMeasured: 'Agent-Messung (MB)',
  benchmarkVramColCard: 'Karte erkannt über',
  benchmarkVramFingerprintUuid: 'per UUID',
  benchmarkVramFingerprintNameTotal:
    'nur per Name und Gesamtgröße: zwei identische Karten sind so nicht unterscheidbar',
  benchmarkVramFingerprintNone: 'keine Kennung verfügbar',
  benchmarkVramUnifiedMemory:
    'Unified Memory: die Zahl ist System-RAM (Apple Silicon), kein dediziertes VRAM.',
  benchmarkVramNotAttributable:
    'Für mindestens eine gemessene GPU hat die Launch-Spec keine Zeile. Dort gibt es also kein Feld, in das diese Zahl gehört: legen Sie die GPU-Zeile an, bevor Sie die Messung übernehmen.',
  benchmarkVramInconclusiveTitle: 'Kein Ergebnis',
  benchmarkVramInconclusiveIsolationTimeout:
    'Die Isolation ließ sich nicht nachweisen, deshalb wurde die Messung abgebrochen und die Overrides wurden wieder entfernt. Prüfen Sie, ob der Agent dieses Servers verbunden ist, und messen Sie erneut.',
  benchmarkVramInconclusiveBaselineUnstable:
    'Vor dem Laden war der VRAM-Verbrauch nicht stabil: etwas anderes belegt auf diesem Server gerade Speicher. Messen Sie erneut, wenn der Server ruhig ist.',
  benchmarkVramInconclusivePostLoadUnstable:
    'Nach dem Laden war der VRAM-Verbrauch nicht stabil: während der Messung hat sich etwas anderes verändert. Messen Sie erneut, wenn der Server ruhig ist.',
  benchmarkVramInconclusiveAlreadyResident:
    'Nachdem der Lauf alle Modelle angehalten und den Override dieses Modells aufgehoben hatte, meldete der Agent den eigenen Prozess dieses Modells wieder als laufend, bevor der Lauf es geladen hat – gestartet durch eine Anfrage direkt an den Agenten oder durch den Pin des Modells. Der Lauf hat es nicht selbst geladen und meldet deshalb keine Zahl. Stellen Sie sicher, dass sonst nichts Anfragen an dieses Modell sendet, und messen Sie erneut.',
  benchmarkVramInconclusiveBelowFloor:
    'Die gemessene Differenz liegt unterhalb des Rauschens. Kein Modell kostet ~0 MB, die Zahl wäre also falsch: messen Sie erneut, wenn der Server ruhig ist.',
  benchmarkVramInconclusiveNoSamples:
    'Während des Laufs kamen keine GPU-Werte mehr an. Prüfen Sie den Agenten dieses Servers und messen Sie erneut.',
  benchmarkVramInconclusiveRunFailed:
    'Der Lauf brach mit einem Fehler ab, nachdem er die Specs bereits angehalten hatte. Die Fehlermeldung steht darunter; prüfen Sie außerdem die unten genannten Specs.',
  benchmarkVramInconclusiveIsolationLost:
    'Eine der für die Messung angehaltenen Launch-Specs lief am Ende des Laufs wieder. Damit hat die Isolation nicht über die ganze Messung gehalten, und die Differenz enthielte den Speicher dieses zweiten Prozesses. Halten Sie ihn an und messen Sie erneut.',
  benchmarkVramInconclusiveStrategyDisagreement:
    'Die beiden unabhängig gemessenen Zahlen weichen zu weit voneinander ab: die Differenz über das Zeitfenster ist deutlich größer als die Messung des Agenten am Prozess selbst. Etwas anderes hat also während des Ladens Speicher belegt – meist eine Anwendung, die der Gateway nicht anhalten kann. Messen Sie erneut, wenn der Server ruhig ist.',
  benchmarkVramInconclusiveIsolationUnacknowledged:
    'Der Agent dieses Servers meldet normalerweise, welche Runtime-Konfiguration er angewendet hat – die Konfiguration mit den Stopp-Overrides dieses Laufs hat er jedoch nie bestätigt. Das Dokument ist also gar nicht bei ihm angekommen: Prüfen Sie den Agenten selbst (verbunden? neu gestartet? gleicht er seine Konfiguration ab?), nicht die Modelle, und messen Sie danach erneut.',
  benchmarkVramInconclusiveUnknown:
    'Kein Ergebnis, und dieser Portal-Build kennt den gemeldeten Grund nicht.',
  modelServerTitle: 'Angeboten auf Servern',
  modelServerColServer: 'Server',
  modelServerColPrio: 'Prio',
  modelServerColModel: 'Modell',
  // Task 7 (probe-reachability-and-model-status): the merged tri-state column
  // label, replacing the old separate "Geladen" + "Live-Status" columns.
  modelServerColStatus: 'Status',
  // #340: how many instances of the mapping's spec run on this server.
  modelServersRunningInstances: 'Laufende Instanzen',
  // #340: die Audio-Spalten des Modellkatalogs.
  modelServersAudioRate: '× Echtzeit',
  modelServersAudioTtft: 'Erste Ausgabe (ms)',
  modelServersAudioConcurrency: 'Echtzeit-Parallelität',
  audioRealtimeConcurrency: (k: number, limit: AudioConcurrencyLimit | '') =>
    audioFigureDe(k, limit),
  modelServerColActive: 'Aktiv',
  modelServerColQueue: 'Warteschlange',
  modelServerColRuntimeApiVersion: 'Runtime-API-Version',
  modelServerRuntimeApiVersionUnsupported: 'Version nicht unterstützt',
  modelServerRuntimeApiVersionTooltipUnsupported: (major: number) =>
    `Der Worker meldet eine api_version mit einer anderen Hauptversion als der unterstützten (${major}). Das Gateway spricht ihn weiter an; Antworten können abweichen.`,
  // Task 6 (timings-capability-detection): the PERSISTED live-progress-support
  // verdict, beside the Kontext column -- see ModelServersSection.tsx's
  // liveProgressChipInfo for why this is not probe-gated, and why "" renders
  // the shared "—" placeholder instead of nothing (an override of the design
  // spec: an indistinguishable "no such column" vs "nothing determined yet"
  // already cost a real support report on a sibling table's silent `null`).
  modelServerColLiveProgress: 'Live-Fortschritt',
  modelServerLiveProgressSupported: 'Unterstützt',
  // The NEUTRAL badge label, deliberately not phrased as a warning: an older
  // llama.cpp build that lacks this request parameter is not broken.
  modelServerLiveProgressUnsupported: 'Nicht unterstützt',
  modelServerLiveProgressTooltipSupported:
    'Dieser Server unterstützt die Live-Fortschritts-Parameter der Anfrage; der Live-Fortschritt lässt sich verfolgen.',
  modelServerLiveProgressTooltipUnsupported:
    'Dieser Build unterstützt die Live-Fortschritts-Parameter der Anfrage nicht — sein Anfrage-Schema kennt dieses Feld nicht, daher ist der Live-Wert nicht verfügbar.',
  // Appended to the tooltip above when a checked-at timestamp is known.
  // Diagnostic text only -- see live_progress_checked_at's own doc-comment
  // (api/models.ts): no rendering decision may branch on this value.
  modelServerLiveProgressCheckedAt: (when: string) => `Geprüft am ${when}.`,
  // The auto-detected capability chips column, beside Live-Fortschritt -- see
  // ModelServersSection.tsx's capabilityChips for the fixed chip order and
  // why a `no` verdict (or a missing row) renders no chip at all, and
  // capabilityTooltip for the PER-CAPABILITY provenance/checked-at/caveat
  // text folded into each chip's own tooltip.
  modelServerColCapabilities: 'Fähigkeiten',
  capabilityVision: 'Vision',
  capabilityVideo: 'Video',
  capabilityAudio: 'Audio',
  capabilityTools: 'Tools',
  capabilityImage: 'Bilderzeugung',
  // Embedding und Reranker kennzeichnen die ROLLE des Modells (Vektor-Encoder
  // bzw. Reranker); beide stammen vom Betreiber, siehe das Zuordnungsformular.
  capabilityEmbedding: 'Embedding',
  capabilityRerank: 'Reranker',
  capabilityRealtime: 'Realtime (WebSocket)',
  capabilityTranscription: 'Transkription',
  // Refines "Transkription": the model delivers the transcript incrementally
  // (audio.cpp mode=streaming) instead of as one document at the end.
  capabilityTranscriptionStreaming: 'Streaming-Transkription',
  capabilityDecision: 'Entscheidungen',
  capabilityDecisionOpenai: 'Entscheidungen (OpenAI)',
  mappingDecisionsRouteTranslate: 'Umwandlung',
  mappingDecisionsRoutePassthrough: 'Durchreichen',
  mappingDecisionsRouteEmulate: 'Emuliert',
  mappingDecisionsRouteDisabled: 'Deaktiviert',
  mappingDecisionsRoute: (route: string) => `Entscheidungen: ${route}`,
  mappingSystemOneRoute: (route: string) => `System One: ${route}`,
  capabilitySpeech: 'Sprachsynthese',
  capabilitySpeechClone: 'Stimmklon',
  // Refines "Sprachsynthese": the model delivers its audio as it is generated
  // (audio.cpp mode=streaming) instead of as one finished WAV at the end.
  capabilitySpeechStreaming: 'Streaming-Sprachsynthese',
  // Der Chip für die AUSNAHME des Betreibers (Bildbearbeitung = Nein), nicht für
  // eine Fähigkeit: Bildbearbeitung wird aus der Bilderzeugung abgeleitet und
  // hat deshalb nur in dieser einen Richtung etwas anzuzeigen. Siehe
  // capabilityChips in ModelServersSection.tsx.
  capabilityImageEditOptOut: 'Bildbearbeitung gesperrt',
  // Ergänzt modelServerCapabilitiesTooltip unten NUR für diesen Chip
  // (CAPABILITY_TOOLTIP_EXTRAS, ModelServersSection.tsx).
  capabilityImageEditOptOutTooltip:
    'Ein Betreiber hat diese Zuordnung von der Bildbearbeitung ausgenommen. Die Bilderzeugung ist davon nicht berührt: Sie folgt ihrem eigenen Chip. Die Ausnahme lässt sich im Zuordnungsformular unter „Bildbearbeitung“ auf Unbekannt zurücksetzen.',
  // "Beobachtet", nicht "Unterstützt": Diese Zeile entsteht ausschließlich
  // aus echtem Traffic (llama.cpp hat mindestens einmal gedraftete Tokens
  // gemeldet), niemals aus einer Fähigkeits-Erklärung von Build oder
  // Modell -- siehe die Tooltip-Ergänzung unten für das, was das Fehlen des
  // Chips NICHT bedeutet.
  capabilitySpeculationObserved: 'Spekulation beobachtet',
  // Ergänzt modelServerCapabilitiesTooltip unten NUR für diesen einen Chip
  // (CAPABILITY_TOOLTIP_EXTRAS, ModelServersSection.tsx) -- die anderen drei
  // Fähigkeiten brauchen diese Einschränkung nicht. Zwei Dinge, die ein
  // Betreiber hier wissen muss: der Chip heißt "beobachtet", nicht
  // "unterstützt oder garantiert", und sein FEHLEN heißt "unbekannt", nie
  // "spekuliert nicht" -- das gilt für jedes Modell, das schlicht noch nie
  // über diese Zuordnung bedient wurde, genauso wie für einen Cache-Treffer,
  // eine zu kurze Antwort, einen Stream ohne Nutzungs-Chunk, eine
  // Fehlerantwort oder einen Upstream, der überhaupt keine llama.cpp-Timings
  // liefert.
  capabilitySpeculationObservedTooltip:
    'Beobachtet heißt: Mindestens eine Antwort dieser Zuordnung hat gedraftete Tokens gemeldet — nicht, dass dieses Modell oder dieser Build Spekulation generell unterstützt. Kein Chip heißt unbekannt, nicht "spekuliert nicht": Das Fehlen kommt genauso bei einem noch nie genutzten Modell, einem Cache-Treffer, einer zu kurzen Antwort, einem Stream ohne Nutzungs-Chunk, einer Fehlerantwort oder einem Nicht-llama.cpp-Upstream vor.',
  // Die zwei Upstream-Einschränkungen, die ein Betreiber vor dem Handeln
  // nach einem Fähigkeits-Chip kennen muss: Video ist eine
  // Build-plus-Vision-Encoder-Tatsache, nicht "das Modell versteht Video";
  // Tools heißt "die Chat-Vorlage unterstützt Tool-Aufrufe nativ", nicht
  // "Tool-Aufrufe schlagen sonst fehl" (llama.cpps Standard-Handler --jinja
  // akzeptiert Tools für jedes Modell).
  modelServerCapabilitiesTooltip:
    'Video bedeutet: Das Binary wurde mit Video-Unterstützung gebaut UND das Modell hat einen Vision-Encoder — nicht, dass das Modell Video versteht. Tools bedeutet: Die Chat-Vorlage unterstützt Tool-Aufrufe nativ — nicht, dass Tool-Aufrufe sonst fehlschlagen (llama.cpp akzeptiert mit --jinja Tools für jedes Modell).',
  modelServerCapabilitiesSource: (source: string) => `Quelle: ${source}.`,
  modelServerCapabilitiesCheckedAt: (when: string) => `Geprüft am ${when}.`,
  groupServersIntro: 'Modelle und Server, die diese Gruppe bedienen kann (Live-Priorität).',
  modelServerNotLoaded: 'Nicht geladen',
  // The merged Status column's "currently loading" state (runtime state
  // "starting"), distinct from modelServerLoadDisabledBusy's "Lädt…" (a row
  // action's disabled-tooltip hint, not a column value).
  modelServerLoading: 'Lädt',
  modelServerSource: 'Quelle',
  modelServerUpdated: 'Aktualisiert',
  modelServerLoad: 'Laden',
  modelServerLoadDisabledPerm: 'Nur für Besitzer und Verwalter dieses Servers',
  modelServerLoadDisabledLoaded: 'Bereits geladen',
  modelServerLoadDisabledBusy: 'Lädt…',
  modelServerLoadStarted: 'Ladevorgang gestartet',
  modelServerLoadSuccess: 'Modell geladen',
  modelServerLoadError: 'Laden fehlgeschlagen',
  modelServerLoadPending:
    'Das Laden dauert länger als erwartet; prüfe den Status des Modells später in der Liste.',
  modelServerBusy: 'Der Server ist gerade in Verwendung',
  modelServerAlreadyRunning: 'Auf diesem Server läuft bereits ein Vorgang',
  syncModels: 'Modelle abgleichen',
  syncAdded: 'Hinzugefügt',
  syncDisabled: 'Deaktiviert',
  syncUnchanged: 'Unverändert',
  syncConflicted: 'Konflikte',
  back: 'Zurück',
  breadcrumb: 'Navigationspfad',
  cancel: 'Abbrechen',
  listSearchPlaceholder: 'Suchen',
  listRowsPerPage: 'Zeilen pro Seite',
  listRangeOf: 'von',
  listRowsSuffix: 'Zeilen',
  listFilter: 'Filter',
  listFilterClear: 'Zurücksetzen',
  listFilterMin: 'Min',
  listFilterMax: 'Max',
  listFilterFrom: 'Von',
  listFilterTo: 'Bis',
  listRowMenu: 'Aktionen',
  listColumns: 'Spalten',
  listColumnsReset: 'Standard wiederherstellen',
  listColumnMoveLeft: 'Nach links',
  listColumnMoveRight: 'Nach rechts',
  listEmpty: 'Keine Einträge',
  yes: 'Ja',
  no: 'Nein',
  userEditTitle: 'Benutzer bearbeiten',
  userSave: 'Speichern',
  errorApplicationNotFound: 'Anwendung nicht gefunden',
  errorApplicationTypeInvalid: 'Ungültiger Anwendungstyp',
  errorApplicationSchemeInvalid: 'Ungültiges Schema',
  errorApplicationPortInvalid: 'Ungültiger Port',
  errorApplicationFlavorInvalid: 'Ungültige API-Variante',
  errorApplicationStatusInvalid: 'Ungültiger Anwendungsstatus',
  errorApplicationConflict: 'Port wird bereits verwendet',
  errorApplicationSyncFailed: 'Modellabgleich fehlgeschlagen',
  errorMappingNotFound: 'Zuordnung nicht gefunden',
  errorMappingGatewayNameRequired: 'Gateway-Modellname ist erforderlich',
  errorMappingAppNameRequired: 'Anwendungs-Modellname ist erforderlich',
  errorMappingGatewayNameConflict: 'Gateway-Modellname existiert bereits auf diesem Server',
  errorMappingStatusInvalid: 'Ungültiger Zuordnungsstatus',
  errorRuntimeSpecNotFound: 'Runtime-Spezifikation nicht gefunden',
  errorRuntimeSpecBinaryRequired:
    'Programmpfad ist erforderlich und muss ein absoluter Pfad des Zielsystems sein (z. B. /opt/llama/llama-server oder C:\\llama\\llama-server.exe)',
  errorRuntimeSpecArgsInvalid: 'Ungültige Argumente',
  errorRuntimeSpecEnvInvalid: 'Ungültige Umgebungsvariablen',
  errorRuntimeSpecGpuInvalid: 'Ungültige GPU-Konfiguration',
  errorRuntimeSpecTuningInvalid:
    'Zahlenwerte (Zeiten, Port, RAM-Schätzung) müssen größer oder gleich null sein',
  errorRuntimeSpecAdminStateInvalid: 'Ungültiger Admin-Status',
  errorRuntimeSpecVisibleDevicesNoGpus:
    'Für „GPU-Zuweisung erzwingen“ wird mindestens eine GPU-Zeile benötigt: Ein leerer Sichtbarkeitswert bedeutet nicht „keine Einschränkung“, sondern dass der Prozess gar keine GPU sieht.',
  errorRuntimeSpecVisibleDevicesArgsNoPlaceholder:
    'Im Modus „Per Argument oder Config-Datei“ von „GPU-Zuweisung erzwingen“ muss ein Geräte-Platzhalter in den Argumenten oder einer Config-Datei stehen: ${CUDA_DEVICES}, ${VULKAN_DEVICES}, ${METAL_DEVICES}, ${DEVICES}, ${HOST_GPU_IDS} oder ${HOST_GPU_IDS_MAIN_LAST}. Sonst setzt der Agent nichts und die Auswahl geht verloren.',
  errorRuntimeSpecVisibleDevicesConflict:
    'Diese Variable ist bereits von Hand gesetzt. „GPU-Zuweisung erzwingen“ und ein eigener Eintrag sind zwei Quellen für denselben Wert – bitte eines von beidem entfernen.',
  errorRuntimeSpecApplicationNotServerAgent:
    'Runtime-Spezifikationen erfordern eine Server-Agent-Anwendung',
  errorApplicationResponsesLiveTimingsUnsupported:
    'Live-Timings sind für diesen Anwendungstyp nicht verfügbar; nur llama.cpp kann sie liefern. Die Meldung nennt den gesendeten Typ.',
  errorApplicationResponsesLiveTimingsConflict:
    'Diese Anwendung hat einen Typ, der keine Live-Timings liefern kann. Ändern Sie zuerst den Typ, oder lassen Sie die Einstellung aus.',
  errorRuntimeSpecResponsesLiveTimingsUnsupported:
    'Live-Timings sind für die Art dieses Servers nicht verfügbar; nur llama.cpp kann sie liefern. Die Meldung nennt die erkannte Art.',
  errorApplicationDecisionsPassthroughUnsupported:
    'Durchreichen von OpenAI Decisions ist für llama.cpp nicht verfügbar, weil es den Endpunkt nicht nativ beantwortet. Wählen Sie Automatisch oder Umwandlung.',
  errorApplicationDecisionsPassthroughConflict:
    'Diese Anwendung hat den Typ llama.cpp, der OpenAI Decisions nicht durchreichen kann. Ändern Sie zuerst den Typ, oder wählen Sie Automatisch oder Umwandlung.',
  errorRuntimeSpecDecisionsPassthroughUnsupported:
    'Durchreichen von OpenAI Decisions ist für die Art dieses Servers (llama.cpp) nicht verfügbar. Wählen Sie Automatisch oder Umwandlung.',
  errorApplicationDecisionEmulationUnsupported:
    'Emulieren ist für diesen Anwendungstyp nicht verfügbar. Wählen Sie einen anderen Modus; bei einer server_agent-Anwendung wird der Modus an der Laufzeit-Spezifikation gesetzt.',
  errorApplicationDecisionEmulationConflict:
    'Der Typ dieser Anwendung kann Entscheidungen nicht emulieren. Ändern Sie zuerst den Typ, oder wählen Sie einen anderen Modus.',
  errorRuntimeSpecDecisionEmulationUnsupported:
    'Emulieren ist für die Art dieses Servers nicht verfügbar. Wählen Sie einen anderen Modus.',
  errorApplicationSystemOneTranslateUnsupported:
    'Die Umwandlung von System One ist für llama.cpp und vllm-sr nicht verfügbar. Wählen Sie Automatisch oder Durchreichen.',
  errorApplicationSystemOneTranslateConflict:
    'Diese Anwendung hat einen Typ (llama.cpp oder vllm-sr), der System One nicht umwandeln kann. Ändern Sie zuerst den Typ, oder wählen Sie Automatisch oder Durchreichen.',
  errorRuntimeSpecSystemOneTranslateUnsupported:
    'Die Umwandlung von System One ist für die Art dieses Servers (llama.cpp oder vllm-sr) nicht verfügbar. Wählen Sie Automatisch oder Durchreichen.',
  errorRuntimeCoresidencyPairInvalid: 'Ungültiges Koresidenz-Paar',
  errorRuntimeCoresidencyModeInvalid: 'Ungültiger Koresidenz-Modus',
  errorServerGpuBudgetInvalid: 'Ungültiges GPU-Budget',
  errorServerRuntimeLimitInvalid: 'Ungültiges Prozess-Limit',
  errorApplicationManagedRuntimeOnly: 'Dieser Server akzeptiert nur agent-gesteuerte Anwendungen',
  errorApplicationServerAgentExists: 'Dieser Server hat bereits eine Server-Agent-Anwendung',
  errorBenchmarkAlreadyRunning: 'Auf diesem Server läuft bereits ein Benchmark.',
  errorBenchmarkServerInUse:
    'Der Server wird gerade verwendet; bitte erneut versuchen, wenn er frei ist.',
  errorBenchmarkNoModels: 'Keine Modelle zum Benchmarken.',
  errorBenchmarkRequestFailed:
    'Der Lauf konnte nicht gestartet werden: Beim Lesen der gespeicherten Konfiguration ist ein interner Fehler aufgetreten. Bitte erneut versuchen.',
  // The starters' four refusals before the reservation (images-only, audio-only,
  // agent ensure unsupported, spec force-stopped). The model list shows the same
  // sentences as the tooltip of a disabled Load action.
  errorBenchmarkImagesOnly:
    'Dieses Modell erzeugt nur Bilder: Seine API-Varianten nennen openai_images, aber weder openai noch anthropic. Die Ermittlung der Kontextgröße und die Messungen von Geschwindigkeit, Kapazität und Vision senden einen Chat-Prompt, den ein Bildmodell nicht beantwortet, und werden deshalb nicht gestartet. Auch „Laden“ ist nur möglich, wenn der Server-Agent das Modell startet. Ein Lauf über eine Anwendung oder einen Server wird so abgelehnt, wenn jedes seiner Modelle nur Bilder erzeugt.',
  errorBenchmarkDecisionsOnly:
    'Dieses Modell liefert nur Entscheidungen: Seine API-Varianten nennen decisions, aber weder openai noch anthropic. Geschwindigkeit, Kapazität, Beide, Vision und die Ermittlung der Kontextgröße senden einen Chat-Prompt, den ein reines Entscheidungsmodell nicht beantwortet, und werden deshalb nicht gestartet. Auch „Laden“ ist nur möglich, wenn der Server-Agent das Modell startet.',
  errorBenchmarkAudioOnly:
    'Dieses Modell stellt nur Audio bereit: Seine API-Varianten nennen openai_audio, aber weder openai noch anthropic. Geschwindigkeit, Kapazität und Beide messen seine Audio-Leistung. Die Ermittlung der Kontextgröße und die Vision-Messung senden dagegen einen Chat-Prompt, den ein reines Audio-Modell nicht beantwortet, und werden deshalb nicht gestartet. Auch „Laden“ ist nur möglich, wenn der Server-Agent das Modell startet. Eine Vision-Messung über eine Anwendung oder einen Server wird so abgelehnt, wenn jedes ihrer Modelle nur Audio bereitstellt.',
  // Not one of the four starter refusals above: 409 benchmark.speech_unavailable,
  // answered when nothing in the scope can be measured as audio (a speech run with
  // no model that synthesizes, or a speed, capacity or both run whose audio-only
  // models have no speech or transcription verdict yet or clone without a preset
  // voice). It refuses a run, so no disabled Load action shows it.
  errorBenchmarkSpeechUnavailable:
    'In diesem Lauf lässt sich nichts als Audio messen. Die Sprachmessung braucht ein Modell, das Sprache synthetisiert; ein Stimmklon-Modell, das keine vorgegebene Stimme nennt, braucht eine Referenzstimme und wird nicht gemessen. Geschwindigkeit, Kapazität und Beide messen ein reines Audio-Modell erst, wenn es ein Sprach- oder Transkriptions-Urteil hat und, als Stimmklon-Modell, eine vorgegebene Stimme nennt. Ein Lauf über eine Anwendung oder einen Server wird so abgelehnt, wenn sich keines seiner Modelle messen lässt, auch wenn die übrigen nur Bilder erzeugen.',
  errorBenchmarkAgentEnsureUnsupported:
    'Dieses Modell erzeugt nur Bilder oder stellt nur Audio bereit und lässt sich deshalb nur laden, indem der Agent es ohne Chat-Prompt startet. Das kann erst ein Agent mit der Fähigkeit runtime_ensure (Agent 0.8.0 oder neuer). Der Agent dieses Servers meldet sie nicht: Er ist älter, oder er hat sich seit dem Neustart des Gateways noch nicht gemeldet. Aktualisieren Sie den Agenten, oder versuchen Sie es erneut, sobald er sich gemeldet hat.',
  errorBenchmarkSpecForceStopped:
    'Die Startkonfiguration dieses Modells hat die Admin-Übersteuerung „Stopp erzwingen“ (force_stopped), und Laden hebt keine Übersteuerung auf. Heben Sie sie zuerst auf („Übersteuerung aufheben“ im Reiter „Live-Status“ der Anwendung) und laden Sie das Modell dann erneut.',
  // The VRAM benchmark's own refusals (benchmark.vram_*). Each names a
  // condition under which the isolation the run promises cannot be achieved
  // by any gateway-side write, which is why it refuses rather than degrading.
  // Its benchmark.agent_ensure_unsupported refusal is not one of them: that
  // code uses the shared errorBenchmarkAgentEnsureUnsupported label above.
  errorBenchmarkVramNotAgentManaged:
    'Dieses Modell wird nicht als agent-gesteuerter Prozess betrieben und kann daher für eine VRAM-Messung nicht isoliert werden.',
  errorBenchmarkVramIsolationUnavailable:
    'Der Agent dieses Servers wendet keine Laufzeitkonfiguration vom Gateway an (Dateimodus oder fehlende Fähigkeit), eine Isolierung würde also nichts stoppen.',
  errorBenchmarkVramNoGpuSamples:
    'Dieser Server meldet keine GPU, es gibt also kein VRAM zu messen.',
  errorBenchmarkVramIsolationBlocked:
    'Eine Startvorgabe steht der Isolierung im Weg (bestehende Admin-Übersteuerung oder ein angepinntes Nachbarmodell). Die Meldung nennt die betroffene Startvorgabe.',
  errorBenchmarkVramDeclaredGpuMissing:
    'Die Startvorgabe deklariert eine GPU, die dieser Server nicht meldet. Eine Karte, die der Lauf nicht sehen kann, hält niemals still: er könnte kein Ergebnis liefern. Die Meldung nennt den Index; korrigieren Sie die GPU-Zeilen der Startvorgabe.',
  errorRuntimeSpecServerBenchmarking:
    'Auf diesem Server läuft gerade ein Benchmark. Eine Änderung an einer Startvorgabe – insbesondere eine Admin-Übersteuerung – oder ein Starten oder Stoppen eines Modells würde dessen Messung verfälschen. Warten Sie, bis der Lauf fertig ist, oder brechen Sie ihn ab.',
  errorRuntimeSpecConfigFilesInvalid:
    'Ungültige Konfigurationsdateien: Jeder Name muss ein einzelner, eindeutiger Dateiname sein (keine Pfadtrenner, „.“ oder „..“, Doppelpunkt, Steuerzeichen), höchstens 16 Dateien zu je 64 KiB, und der Inhalt darf weder ${API_TOKEN} noch ${AGENT_ENV:…} enthalten.',
  errorRuntimeSpecLogFilesInvalid:
    'Ungültige Log-Dateien: höchstens 4 Einträge; jeder Name aus 1 bis 32 Zeichen A–Z, a–z, 0–9, „.“, „_“ oder „-“, eindeutig ohne Rücksicht auf Groß- und Kleinschreibung und nicht „process“; jeder Pfad nicht leer, höchstens 1024 Bytes, absolut oder beginnend mit ${CONFIG_DIR} und einem Pfadtrenner, ohne Steuerzeichen und ohne ${API_TOKEN} oder ${AGENT_ENV:…}.',
  errorRuntimeSpecInstancesInvalid:
    'Ungültige Instanzeinstellungen: Mindest- und Höchstanzahl müssen ganze Zahlen von 0 bis 64 sein, die Mindestanzahl darf eine gesetzte Höchstanzahl nicht übersteigen, und die parallelen Anfragen pro Instanz müssen eine ganze Zahl von 1 bis 1024 sein.',
  errorRuntimeSpecInstancesNeedEphemeralPort:
    'Mehrere Instanzen brauchen Listen-Port 0: Jede Instanz lauscht auf ihrem eigenen Port, den der Agent wählt.',
  // Die Ablehnungen von „Starten“ und „Stoppen“ im Live-Status: die eigenen
  // Codes des Gateways und die durchgereichten des Agenten.
  errorRuntimeAdminStopped:
    'Das Modell ist als gestoppt angeheftet (Übersteuerung „Stopp erzwingen“). Erst die Übersteuerung aufheben, dann starten.',
  errorRuntimeMaxInstancesReached:
    'Alle Instanzen, die diese Startvorgabe erlaubt, sind bereits belegt (laufen, starten oder fahren noch herunter). Abwarten, bis eine heruntergefahren ist, oder die Höchstanzahl Instanzen anheben.',
  errorRuntimeAgentFeatureMissing:
    'Der Agent dieses Servers kennt eine Funktion nicht, die diese Aktion braucht. Den Agenten aktualisieren.',
  errorRuntimeAgentFeatureMissingNamed: (feature: string) =>
    `Der Agent dieses Servers kennt die Funktion „${feature}“ nicht, die diese Aktion braucht. Den Agenten aktualisieren.`,
  errorRuntimeAgentUnavailable:
    'Der Agent dieses Servers ist nicht erreichbar oder hat sich seit dem Start des Gateways nicht gemeldet.',
  errorRuntimeAgentTimeout: 'Der Agent hat nicht rechtzeitig geantwortet. Später erneut versuchen.',
  errorRuntimeAgentError: 'Der Agent hat die Anfrage mit einem unerwarteten Fehler abgelehnt.',
  errorRuntimeInstanceInvalid:
    'Ungültige Instanz: Der Index muss eine ganze Zahl von 0 bis 63 sein.',
  errorRuntimeActionFailed:
    'Das Gateway konnte keine Instanz zum Starten auswählen (Lesefehler). Erneut versuchen.',
  errorRuntimeInstanceNoCapacity:
    'Auf dem Server ist kein Platz für eine weitere Instanz dieses Modells (VRAM, RAM oder Prozessgrenze).',
  errorRuntimeInstanceDemandUnknown:
    'Der Bedarf einer laufenden Instanz ist noch nicht gemessen. In ein paar Sekunden erneut versuchen.',
  errorRuntimeInstanceProtected:
    'Diese Instanz hält die Startvorgabe am Laufen (Mindestanzahl Instanzen, „Angeheftet“ oder „Start erzwingen“); der Agent würde sie sofort wieder starten.',
  errorRuntimeInstanceNotHighest:
    'Eine höhere Instanz dieses Modells läuft oder wird noch geleert. Instanzen werden von der höchsten an gestoppt.',
  errorRuntimeModelNotManaged:
    'Der Agent verwaltet dieses Modell oder diese Instanz nicht (mehr). Die Statuszeilen zeigen den aktuellen Stand.',
  errorRuntimeAdmissionBlocked:
    'Der Agent kann das Modell gerade nicht zulassen (z. B. eine Übersteuerung oder fehlender Platz).',
  errorRuntimeStartTimeout:
    'Das Modell ist innerhalb seiner Startzeitgrenze nicht betriebsbereit geworden.',
  errorRuntimeStartFailed:
    'Das Modell konnte nicht gestartet werden. Die Logs der Zeile zeigen, warum.',
  errorRuntimeNotPermitted: 'Der Agent hat den Start dieses Modells nicht zugelassen.',
  errorRuntimeUpstreamGone: 'Der Agent konnte die Anfrage nicht abschließen.',
  errorClusterMemberModeInvalid: 'Der Mitgliedsmodus muss „automatisch“ oder „manuell“ sein.',
  errorClusterNetworkInvalid:
    'Das Cluster-Netz muss „Mesh“ oder „LAN“ sein (oder leer für den Standard).',
  errorClusterTransportInvalid:
    'Der RPC-Transport muss „direkt“ oder „Relay“ sein (oder leer für den Standard).',
  errorClusterTypeInvalid: 'Ein Cluster-Head muss eine llama.cpp-Runtime-Spezifikation sein.',
  errorClusterRpcPlaceholderMissing:
    'Ein Cluster-Head braucht ${RPC_SERVERS} als Wert von --rpc in den Argumenten oder von LLAMA_ARG_RPC in der Umgebung.',
  errorClusterRpcTwice:
    'Die RPC-Server genau einmal setzen: ${RPC_SERVERS} einmal, entweder über --rpc oder LLAMA_ARG_RPC, nie beides.',
  errorClusterRpcPlaceholderWithoutCluster:
    '${RPC_SERVERS} und ${RPC_DEVICES} setzen den Cluster-Modus voraus.',
  errorClusterDeviceListMissingRpc:
    'Die Geräteliste eines Cluster-Heads muss die RPC-Geräte mit ${DEVICES} oder ${RPC_DEVICES} nennen, sonst werden die Mitglieder nie genutzt.',
  errorClusterDeviceOrder:
    'Die Geräteliste wird geparst, bevor die RPC-Server existieren: --device nach --rpc in die Argumente schreiben oder die RPC-Server über LLAMA_ARG_RPC setzen.',
  errorClusterMembersRequired: 'Ein Cluster-Head braucht mindestens ein Mitglied.',
  errorClusterHeadReplicable:
    'Ein Cluster-Head kann nicht replizierbar sein: jedes Mitglied bedient genau einen Head.',
  errorClusterStartupTimeoutRequired:
    'Ein Cluster-Head braucht ein explizit gesetztes „Start-Timeout (s)“.',
  errorClusterMemberServerTwice:
    'Ein Server kann nur einmal Mitglied eines Heads sein; die GPUs in einem Mitglied zusammenfassen.',
  errorClusterMemberOnHeadServer:
    'Ein Mitglied muss auf einem anderen Server als sein Head laufen.',
  errorClusterMemberSpecTaken:
    'Die Mitglieds-Spezifikation bedient bereits einen anderen Cluster-Head.',
  errorClusterMemberSpecDisabled: 'Die Mitglieds-Spezifikation ist deaktiviert.',
  errorClusterMemberRpcDisabled:
    'Der Server bietet in seinen Runtime-Einstellungen keine RPC-Mitgliedschaft an.',
  errorClusterMemberNoMatchingBinary:
    'Der Mitglieds-Server hat keinen ggml-rpc-server mit dem RPC-Protokoll oder der Version des Head-Binaries.',
  errorClusterVersionMismatch:
    'RPC-Protokoll oder Version des Mitglieds-Binaries weichen von denen des Head-Binaries ab.',
  errorClusterMeshUnavailable:
    'Ein Mesh-Cluster braucht NetBird mit Tracking-Gruppe und bekannter Mesh-IP bei Head und allen Mitgliedern.',
  errorClusterLanAddressRequired:
    'Ein LAN-Cluster braucht auf jedem Server eine LAN-Adresse: das Feld „LAN-Adresse“ im Server-Formular; auf Servern ohne NetBird genügt die Domain.',
  errorClusterDirectUnavailable:
    'Direkter Transport im Mesh-Cluster braucht NetBird-Richtlinienverwaltung mit aktivem Deny-by-default und die als deaktiviert gesehene Default-Richtlinie; stattdessen Relay verwenden.',
  errorClusterMemberBudgetRequired:
    'Ein Mitglied auf einer Apple-GPU braucht ein GPU-Budget auf seinem Server.',
  errorClusterTensorSplitRequired:
    'Ein Head mit einem Mitglied auf einer GPU, deren VRAM der Agent nicht messen kann, braucht --tensor-split.',
  errorClusterHeadBinaryVersionUnknown:
    'Version und RPC-Protokoll des Head-Binaries sind unbekannt. Im Tab „Binaries“ seine Version eintragen.',
  errorClusterPortExhausted:
    'Auf dem Mitglieds-Server ist im RPC-Portbereich 26000-26999 kein Port mehr frei.',
  errorClusterFlagEqualsForm:
    'Cluster-Flags in den Argumenten müssen als getrennte Tokens stehen (--rpc ${RPC_SERVERS}), nicht in der Form --rpc=…',
  errorRuntimeSpecPortConflictsRpcMember:
    'Der feste Port liegt im RPC-Portbereich 26000-26999 und kollidiert mit einem RPC-Mitglied auf diesem Server.',
  runtimeSpecExecutionMode: 'Ausführung',
  runtimeSpecExecutionModeNative: 'Nativ',
  runtimeSpecExecutionModeWSL: 'WSL (Linux unter Windows)',
  runtimeSpecWSLDistro: 'WSL-Distribution',
  runtimeSpecWSLHint:
    'Programmpfad und Arbeitsverzeichnis sind Linux-Pfade innerhalb der WSL-Distribution. Der Agent muss das Programm als Eintrag wsl://<Distro>/<Pfad> in runtime_allowed_binaries freigeben (Arbeitsverzeichnisse optional in runtime_allowed_dirs). Unter Windows networkingMode=mirrored im Abschnitt [wsl2] der .wslconfig setzen (danach wsl --shutdown): Der Agent erreicht das Modell unter 127.0.0.1 von Windows aus, und im Standard-NAT-Modus wurde dieser Port im Test nicht weitergeleitet; die Spezifikation bleibt dann bis zum Start-Timeout auf „Startet…“.',
  runtimeSpecWSLAgentUnsupported:
    'Dieser Agent unterstützt WSL nicht (runtime_exec_wsl fehlt). Die Spezifikation wird gespeichert, aber nicht an den Agenten übertragen.',
  runtimeSpecBinaryLinux: 'Programmpfad (Linux-Pfad in WSL)',
  runtimeSpecWorkDirLinux: 'Arbeitsverzeichnis (Linux-Pfad in WSL)',
  runtimeExecutionWSL: 'WSL2',
  runtimeStatusVRAMFromVM: 'VRAM der WSL-VM zugerechnet',
  errorRuntimeSpecExecutionModeInvalid: 'Die Ausführung muss nativ oder WSL sein.',
  runtimeSpecProcessTree: 'Prozessbaum',
  runtimeSpecProcessTreeDirect: 'Direkt (einzelner Prozess)',
  runtimeSpecProcessTreeJob: 'Windows-Job (gesamter Prozessbaum)',
  runtimeSpecProcessTreeHint:
    'Nur Windows: Im Job-Modus startet der Agent das Programm in einem Windows-Job-Objekt und beendet beim Stoppen den gesamten Prozessbaum (z. B. strata.cmd samt Kindprozessen); RAM und VRAM werden dem ganzen Baum zugerechnet. Unter Linux und macOS hat die Einstellung keine Wirkung. Erfordert Agent 0.21.0 oder neuer.',
  runtimeSpecAgentNoGpuMainLast:
    'Der verbundene Agent meldet „runtime_gpu_main_last“ nicht: Er ersetzt ${HOST_GPU_IDS_MAIN_LAST} nicht, der Platzhalter bleibt wörtlich stehen.',
  runtimeProcessTreeAgentUnsupportedWarning:
    'Mindestens eine Spezifikation nutzt den Windows-Job-Prozessbaum, aber der Agent dieses Servers unterstützt ihn nicht (er läuft nicht unter Windows oder meldet die Fähigkeit „runtime_process_tree_job“ nicht). Er startet die Spezifikation direkt, sodass beim Stoppen Kindprozesse der Engine weiterlaufen können. Aktualisiere den Agenten oder stelle den Prozessbaum auf „direct“.',
  runtimeProcessTreeAgentUnknownWarning:
    'Mindestens eine Spezifikation nutzt den Windows-Job-Prozessbaum, aber für den Agenten dieses Servers liegen noch keine Fähigkeiten vor (er hat noch nichts gemeldet). Ob er den Job-Modus unterstützt, lässt sich erst nach seinem ersten Bericht prüfen.',
  errorRuntimeSpecProcessTreeInvalid: 'Der Prozessbaum-Modus muss „direct“ oder „job“ sein.',
  errorRuntimeSpecProcessTreeUnsupported:
    'Der Job-Prozessbaum wird vom Agenten dieser Spezifikation nicht unterstützt: Der Agent läuft nicht unter Windows, seine Version ist älter als 0.21.0 oder er meldet die Fähigkeit „runtime_process_tree_job“ nicht. Eine bereits als Job gespeicherte Spezifikation lässt sich weiterhin speichern; nur der Wechsel in den Job-Modus wird abgelehnt.',
  errorRuntimeSpecWSLDistroInvalid: 'Der Name der WSL-Distribution ist ungültig.',
  errorRuntimeSpecWSLPathNotLinux:
    'Im WSL-Modus müssen Programmpfad und Arbeitsverzeichnis absolute Linux-Pfade sein.',
  errorRuntimeSpecWSLClusterUnsupported:
    'Cluster-Spezifikationen können nicht in WSL ausgeführt werden.',
  errorRuntimeSpecDeviceBackendInvalid:
    'Das Geräte-Backend muss auto, cuda, rocm, vulkan, metal oder sycl sein.',
  errorRuntimeSpecMemberFlagReserved:
    '-H/--host, -p/--port, -d/--device und -c/--cache setzt der Agent und sind in Mitglieds-Argumenten nicht erlaubt.',
  errorRuntimeSpecMemberVramEstimateRequired:
    'Für jede GPU, deren VRAM der Agent nicht messen kann (nicht NVIDIA, außer AMD unter Linux mit dem Backend ROCm oder auto), ist eine VRAM-Schätzung nötig.',
  errorRpcMemberSpecNotFound: 'RPC-Mitglieds-Spezifikation nicht gefunden.',
  errorRpcMemberSpecRequestFailed:
    'Die Anfrage zur RPC-Mitglieds-Spezifikation ist fehlgeschlagen.',
  errorBinaryPathInvalid: 'Der Pfad muss ein absoluter Pfad mit höchstens 4096 Zeichen sein.',
  errorBinaryKindInvalid: 'Die Art muss „llama-server“, „ggml-rpc-server“ oder „Sonstige“ sein.',
  errorBinaryVersionInvalid: 'Version, Build und Commit dürfen höchstens 256 Zeichen lang sein.',
  errorBinaryNotFound: 'Binary auf diesem Server nicht gefunden.',
  errorBinaryAgentOwned:
    'Der Agent meldet dieses Binary; nur die Versionsüberschreibung ist änderbar.',
  errorBinaryRequestFailed: 'Die Binary-Anfrage ist fehlgeschlagen.',
  errorSettingsNetbirdDirectClusterExists:
    'Ein direkter Mesh-RPC-Cluster existiert. Auf Relay umstellen oder entfernen, bevor Richtlinienverwaltung, Standard-Sperre oder deren Durchsetzung abgeschaltet wird.',
  errorServerLanAddressInvalid: 'Die LAN-Adresse muss leer oder eine IPv4-Adresse sein.',
  errorServerLanSourceInvalid: 'Die Quelle der LAN-Adresse ist ungültig.',
  errorServerLanInterfaceRequired: 'Für diese Quelle muss eine Schnittstelle gewählt werden.',
  errorClusterLanInterfaceMissing:
    'Die gewählte LAN-Schnittstelle eines Mitglieds wird vom Agent nicht gemeldet.',
  errorClusterLanAckRequired:
    'Direkter Transport in einem LAN-Cluster legt den RPC-Port jedes Mitglieds ohne Authentifizierung offen; im Bereich „RPC-Cluster“ des Heads die Offenlegung bestätigen.',
  errorClusterMemberInUse: 'Das Mitglied wird von einem Cluster-Head verwendet.',
  rpcTab: 'RPC',
  rpcTabIntro:
    'Dieser Server als RPC-Mitglied eines llama.cpp-Clusters: Angebot, manuelle Mitglieds-Spezifikationen und der Live-Zustand der Mitglieder.',
  rpcServerSettingsTitle: 'RPC-Einstellungen des Servers',
  rpcMemberEnabledLabel: 'Als automatisches RPC-Mitglied anbieten',
  rpcAllowedHeadGroups: 'Erlaubte Head-Gruppen',
  rpcAllowedHeadGroupsDefault: 'Keine Auswahl: gilt für die eigenen Admin-Gruppen dieses Servers.',
  rpcAllowedHeadGroupUnlisted: (id: string) => `Gruppe ${id} (nicht einsehbar)`,
  rpcSettingsSave: 'RPC-Einstellungen speichern',
  rpcSettingsSaved: 'RPC-Einstellungen gespeichert.',
  rpcSettingsNoChanges: 'Keine Änderungen zu speichern.',
  rpcManualMembersTitle: 'Manuelle Mitglieds-Spezifikationen',
  rpcManualMembersEmpty: 'Keine manuellen Mitglieds-Spezifikationen.',
  rpcMemberAdd: 'Mitglieds-Spezifikation hinzufügen',
  rpcMemberEditTitle: 'Mitglieds-Spezifikation bearbeiten',
  rpcMemberNewTitle: 'Neue Mitglieds-Spezifikation',
  rpcMemberCpu: 'CPU-Mitglied',
  rpcMemberEnabled: 'Aktiviert',
  rpcMemberBinary: 'Pfad zum ggml-rpc-server (absolut)',
  rpcMemberCache: 'RPC-Cache aktivieren',
  rpcMemberBackend: 'Geräte-Backend',
  rpcMemberGpuRow: (n: number) => `GPU-Zeile ${n}`,
  rpcMemberGpuVram: 'VRAM-Schätzung (MB)',
  rpcMemberGpuHint:
    'Ohne GPU-Zeilen läuft das Mitglied auf der CPU. Die Reihenfolge der Zeilen ist die Reihenfolge der Geräte.',
  rpcMemberArgsHint: 'Ein Argument pro Zeile. -H, -p, -d und -c setzt der Agent.',
  rpcMemberUsedBy: 'Verwendet von Head',
  rpcMemberDeleteTitle: 'Mitglieds-Spezifikation löschen',
  rpcMemberDeleteBody: 'Diese Mitglieds-Spezifikation wirklich löschen?',
  rpcMemberSaved: 'Mitglieds-Spezifikation gespeichert.',
  rpcMemberDeleted: 'Mitglieds-Spezifikation gelöscht.',
  rpcStatusTitle: 'Mitglieder im Betrieb',
  rpcStatusEmpty: 'Keine RPC-Mitglieder aktiv.',
  rpcStatusNotHeld: 'frei',
  rpcStatusHeldElsewhere: 'gehalten',
  rpcStatusProtocol: 'Protokoll',
  rpcStatusVram: 'VRAM (effektiv)',
  rpcStatusRam: 'RAM (effektiv)',
  rpcStatusBindMismatch: 'Bind-Abweichung',
  rpcStatusBreaches: 'Verstöße',
  rpcStatusOccupancy: 'Belegung',
  rpcStatusId: 'ID',
  rpcStatusHeadServer: 'Head-Server',
  rpcStatusHeadModel: 'Modellname',
  agentClockOffset: 'Uhrabweichung des Agents',
  agentClockOffsetUnknown: 'unbekannt',
  agentClockOffsetWarnLabel: 'Uhrabweichung über 2 s',
  agentClockOffsetHelp:
    'Diagnosewert: Zeitstempel der letzten Telemetrie des Agents minus Empfangszeit am Gateway, inklusive Übertragungszeit; positiv heißt, die Uhr des Agents geht vor. Die Energiezuordnung liest die Messwerte jedes Hosts nach seinen eigenen Zeitstempeln, eine große Abweichung verschiebt also das Fenster, über das sein Anteil gerechnet wird. Unbekannt, bis der Agent nach einem Gateway-Start gemeldet hat.',
  agentClockOffsetWarn:
    'Mehr als 2 s: die Uhr dieses Hosts synchronisieren (NTP), sonst kann sein Energieanteil auf die Schätzung zurückfallen.',
  serverNetbirdIpLabel: 'NetBird-IP (Mesh)',
  serverLanAddressLabel: 'LAN-Adresse',
  serverLanAddressHelp: 'Optionale IPv4-Adresse dieses Servers im LAN; Grundlage für LAN-Cluster.',
  serverLanBindOnlyLabel: 'RPC-Mitglieder nur auf dieser Adresse lauschen lassen',
  serverLanBindOnlyHelp: 'Ohne diese Option lauschen LAN-Mitglieder auf allen Adressen (0.0.0.0).',
  serverLanSourceLabel: 'Quelle der LAN-Adresse',
  serverLanSourceHelp:
    'Welche Adresse dieses Servers LAN-Cluster verwenden: automatisch, eine vom Agent gemeldete Schnittstelle oder eine feste IPv4-Adresse.',
  serverLanSourceAuto: (address: string, iface: string) =>
    iface ? `Automatisch – ${address} (${iface})` : `Automatisch – ${address}`,
  serverLanSourceAutoDomain: (domain: string) => `Automatisch – Hostname ${domain}`,
  serverLanSourceAutoNone: 'Automatisch – nicht auflösbar',
  serverLanSourceManual: 'Feste Adresse (manuell)',
  serverLanInterfaceVirtual: 'virtuell',
  serverLanInterfaceMissing: 'fehlt',
  serverLanFallbackWarning: (missing: string, address: string) =>
    `Die gewählte Schnittstelle ${missing} wurde vom Agent nicht gemeldet. Ersatzweise wird ${address || 'keine Adresse'} verwendet.`,
  serverLanFallbackWarningUnnamed: (target: string) =>
    `Die gewählte Schnittstelle wurde vom Agent nicht gemeldet. Ersatzweise wird ${target || 'keine Adresse'} verwendet.`,
  serverLanAgentKeyHint:
    'Die Schnittstellen sind nur über ihren Namen erkennbar. Mit einem agent_key in der Agent-Konfiguration bleibt die Auswahl auch nach einer Umbenennung stabil.',
  serverLanNotReportedHint:
    'Der Agent hat keine Schnittstellen gemeldet (kein Agent, noch nicht verbunden oder zu alt). Es stehen nur „Automatisch“ und die manuelle Adresse zur Auswahl.',
  serverLanAddressChangesTitle: 'Letzte Adresswechsel',
  serverLanAddressChangeEntry: (
    from: string,
    to: string,
    at: string,
    cluster: string,
    relaunched: boolean,
  ) =>
    `${at}: ${from || '—'} → ${to || '—'} (${cluster}, ${relaunched ? 'Cluster neu gestartet' : 'Cluster nicht neu gestartet'})`,
  serverLanAddressChangeUnnamedCluster: 'ein Cluster',
  errorClusterStartFailed:
    'Der Cluster konnte nicht gestartet werden. Die Logs der Mitglieder und des Heads zeigen den Grund.',
  errorClusterUnavailable:
    'Der Cluster ist gerade nicht verfügbar (ein Mitglied ist nicht erreichbar oder nicht bereit).',
  errorClusterMemberUnused: 'Ein Mitglied des Clusters wird vom Head nicht genutzt.',
  errorClusterAgentTooOld:
    'Der Agent auf Head oder Mitglied ist zu alt für RPC-Cluster. Agent aktualisieren.',
  errorClusterAddressUnknown: 'Die Adresse eines Mitglieds ist unbekannt.',
  errorClusterMemberConsentWithdrawn: 'Die Freigabe eines Mitglieds wurde widerrufen.',
  errorClusterMemberDisabled: 'Ein Mitglied ist deaktiviert.',
  errorClusterMemberMissing: 'Ein Mitglied existiert nicht mehr.',
  errorClusterMemberSpecInvalid: 'Die Mitglieds-Spezifikation ist ungültig.',
  errorClusterMemberUnmanaged: 'Ein Mitglied hat keinen verwalteten Agent.',
  errorClusterPortUnknown: 'Der Port eines Mitglieds ist noch unbekannt.',
  errorRuntimeConfigAgentFeaturesPending: 'Die Funktionen des Agents sind noch nicht gemeldet.',
  clusterTotalLabel: 'Cluster',
  clusterOwnValue: 'Eigener Wert',
  clusterBreakdown: 'Aufschlüsselung',
  clusterBreakdownFor: (axis: string, model: string) => `${axis}-Aufschlüsselung: ${model}`,
  clusterBreakdownHead: 'Head',
  clusterBreakdownCpu: 'CPU',
  clusterBreakdownStale: 'veraltet',
  clusterIncompleteTooltip: 'Mindestwert: bei diesen Mitgliedern fehlt ein Wert',
  clusterIncompleteHidden: 'Mindestwert: bei einem nicht sichtbaren Mitglied fehlt ein Wert',
  clusterIncompleteHead: 'Mindestwert: der eigene Wert des Heads fehlt',
  clusterIncompleteNeutral: 'Mindestwert: mindestens diese Summe',
  binariesTab: 'Binaries',
  binariesIntro:
    'Die Runtime-Binaries dieses Servers (llama-server, ggml-rpc-server, vLLM u. a.), nativ oder in WSL: vom Agent gemeldete (nur die Version lässt sich überschreiben) und von Hand ergänzte.',
  binariesEmpty: 'Keine Binaries bekannt.',
  binariesAdd: 'Binary hinzufügen',
  binariesNewTitle: 'Neues Binary',
  binariesEditTitle: 'Binary bearbeiten',
  binariesOverrideTitle: 'Version überschreiben',
  binariesPath: 'Pfad',
  binariesKind: 'Art',
  binariesKindLlamaServer: 'llama-server',
  binariesKindRpcServer: 'ggml-rpc-server',
  binariesKindVllm: 'vLLM',
  binariesKindOther: 'Sonstige',
  binariesColExecution: 'Ausführung',
  binariesVersion: 'Version',
  binariesBuild: 'Build',
  binariesCommit: 'Commit',
  binariesSource: 'Quelle',
  binariesSourceAgent: 'Agent',
  binariesSourceManual: 'Manuell',
  binariesOverride: 'Versions-Override (leer = Erkennung nutzen)',
  binariesOverrideAction: 'Version überschreiben',
  binariesOverridden: 'überschrieben',
  binariesEdit: 'Binary bearbeiten',
  binariesDelete: 'Binary entfernen',
  binariesDeleteTitle: 'Binary entfernen?',
  binariesDeleteConfirm: 'Entfernen',
  binariesVersionUnknown: 'Version unbekannt',
  binariesRpcProtocol: 'RPC-Protokoll',
  binariesNotAllowed: 'Vom Agent nicht erlaubt',
  binariesSaved: 'Binary gespeichert.',
  binariesDeleted: 'Binary entfernt.',
  binariesLoadFailed: 'Die Binaries konnten nicht geladen werden.',
  binaryPickerHint: 'Aus dem Bestand des Servers wählen oder einen Pfad eingeben.',
  clusterMembersMatchingBinary: (version: string) =>
    `Mitglieder nutzen den passenden ggml-rpc-server (Head-Binary: ${version}).`,
  clusterWithheldTitle: 'Dieser Cluster-Head wird nicht an seinen Agent gesendet',
  clusterStatusTitle: 'Cluster-Status',
  clusterStateCold: 'Nicht gestartet',
  clusterStateForming: 'Cluster startet',
  clusterStateFormed: 'Cluster steht',
  clusterStateCoolingDown: 'Cluster pausiert nach Fehler',
  clusterStateInvalid: 'Cluster ungültig',
  clusterPhaseMembersStarting: 'Mitglieder starten',
  clusterPhaseMembersReady: 'Mitglieder bereit',
  clusterPhaseHeadStarting: 'Head startet',
  clusterPhaseFormed: 'Cluster steht',
  clusterMemberStatePending: 'wartet',
  clusterMemberStateStarting: 'startet',
  clusterMemberStateReady: 'bereit',
  clusterMemberStateHeld: 'gehalten',
  clusterMemberStateFailed: 'fehlgeschlagen',
  clusterStatusMemberHidden: (n: number) => `Mitglied ${n} (nicht sichtbar)`,
  clusterStatusHead: 'Head',
  clusterStartRequested: 'Start angefordert…',
  clusterCooldownUntil: (time: string) => `Neuer Start frühestens ab ${time}`,
  clusterLastFailure: (code: string, where: string) => `Letzter Fehler (${where}): ${code}`,
  clusterBreachesTitle: 'Richtlinienverstöße der Mitglieder',
  clusterBreachPeer: (member: string, peer: string, at: string) => {
    const details = (at ? [peer, at] : [peer]).join(', ');
    return `${member}: ein nicht erlaubter Peer hat sich verbunden (${details})`;
  },
  clusterBreachForeignHold: (member: string, at: string) => {
    const since = at ? ` (seit ${at})` : '';
    return `${member}: wird von einem anderen Head gehalten${since}`;
  },
  clusterBreachHidden: (member: string) => `${member}: ein Verstoß wurde gemeldet`,
  clusterBreachOther: (member: string, kind: string) => `${member}: Verstoß (${kind})`,
  clusterAddressChangesTitle: 'Adresswechsel',
  clusterAddressChangeMember: (
    server: string,
    from: string,
    to: string,
    at: string,
    relaunched: boolean,
  ) =>
    `${server}: LAN-Adresse ${from || '—'} → ${to || '—'} (${at}${relaunched ? ', neu gestartet' : ', nicht neu gestartet'})`,
  clusterAddressChangeHead: (
    server: string,
    from: string,
    to: string,
    at: string,
    relaunched: boolean,
  ) =>
    `Head ${server}: LAN-Adresse ${from || '—'} → ${to || '—'} (${at}${relaunched ? ', neu gestartet' : ', nicht neu gestartet'})`,
  clusterBreachesCount: (n: number) => `Verstöße: ${n}`,
  clusterPeaksTitle: 'Gespeicherte Spitzenwerte über dem Budget',
  clusterPeaksHint:
    'Der nächste Start dieser Mitglieder wird abgelehnt, bis das Budget erhöht, die Aufteilung geändert oder die gespeicherte Nutzung zurückgesetzt wird.',
  clusterPeakVram: (member: string, gpu: number, storedMb: number, ceilingMb: number) =>
    `${member}, GPU ${gpu}: ${storedMb} MB VRAM gespeichert, Limit ${ceilingMb} MB (GPU-Budget, ohne Budget der Kartenspeicher)`,
  clusterPeakRam: (member: string, storedMb: number, ceilingMb: number) =>
    `${member}: ${storedMb} MB RAM gespeichert, Speicher des Hosts ${ceilingMb} MB`,
  clusterPeakHidden: (member: string) =>
    `${member}: ein gespeicherter Spitzenwert liegt über dem Budget`,
  clusterPeaksCount: (n: number) => `Über Budget: ${n}`,
  runtimeStopClusterTitle: (name: string) => `${name} stoppen?`,
  runtimeStopClusterBody:
    'Der Head wird gestoppt. Ohne die Option unten laufen die Mitglieder noch kurz weiter.',
  runtimeStopMembersToo: 'Mitglieder ebenfalls stoppen',
  errorClusterConfigUnacknowledged:
    'Die Cluster-Konfiguration wurde vom Agent nicht bestätigt. Agent und Gateway prüfen.',
  errorClusterHeadDisabled: 'Der Cluster-Head ist deaktiviert.',
  errorClusterStartCancelled: 'Der Cluster-Start wurde abgebrochen.',
  errorClusterStopping:
    'Der Cluster wird gerade gestoppt. Nach dem Stopp kann er erneut gestartet werden.',
  clusterBreakdownHiddenCount: (n: number) =>
    n === 1
      ? '1 nicht sichtbares Mitglied nur in der Summe'
      : `${n} nicht sichtbare Mitglieder nur in der Summe`,
  errorClusterHeadUnsupported:
    'Dieses Modell ist ein llama.cpp-RPC-Cluster-Head: Laden und Benchmarks unterstützen das noch nicht. Es startet mit seinen Mitgliedern, sobald eine Anfrage es braucht.',
  errorClusterMemberLost:
    'Der Cluster hat ein Mitglied verloren und wurde gestoppt; nach der Pause startet er wieder.',
  errorClusterHeadCrashed:
    'Der Cluster-Head ist unerwartet beendet worden; nach der Pause startet er wieder.',
  errorClusterMemberNotFound: 'Dieser Server ist kein Mitglied dieses Cluster-Heads.',
  errorBenchmarkVramClusterMemberHeld:
    'Ein llama.cpp-RPC-Cluster nutzt ein Mitglied auf diesem Server. Den Cluster stoppen (zuerst den Head) und die Messung erneut starten.',
  errorRuntimeDeviceBackendMismatch:
    'Das gewählte Geräte-Backend passt nicht zu den GPUs dieses Servers.',
  errorRuntimeGPUVendorBackendMismatch:
    'Das gewählte Geräte-Backend passt nicht zu den GPU-Herstellern dieses Servers.',
  errorRuntimeVulkanMappingUnavailable:
    'Die gewählten GPUs lassen sich auf diesem Server keinen Vulkan-Geräten zuordnen.',
  errorRuntimeVulkanVisibleDevicesRequired:
    'Für Vulkan auf einem Server mit mehreren GPU-Herstellern muss die Umgebungsvariable GGML_VK_VISIBLE_DEVICES gesetzt sein.',
  errorGPUVendorBackendMismatch:
    'Das gewählte Geräte-Backend passt nicht zu den Herstellern der gewählten GPUs.',
  errorVulkanVisibleDevicesRequired:
    'Für Vulkan auf einem Server mit mehreren GPU-Herstellern muss GGML_VK_VISIBLE_DEVICES gesetzt sein.',
  errorGPUVendorInvalid: 'Der GPU-Hersteller ist ungültig (erlaubt: nvidia, amd, apple).',
  errorGPUVendorUnsupported:
    'Dieser Server unterstützt GPU-Hersteller in der Konfiguration noch nicht.',
  errorClusterMemberAmbiguous:
    'Das Cluster-Mitglied ist nicht eindeutig; die Position des Mitglieds muss angegeben werden.',
  runtimeBackendResolvesTo: (backend: string) => `auto → ${backend}`,
  runtimeBackendMismatchHint:
    'Dieses Backend passt nicht zu den Herstellern der gewählten GPUs und wird beim Start abgelehnt.',
  hardwareGpuVendor: 'Hersteller',
  hardwareVulkanOrdinal: 'Vulkan-Gerät',
  hardwareVramMeasurable: 'VRAM messbar über',
  gpuLegacyMappedNote: (vendor: string) =>
    `Bestehende GPU-Einträge dieses Servers wurden dem Hersteller ${vendor} zugeordnet.`,
  gpuLegacyMappedDismiss: 'Verstanden',
  clusterMemberSameServerNote:
    'Dieses Mitglied läuft auf dem Server des Heads und wird deshalb über die Loopback-Adresse (127.0.0.1) angesprochen.',
  errorRuntimeRpcDeviceCountMismatch:
    'Der RPC-Server meldet eine andere Anzahl Geräte als konfiguriert.',
  errorRuntimeRpcUnsupportedBuild: 'Dieses Binary wurde ohne RPC-Unterstützung gebaut.',
  errorRuntimeClusterVersionMismatch: 'Die Versionen von Head und Mitglied stimmen nicht überein.',
  errorRuntimeClusterMemberUnreachable:
    'Ein Cluster-Mitglied war vor dem Start des Heads nicht erreichbar.',
  errorRuntimeBindMismatch: 'Der RPC-Server lauscht nicht auf der konfigurierten Adresse.',
  errorRuntimeClusterNotReady:
    'Der Cluster-Head startet nur über den Cluster-Start; die Mitglieder sind noch nicht bereit.',
  errorRuntimeInstanceBusy: 'Die Instanz ist beschäftigt und wird jetzt nicht gestoppt.',
  errorRuntimeCachePurgeFailed: 'Der RPC-Cache des Mitglieds konnte nicht geleert werden.',
  clusterWarnRpcDevicesNotFirst: 'Die RPC-Geräte stehen nicht an erster Stelle der Geräteliste.',
  clusterWarnMmdevMissing:
    'Für den Multimodal-Projektor ist kein Gerät gesetzt (--mmproj-device fehlt).',
  clusterWarnCpuMemberWithoutTensorSplit:
    'Ein CPU-Mitglied ohne --tensor-split bekommt womöglich zu viel oder gar nichts.',
  clusterWarnSharedHostWithoutEstimate:
    'Ein Mitglied teilt sich den Host mit anderen Modellen, ohne VRAM-Schätzung.',
  clusterWarnBudgetBelowDevice:
    'Das GPU-Budget eines Mitglieds liegt unter dem Speicher des Geräts.',
  clusterWarnGpuOverlap:
    'Die GPUs eines Mitglieds überschneiden sich mit denen anderer Mitglieder oder Modelle auf demselben Server.',
  clusterWarnRelayMeshDenyOff:
    'Relay im Mesh ohne aktives Deny-by-default schützt die Mitglieder nicht vor anderen Peers.',
  clusterWarnMemberVersionUnknown:
    'Die Version eines Mitglieds-Binaries ist unbekannt; die Übereinstimmung mit dem Head ist ungeprüft.',
  // The cluster head editor of a llama.cpp launch spec.
  clusterTitle: 'RPC-Cluster',
  clusterIntro:
    'Als Cluster-Head lädt diese llama.cpp-Spezifikation einen Teil des Modells auf ggml-rpc-server-Mitglieder auf anderen Servern aus.',
  clusterEnabledLabel: 'Als Cluster-Head betreiben',
  clusterRpcHint:
    'Ein Cluster-Head braucht ${RPC_SERVERS} genau einmal: als zwei Zeilen „--rpc“ und „${RPC_SERVERS}“ in den Argumenten oder als LLAMA_ARG_RPC=${RPC_SERVERS} in der Umgebung.',
  clusterDeviceBackend: 'Geräte-Backend',
  clusterDeviceBackendHint:
    'Bestimmt, zu welchen Gerätenamen ${DEVICES} und ${FIRST_LOCAL_DEVICE} aufgelöst werden (z. B. CUDA0 oder Vulkan0).',
  clusterMemberMode: 'Mitgliedsmodus',
  clusterMemberModeAutomatic: 'Automatisch: Server und GPUs hier wählen',
  clusterMemberModeManual: 'Manuell: Mitglieds-Spezifikation auf dem Server',
  clusterModeSwitchTitle: 'Mitgliedsmodus wechseln',
  clusterModeSwitchBody:
    'Der Wechsel ersetzt die Mitgliederliste: alle bisherigen Mitglieder werden entfernt. Ein laufender Cluster wird beim Speichern gestoppt.',
  clusterModeSwitchConfirm: 'Modus wechseln',
  clusterNetwork: 'Netz',
  clusterDefaultOption: (value: string) => `Standard (${value})`,
  clusterDefaultOptionUnknown: 'Standard (beim Speichern bestimmt)',
  clusterNetworkMesh: 'Mesh (NetBird)',
  clusterNetworkLan: 'LAN (ohne NetBird)',
  clusterNetworkReasonMesh:
    'Standard ist Mesh: Head und alle Mitglieder haben NetBird mit Tracking-Gruppe und bekannter Mesh-IP.',
  clusterNetworkReasonLan:
    'Standard ist LAN: nicht jeder beteiligte Server hat NetBird mit Tracking-Gruppe und bekannter Mesh-IP.',
  clusterNetworkReasonUnknown:
    'Der Standard ergibt sich beim Speichern: Mesh, wenn Head und alle Mitglieder NetBird mit bekannter Mesh-IP haben, sonst LAN.',
  clusterLanAddressHint:
    'Im LAN wählt der Head jedes Mitglied über dessen LAN-Adresse an: das Feld „LAN-Adresse“ im Server-Formular (Server → Bearbeiten), ohne sie die Domain des Servers. Server mit NetBird brauchen die LAN-Adresse immer.',
  clusterLanAddressHeadMissing:
    'Dieser Server hat NetBird, aber keine LAN-Adresse: im Server-Formular unter „LAN-Adresse“ eintragen, sonst wird ein LAN-Cluster abgelehnt.',
  clusterTransport: 'Transport',
  clusterTransportDirect: 'Direkt',
  clusterTransportRelay: 'Relay',
  clusterTransportReasonMeshDirect:
    'Standard ist direkt: die vom Gateway verwalteten NetBird-Richtlinien lassen nur den Head an die Mitglieder.',
  clusterTransportReasonMeshRelay:
    'Standard ist Relay: direkter Transport im Mesh braucht NetBird-Richtlinienverwaltung mit erzwungenem Deny-by-default und deaktivierter Default-Richtlinie.',
  clusterTransportReasonLan: 'Im LAN ist direkt der Standard.',
  clusterTransportReasonUnknown: 'Der Standard ergibt sich beim Speichern aus dem Netz.',
  clusterTransportExplain:
    'Direkt: der Head verbindet sich unmittelbar mit dem RPC-Port des Mitglieds, der schnellste Weg. Relay: der Agent des Mitglieds nimmt die Verbindung an und lässt nur diesen Head durch; ein zusätzlicher Sprung, dafür auf genau einen Head beschränkt.',
  clusterLanAckTitle: 'RPC-Ports im LAN offenlegen',
  clusterLanAckBody:
    'Mit direktem Transport im LAN ist der RPC-Port jedes Mitglieds ohne Authentifizierung auf allen Schnittstellen des Mitglieds erreichbar (oder auf seiner Bind-Adresse). Wer ihn erreicht, kann Speicher belegen und Berechnungen auf den Geräten des Mitglieds ausführen. Relay oder eine Bind-Adresse grenzen das ein.',
  clusterLanAckConfirm: 'Offenlegung bestätigen',
  clusterLanAckGiven: 'Die Offenlegung der RPC-Ports im LAN ist bestätigt.',
  clusterLanAckMissing: 'Direkter Transport im LAN braucht die Bestätigung der Offenlegung.',
  clusterLanAckReview: 'Offenlegung prüfen …',
  clusterLanAckWithdraw: 'Bestätigung zurückziehen',
  clusterMembers: 'Mitglieder',
  clusterMembersHint:
    'Die Reihenfolge ist die --rpc-Reihenfolge: sie bestimmt die Gerätenamen RPC0, RPC1, … und die Positionen in --tensor-split.',
  clusterMembersEmpty: 'Noch keine Mitglieder.',
  clusterMemberHidden: 'Ein Mitglied auf einem Server, den Sie nicht sehen können',
  clusterMembersLocked:
    'Ein Mitglied liegt auf einem Server, den Sie nicht verwalten: Mitglieder, Modus, Netz, Transport und das Binary des Heads kann nur ändern, wer alle Mitglieds-Server verwalten darf. Den Cluster ausschalten können Sie mit den Rechten am Head allein; die übrigen Felder des Heads bleiben ebenfalls bearbeitbar.',
  errorClusterHeadBinaryLocked:
    'Das Binary des Heads lässt sich nicht ändern, solange ein Mitglied auf einem Server liegt, den Sie nicht verwalten: der Wechsel prüft die Versionen aller Mitglieder neu.',
  clusterMemberHardwareFailed: 'Die Hardware-Angaben dieses Servers konnten nicht geladen werden.',
  clusterMemberHardwareUnavailable: 'Für diesen Server liegt noch kein Hardware-Bericht vor.',
  clusterMemberAdd: 'Mitglied hinzufügen',
  clusterMemberServer: 'Server',
  clusterMemberSpec: 'Mitglieds-Spezifikation',
  clusterMemberSpecPick: 'Dieser Server hat mehrere freie Mitglieds-Spezifikationen; eine wählen.',
  clusterMemberAddConfirm: 'Hinzufügen',
  clusterCandidatesEmptyAutomatic:
    'Kein Server steht zur Wahl. Er braucht die RPC-Mitgliedschaft in seinen Runtime-Einstellungen (Reiter „RPC“) und einen ggml-rpc-server mit dem RPC-Protokoll oder der Version des Head-Binaries; eines von beiden muss bekannt sein.',
  clusterCandidatesEmptyManual:
    'Kein Server steht zur Wahl. Er braucht eine freie, aktivierte Mitglieds-Spezifikation (Reiter „RPC“), die diesen Head zulässt.',
  clusterCandidatesFailed: 'Die möglichen Mitglieds-Server konnten nicht geladen werden.',
  clusterCandidateRejected: 'nicht wählbar',
  clusterRejectProtocolMismatch: (member: string, head: string) =>
    `Protokoll ${member} statt ${head}`,
  clusterRejectBuildMismatch:
    'Der Build des ggml-rpc-server weicht vom Head-Binary ab (kein Protokoll bekannt).',
  clusterRejectVersionUnknown:
    'Die Versionen lassen sich nicht vergleichen (kein Protokoll, kein vergleichbarer Build).',
  clusterRejectNoRpcBinary: 'Kein nutzbarer nativer ggml-rpc-server.',
  clusterMemberNoMatchingRpcBinary:
    'Dieser Server hat keinen ggml-rpc-server mit dem RPC-Protokoll oder der Version des Head-Binaries; so lässt sich der Head nicht speichern.',
  clusterMemberNotOffered:
    'Dieser Server bietet diesem Head keine RPC-Mitgliedschaft an (Reiter „RPC“ des Servers); so lässt sich der Head nicht speichern.',
  clusterMemberVersionMismatch:
    'Das Binary dieser Mitglieds-Spezifikation hat ein anderes RPC-Protokoll oder eine andere Version als das Head-Binary; so lässt sich der Head nicht speichern.',
  clusterMemberSpecNotOffered:
    'Diese Mitglieds-Spezifikation steht dem Head nicht mehr zur Verfügung (deaktiviert, Zustimmung entzogen oder von einem anderen Head belegt); so lässt sich der Head nicht speichern.',
  clusterMemberRemove: 'Mitglied entfernen',
  clusterMemberGpus: 'GPUs (Reihenfolge = Geräte-Reihenfolge im Mitglied)',
  clusterMemberGpuAdd: 'GPU hinzufügen',
  clusterMemberGpuRemove: 'GPU entfernen',
  clusterMemberNoGpusReported: 'Dieser Server meldet keine GPUs.',
  clusterMemberThreads: 'Threads (-t, 0 = Standard)',
  clusterMemberRamEstimate: 'RAM-Schätzung (MB)',
  clusterMemberMeasured: 'gemessen',
  clusterMemberPort: 'Port',
  clusterWarnings: 'Hinweise zum Cluster',
  clusterTotals: 'Cluster gesamt',
  clusterTotalsLowerBound: 'mindestens, nicht alle Teile sind bekannt',
  clusterMemberResetUsage: 'Gespeicherte Nutzung zurücksetzen',
  clusterMemberResetUsageTitle: (name: string) => `Gespeicherte Nutzung von ${name} zurücksetzen?`,
  clusterMemberResetUsageBody:
    'Die gemessenen VRAM- und RAM-Werte dieses Mitglieds werden verworfen; bis zur nächsten Messung gelten seine Schätzungen. Ein gespeicherter Spitzenwert über dem Budget sperrt seinen nächsten Start dann nicht mehr.',
  clusterMemberResetUsageConfirm: 'Zurücksetzen',
  clusterColdStart: (seconds: number) =>
    `Ein kalter Start startet erst alle Mitglieder, dann den Head; er kann so lange dauern wie das Start-Timeout des Heads (${seconds} s) plus das des langsamsten Mitglieds. Das Start-Timeout des Heads muss gesetzt sein.`,
  clusterDeviceOrderHint:
    'Die RPC-Geräte gehören an den Anfang der Geräteliste (--device ${DEVICES} ordnet sie so): die Ausgabeschicht landet auf dem letzten Gerät, und --fit füllt von hinten, so bleiben beide lokal.',
  clusterMmdevHint:
    'Die Geräteliste beginnt mit RPC-Geräten: für ein Vision-Modell -mmdev ${FIRST_LOCAL_DEVICE} setzen, sonst landet der Projektor auf RPC0.',
  clusterNoDeviceListHint: 'Ohne Geräteliste stellt llama.cpp die RPC-Geräte selbst an den Anfang.',
  // Portal chat image generation (task 8): the chat run lifecycle's own
  // codes, the mapping capability-form refusal, and the four images.* codes
  // now reachable from a chat run. See format.ts's errorLabelByCode for the
  // exact wire codes each key answers.
  // Kein „Laden Sie das Bild herunter“: Auf beiden Wegen, die diesen Code
  // auslösen, wurde nichts gespeichert – der Lauf hält die Bildteile beim
  // fehlgeschlagenen Commit zurück (finishRunWithParts), es steht also auch
  // nichts zum Sichern auf dem Bildschirm.
  errorChatTooLarge:
    'Der Chat ist zu groß zum Speichern – dieser Beitrag wurde nicht gespeichert. Starten Sie einen neuen Chat und versuchen Sie es erneut.',
  // Der 404, den jeder Chat-Endpunkt für einen gelöschten Chat liefert.
  // Erreichbar aus jedem Schreibpfad (Speichern, Senden, Umbenennen,
  // Löschen), typischerweise aus einem Tab, der den Chat noch offen hat,
  // während er anderswo gelöscht wurde – deshalb der Hinweis aufs Neuladen.
  errorChatNotFound:
    'Dieser Chat existiert nicht mehr. Er wurde vermutlich anderswo gelöscht. Bitte laden Sie die Seite neu.',
  // Der Lauf war erfolgreich und der Beitrag liegt auf dem Server, aber dieser
  // Tab konnte den maßgeblichen Stand nicht nachladen. Er speichert diesen
  // Chat deshalb nicht mehr (ein PUT würde den Serverstand vollständig
  // ersetzen), bis er neu geladen wird.
  errorChatTranscriptStale:
    'Der gespeicherte Verlauf dieses Chats konnte nicht geladen werden. Ihre Antwort ist auf dem Server, dieser Tab speichert den Chat aber bis zum Neuladen nicht mehr.',
  errorChatRunActive:
    'Für diesen Chat läuft bereits eine Antwort. Bitte warten Sie, bis sie fertig ist.',
  errorChatRunLimit:
    'Zu viele Antworten laufen gleichzeitig. Bitte warten Sie, bis eine davon fertig ist.',
  errorMappingReasoningUnsupportedKind:
    'Reasoning-Stufen gibt es nur für Mappings auf llama.cpp, vLLM, llama-swap und Strata.',
  errorMappingCapabilityReserved:
    '„live_progress“ darf nicht auf „no“ gesetzt werden, und „speculation_observed“ akzeptiert keinen manuellen Wert – ein leerer Wert setzt beide zurück.',
  errorMappingMetricInvalid:
    'Ein Metrikwert ist ungültig: Keine Metrik darf negativ sein, keine ganzzahlige Metrik größer als 2147483647, und die Echtzeit-Parallelität ist eine ganze Zahl, die nur zusammen mit ihrer Begrenzung (Leistung, Ressourcen oder Höchstzahl erreicht) gespeichert wird.',
  errorChatRunTimeout:
    'Diese Antwort hat zu lange gedauert und wurde abgebrochen. Bitte versuchen Sie es erneut.',
  // Die Anfrage hat das Gateway nie verlassen (Marshalling, Request-Bau oder
  // der Loopback-Aufruf selbst). Der Go-Fehler nennt die interne Adresse und
  // steht nur im Log; hier steht, was die Nutzerin tun kann.
  errorChatRunImageDispatchFailed:
    'Die Bilderzeugung konnte nicht gestartet werden. Bitte versuchen Sie es erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator, falls dies anhält.',
  errorChatRunNoImage: 'Es wurde kein Bild erzeugt. Bitte versuchen Sie es erneut.',
  errorChatRunImageFormatUnknown:
    'Das Format des erzeugten Bildes konnte nicht bestimmt werden. Bitte versuchen Sie es erneut.',
  errorChatRunImageResponseUnreadable:
    'Die Antwort der Bilderzeugung konnte nicht gelesen werden. Bitte versuchen Sie es erneut.',
  errorChatRunCommitFailed:
    'Die Antwort konnte nicht gespeichert werden. Bitte versuchen Sie es erneut.',
  // Der Schreibzugriff auf den Speicher kam nicht rechtzeitig zurück (chatRunCommitTimeout,
  // 30 s): Der Speicher ist langsam oder hängt, und der Beitrag kann gespeichert worden sein
  // oder nicht. Deshalb steht hier weder „versuchen Sie es erneut“ (ein sofortiger zweiter
  // Versuch trifft vermutlich dieselbe Wand) noch „wurde nicht gespeichert“ (das weiß der
  // Lauf nicht), sondern der Hinweis, den tatsächlichen Stand nachzusehen.
  errorChatRunCommitTimeout:
    'Das Speichern hat zu lange gedauert – dieser Beitrag wurde möglicherweise nicht gespeichert. Laden Sie die Seite neu, um zu prüfen, was gespeichert wurde.',
  errorImagesPromptRequired:
    'Für die Bilderzeugung wird ein Text-Prompt benötigt. Bitte geben Sie eine Beschreibung ein.',
  errorImagesStreamUnsupported: 'Die Bilderzeugung unterstützt kein Streaming.',
  errorImagesResponseFormatUnsupported: 'Nicht unterstütztes Antwortformat für die Bilderzeugung.',
  errorImagesUpstreamError:
    'Der Bilderzeugungs-Server hat einen Fehler gemeldet. Bitte versuchen Sie es erneut.',
  // Bildbearbeitung (ADR-043 R1): die beiden Ablehnungen von /v1/images/edits,
  // die ein Portal-Lauf erreichen kann, und der Lauf-Code für ein Ausgangsbild,
  // das sich nicht lesen lässt. Der Server-Text bleibt englisch; hier steht, was
  // die Nutzerin tun kann.
  errorImagesImageRequired:
    'Für eine Bildbearbeitung wird ein Ausgangsbild benötigt. Bitte hängen Sie ein Bild an.',
  errorImagesEditUnavailable:
    'Dieser Server kann Bilder derzeit nicht bearbeiten: Sein Agent unterstützt die Bildbearbeitung noch nicht, oder er hat sich seit einem Neustart des Gateways noch nicht gemeldet. Bitte versuchen Sie es in Kürze erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator.',
  errorChatRunImageSourceUnreadable:
    'Das angehängte Bild oder die Maske konnte nicht gelesen werden. Bitte hängen Sie es erneut an.',
  // Das Ausgangsbild ist lesbar, aber kein PNG oder JPEG (etwa ein WebP-Ergebnis eines
  // Threads, dessen Bildformat WebP ist, oder ein älterer Upload): die Bildbearbeitung
  // des Servers liest nur diese beiden. Der Text sagt, was zu tun ist -- ein erneuter
  // Versuch hilft nicht.
  errorChatRunImageSourceUnsupported:
    'Nur PNG- und JPEG-Bilder lassen sich bearbeiten. Stellen Sie das Bildformat auf PNG oder JPEG ein, und erzeugen Sie das Bild zuerst neu.',
  // Die beiden Ablehnungen von /v1/images/edits, die nur eine Maske auslösen kann:
  // eine Maske, die nicht zum Bild passt (andere Größe, größer als das Maximum,
  // kein transparenter Bereich), und ein Format, das nicht lesbar ist (eine Maske,
  // die kein PNG ist; mit Maske muss auch das Ausgangsbild PNG oder JPEG sein).
  errorImagesMaskInvalid:
    'Die Maske passt nicht zum Bild: Sie muss genau so groß sein wie das Ausgangsbild (höchstens 16 Megapixel) und mindestens einen transparenten Bereich enthalten, der die zu bearbeitende Stelle markiert.',
  errorImagesEditUnsupportedFormat:
    'Das Format wird bei der Bildbearbeitung nicht unterstützt: Eine Maske muss ein PNG sein, dessen transparenter Bereich die zu bearbeitende Stelle markiert, und mit einer Maske muss das Ausgangsbild ein PNG oder JPEG sein.',
  // Chat-Binärdatenspeicher: Bilder liegen außerhalb des Verlaufs, und ein
  // Lauf wird abgelehnt, bevor er startet, wenn ein hochgeladenes oder
  // bearbeitetes Bild nicht gespeichert beziehungsweise nicht gelesen werden
  // kann. Wire-Codes siehe format.ts (errorLabelByCode).
  errorImagesBlobTypeUnsupported:
    'Dieses Bild hat ein nicht unterstütztes Format. Erlaubt sind PNG, JPEG, WebP und GIF.',
  errorImagesBlobTooLarge:
    'Dieses Bild ist zu groß. Bitte verwenden Sie ein kleineres Bild oder verringern Sie seine Auflösung.',
  errorImagesBlobNotOwned:
    'Ein Bild im Verlauf gehört nicht zu diesem Chat. Bitte laden Sie die Seite neu und versuchen Sie es erneut.',
  errorChatRunHistoryTooLarge:
    'Die Bilder in diesem Verlauf sind zu groß, um sie an das Modell zu senden. Entfernen Sie ältere Bilder aus dem Verlauf und versuchen Sie es erneut.',
  // Sprachsynthese im Chat (#248): die Lauf-Codes eines Sprach-Laufs
  // (chat_runs_audio.go) und die speech.*-Codes von /v1/audio/speech, die ein Lauf
  // erreichen kann -- die Gegenstücke der Bild-Codes oben, aber auf Sprache
  // formuliert. Wire-Codes siehe format.ts (errorLabelByCode).
  // Die Anfrage hat das Gateway nie verlassen; der Go-Fehler nennt die interne
  // Adresse und steht nur im Log.
  errorChatRunSpeechDispatchFailed:
    'Die Sprachsynthese konnte nicht gestartet werden. Bitte versuchen Sie es erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator, falls dies anhält.',
  errorChatRunNoAudio: 'Es wurde kein Audio erzeugt. Bitte versuchen Sie es erneut.',
  // Drei Ursachen, deshalb neutral formuliert: der Antwortkörper war nicht bis zum Ende
  // lesbar, er war nicht als WAV gekennzeichnet (eine HTML-Fehlerseite, ein anderes
  // Audioformat), oder ein gestreamtes Audio endete vor seinem Abschluss (ein abgebrochener
  // Stream wird nie als fertige Antwort gespeichert).
  errorChatRunSpeechResponseUnreadable:
    'Die Antwort der Sprachsynthese konnte nicht bis zum Ende gelesen werden. Bitte versuchen Sie es erneut.',
  // Der Lauf bricht ab, BEVOR er etwas sendet, wenn die erweiterten Felder ein Feld
  // nennen, das er selbst besitzt (Groß-/Kleinschreibung egal). Der Text nennt das
  // Steuerelement mit seiner Beschriftung (chatSpeechAdvanced).
  errorChatRunSpeechReservedField:
    'Die erweiterten Felder dieses Chats enthalten ein reserviertes Feld (model, input, stream, stream_format oder response_format). Die Anfrage wurde nicht gesendet. Entfernen Sie das Feld unter „Erweitert“, und versuchen Sie es erneut.',
  // Das erzeugte Audio übersteigt die Gesamtgröße, die ein Beitrag speichern darf; nichts
  // wurde gespeichert (ein abgeschnittenes Audio würde als vollständige Antwort gelten).
  // Derselbe Text trifft beim nächsten Versuch dieselbe Grenze – deshalb steht hier, was
  // zu ändern ist (ein kürzerer Text), und kein bloßes „versuchen Sie es erneut“.
  errorChatRunAudioTooLarge:
    'Diese Audio-Antwort ist zu lang zum Speichern – dieser Beitrag wurde nicht gespeichert. Verwenden Sie einen kürzeren Text.',
  errorSpeechInputRequired:
    'Für die Sprachsynthese wird ein Text benötigt. Bitte geben Sie den Text ein, der gesprochen werden soll.',
  errorSpeechResponseFormatUnsupported:
    'Nicht unterstütztes Antwortformat für die Sprachsynthese. Unterstützt wird nur WAV.',
  // Vom Portal aus kaum noch erreichbar: stream und stream_format setzt der Lauf selbst
  // (beide sind reserviert und werden vorher abgelehnt). Bleibt als Rückfall, falls der
  // Endpunkt die Streaming-Anfrage dennoch ablehnt.
  errorSpeechStreamUnsupported:
    'Die Sprachsynthese hat die Streaming-Anfrage abgelehnt. Schalten Sie das Streaming für diesen Chat aus, und versuchen Sie es erneut.',
  errorSpeechUpstreamError:
    'Der Sprachsynthese-Server hat einen Fehler gemeldet. Bitte versuchen Sie es erneut.',
  // Transkription im Chat (#249): die Lauf-Codes eines Transkriptions-Laufs
  // (chat_runs_transcription.go) und die transcription.*-Codes von
  // /v1/audio/transcriptions, die ein Lauf erreichen kann -- die Gegenstücke der
  // Sprach-Codes oben, aber auf die Gegenrichtung formuliert: Audio geht hinein, ein
  // Transkript kommt heraus. Wire-Codes siehe format.ts (errorLabelByCode).
  // Die Anfrage hat das Gateway nie verlassen; der Go-Fehler nennt die interne
  // Adresse und steht nur im Log.
  errorChatRunTranscriptionDispatchFailed:
    'Die Transkription konnte nicht gestartet werden. Bitte versuchen Sie es erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator, falls dies anhält.',
  // Der Lauf sendet NICHTS, wenn das angehängte Audio nicht als Audiodatei gelesen
  // werden kann (er transkribiert nie ein anderes Audio als das angehängte).
  errorChatRunTranscriptionSourceUnreadable:
    'Das angehängte Audio konnte nicht gelesen werden. Bitte hängen Sie es erneut an oder nehmen Sie es neu auf.',
  // Entweder war der Antwortkörper nicht bis zum Ende lesbar, oder er war nicht das
  // erwartete JSON mit dem Transkript (eine HTML-Fehlerseite, die Antwort eines Proxys).
  errorChatRunTranscriptionResponseUnreadable:
    'Die Antwort der Transkription konnte nicht gelesen werden. Bitte versuchen Sie es erneut.',
  // Eine gültige Antwort ohne Text: Stille, Rauschen oder ein Modell, das keine Sprache
  // erkannt hat. Ein Fehler statt einer leeren Antwort, damit die Nachricht nicht wie
  // ein Defekt aussieht.
  errorChatRunNoTranscript:
    'Im Audio wurde keine Sprache erkannt, es gibt also keinen Text. Prüfen Sie das Audio, und versuchen Sie es mit einer anderen oder neuen Aufnahme erneut.',
  // Der Lauf bricht ab, BEVOR er etwas sendet, wenn die erweiterten Felder ein Feld
  // nennen, das er selbst besitzt (Groß-/Kleinschreibung egal). Der Text nennt das
  // Steuerelement mit seiner Beschriftung (chatTranscriptionAdvanced).
  errorChatRunTranscriptionReservedField:
    'Die erweiterten Felder dieses Chats enthalten ein reserviertes Feld (model, file, response_format oder stream). Die Anfrage wurde nicht gesendet. Entfernen Sie das Feld unter „Erweitert“, und versuchen Sie es erneut.',
  errorTranscriptionFileRequired:
    'Für die Transkription wird eine Audiodatei benötigt. Bitte hängen Sie Audio an oder nehmen Sie welches auf.',
  errorTranscriptionResponseFormatUnsupported:
    'Nicht unterstütztes Antwortformat für die Transkription. Unterstützt wird nur JSON.',
  // Der Code gilt nur noch für ein stream, das kein Boolean ist, und für jedes
  // stream_format; stream=true selbst ist für ein Streaming-Modell gültig. Vom Portal nur
  // über ein stream_format-Feld in den erweiterten Feldern erreichbar (stream selbst ist
  // reserviert und wird vorher abgelehnt).
  errorTranscriptionStreamUnsupported:
    'Ungültige Streaming-Angabe für die Transkription: stream muss ein Boolean sein, und stream_format wird nicht unterstützt (ein gestreamtes Transkript wird im eigenen Ereignisformat des Modells ausgeliefert). Entfernen Sie gegebenenfalls das Feld stream_format aus den erweiterten Feldern.',
  // Das Ziel ist ein Agent, der multipart_proxy nicht gemeldet hat (älter als 0.9.0,
  // oder seit einem Neustart des Gateways noch nicht gemeldet).
  errorTranscriptionUnavailable:
    'Dieser Server kann Audio derzeit nicht transkribieren: Sein Agent unterstützt die Transkription noch nicht, oder er hat sich seit einem Neustart des Gateways noch nicht gemeldet. Bitte versuchen Sie es in Kürze erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator.',
  errorTranscriptionUpstreamError:
    'Der Transkriptions-Server hat einen Fehler gemeldet. Bitte versuchen Sie es erneut.',
  // Fix round, finding 1: the nine codes completionErrorResponse /
  // completionErrorCode can now surface from a chat run's own text path
  // (see format.ts's own comment on this block for why).
  errorRoutingNoHealthyHost:
    'Für dieses Modell ist derzeit kein Server verfügbar. Versuchen Sie es in Kürze erneut, oder wenden Sie sich an eine Administratorin oder einen Administrator, falls dies anhält.',
  errorRoutingNoModelRoute:
    'Für dieses Modell ist kein Server eingerichtet. Bitte wenden Sie sich an eine Administratorin oder einen Administrator.',
  errorRoutingModelNotCapable:
    'Dieses Modell unterstützt die angeforderte Funktion nicht. Versuchen Sie ein anderes Modell.',
  errorRoutingAdmissionQueueFull:
    'Der Server ist derzeit überlastet. Bitte versuchen Sie es in Kürze erneut.',
  errorRoutingAdmissionQueueTimeout:
    'Die Anfrage hat zu lange auf freie Kapazität gewartet und wurde abgebrochen. Bitte versuchen Sie es erneut.',
  errorProviderUnavailable:
    'Der Modell-Server ist derzeit nicht verfügbar. Bitte versuchen Sie es in Kürze erneut.',
  errorProviderTimeout:
    'Der Modell-Server hat zu lange für eine Antwort gebraucht. Bitte versuchen Sie es erneut.',
  errorProviderInvalidResponse:
    'Der Modell-Server hat eine Antwort geliefert, die das Gateway nicht verarbeiten konnte.',
  errorModelNotAllowed:
    'Dieses Token darf das ausgewählte Modell nicht verwenden. Wählen Sie ein anderes Modell, oder bitten Sie eine Administratorin oder einen Administrator um Zugriff.',
  agentToken: 'Server-Reporting-Agent',
  agentTokenIntro:
    'Gateway-eigenes Token, mit dem der Reporting-Agent Telemetrie für diesen Server meldet.',
  agentTokenNone: 'Noch kein Token erstellt.',
  agentTokenGenerate: 'Token generieren',
  agentTokenRotate: 'Token rotieren',
  agentTokenRevoke: 'Token widerrufen',
  agentTokenRevokeConfirm: 'Reporting-Token wirklich widerrufen?',
  agentTokenPrefix: 'Prefix',
  agentTokenLastUsed: 'Zuletzt gesehen',
  agentTokenReveal: 'Secret einmalig — jetzt kopieren:',
  agentTokenCopy: 'Secret kopieren',
  agentTokenEndpointHint: 'Telemetrie-Endpunkt:',
  agentTokenNever: 'nie',
  agentDownloadHeading: 'Agent herunterladen',
  agentDownloadEmpty: 'Keine Agent-Binaries verfügbar. Deploy mit BUILD_AGENTS=true ausführen.',
  agentDownloadButton: 'Herunterladen',
  agentDownloadVersion: 'Version',
  agentDownloadChecksum: 'Prüfsumme',
  agentDownloadSelectSystem: 'System auswählen',
  agentDownloadCopyCurl: 'curl-Befehl kopieren',
  agentDownloadMeshNote: 'URL nutzt den NetBird-DNS-Namen (nur über das Mesh erreichbar).',
  agentDownloadConfig: 'server-agent.json herunterladen',
  macGatekeeperHint: (file: string) =>
    `macOS blockiert im Browser geladene, nicht signierte Programme (Gatekeeper). Daher den Terminal-Befehl oben verwenden – curl setzt kein Quarantäne-Attribut. Wurde die Datei doch im Browser geladen: Der Browser speichert sie nicht ausführbar, daher im Terminal im Download-Ordner \`chmod +x ${file}\` ausführen, dann \`xattr -d com.apple.quarantine ${file}\` ausführen oder nach dem ersten Startversuch in den Systemeinstellungen unter Datenschutz & Sicherheit „Dennoch öffnen“ wählen.`,
  connectHeading: 'Anwendungen anbinden',
  connectIntro:
    'gateway-connect verbindet Claude Desktop, Claude Code und Codex mit diesem Gateway. Der Terminal-Befehl lädt Programm und gateway-connect.json herunter und startet es; alternativ beides im Browser herunterladen.',
  connectEmpty: 'Noch nicht gebaut. Deploy mit BUILD_AGENTS=true ausführen.',
  connectDownloadProgram: 'Programm herunterladen',
  connectDownloadConfig: 'Konfiguration herunterladen',
  connectNoGatewayUrl:
    'Die Gateway-URL ist nicht konfiguriert; die Konfigurationsdatei kann daher nicht heruntergeladen werden.',
  connectTerminalLabel:
    'Terminal-Befehl: fragt den eigenen API-Token verdeckt ab, er landet weder im Shell-Verlauf noch in der Prozessliste.',
  connectWindowsHint:
    'Windows SmartScreen kann das Programm blockieren: „Weitere Informationen → Trotzdem ausführen“ wählen.',
  connectQuitHint: 'Vor der Einrichtung die jeweilige Anwendung vollständig beenden.',
  serverAgentPresenceTimeoutLabel: 'Agent-Presence-Timeout',
  serverAgentPresenceTimeoutDefault: 'Standard (Systemeinstellung)',
  serverAgentPresenceTimeoutCustom: 'Benutzerdefiniert',
  serverAgentPresenceTimeoutSecondsLabel: 'Timeout (Sekunden)',
  serverAgentPresenceTimeoutNote:
    'Verwendet den Wert aus den Systemeinstellungen (folgt Änderungen dort automatisch).',
  serverAgentPresenceTimeoutCurrent: 'Aktuell',
  serverAgentPresenceTimeoutSaved: 'Agent-Presence-Timeout gespeichert.',
  errorAgentTokenConflict: 'Agent-Token-Konflikt',
  errorAgentTokenRequestFailed: 'Agent-Token-Anfrage fehlgeschlagen',
  system: 'System',
  systemIntro: 'Systemweite Einstellungen (nur System-Admin).',
  systemAppearanceTitle: 'Darstellung & Sprache',
  systemAppearanceIntro: 'Aussehen des Portals und Standardsprache.',
  systemCaptureTitle: 'Kommunikations-Erfassung',
  systemCaptureIntro: 'Ob und wie lange Anfrage- und Antwort-Inhalte gespeichert werden.',
  systemThemeLabel: 'Portal-Theme',
  systemThemeNote:
    'Das gewählte Theme gilt portalweit und wird sofort angewendet (andere Nutzer beim nächsten Laden).',
  systemLanguageLabel: 'Standardsprache',
  systemLanguageNote: 'Gilt für den Login-Bildschirm und als Vorgabe.',
  captureRetentionLabel: 'Aufbewahrung Payload-Capture (Tage)',
  captureRetentionNote:
    'Verschlüsselte Captures älter als dieser Wert werden automatisch gelöscht (1–365).',
  captureRetentionError: 'Bitte eine ganze Zahl zwischen 1 und 365 angeben.',
  captureEnabledLabel: 'Kommunikation erfassen (global)',
  captureEnabledNote:
    'Schaltet neue Payload-Captures systemweit ab; bestehende Captures bleiben sichtbar und löschbar. Der Opt-in je Token bleibt zusätzlich erforderlich.',
  captureOverrideLabel: 'Erfassung erzwingen (Opt-in überschreiben)',
  captureOverrideNote:
    'Speichert die Kommunikation aller Anfragen, auch ohne das Token-Flag «Kommunikation speichern». Der globale Schalter «Kommunikation erfassen» bleibt übergeordnet.',
  systemHealthTitle: 'Server-Health',
  healthIntervalLabel: 'Health-Check-Intervall (s)',
  healthIntervalNote: 'Intervall der Erreichbarkeits-Prüfung je Anwendung (5–3600 Sekunden).',
  healthIntervalError: 'Bitte eine ganze Zahl zwischen 5 und 3600 angeben.',
  settingsAgentPresenceTimeoutLabel: 'Agent-Presence-Timeout (s)',
  settingsAgentPresenceTimeoutNote:
    'Zeitfenster, innerhalb dessen ein Reporting-Agent als aktiv gilt (3–3600 Sekunden). Pro Server überschreibbar.',
  settingsAgentPresenceTimeoutError: 'Bitte eine ganze Zahl zwischen 3 und 3600 angeben.',
  totpModeLabel: 'Zwei-Faktor-Modus',
  totpModeNote: 'Steuert, ob Benutzer TOTP nutzen können oder müssen.',
  totpModeOff: 'Aus',
  totpModeOptional: 'Optional',
  totpModeRequired: 'Erforderlich',
  settingsRouteAffinityTitle: 'Session-Routing',
  settingsRouteAffinityModeLabel: 'Affinität nach Session',
  settingsRouteAffinityModeNote:
    'Bestimmt, ob die erkannte Session-Id Requests auf demselben AI-Server hält (Sticky Session). Die Anzeige in Aktivitäten ist unabhängig davon immer aktiv.',
  settingsRouteAffinityModeClient: 'Session-basiert (neu)',
  settingsRouteAffinityModeLegacy: 'Nur expliziter Header (alt)',
  settingsVisionSectionTitle: 'Vision',
  settingsVisionProbeMode: 'Vision-Erkennung',
  settingsVisionProbeModeAccept: 'Akzeptanz (Bild wird angenommen)',
  settingsVisionProbeModeVerify: 'Inhalt verifizieren',
  settingsEnergyTitle: 'Energie',
  settingsEnergyPricePerKwh: 'Standard-Strompreis (pro kWh)',
  settingsEnergyPue: 'Standard-PUE',
  settingsEnergyWhPerToken: 'Standard Wh/Token',
  errorSystemPriceOverridesInvalid:
    'Ungültige Modellpreisliste: Jedes Modell braucht nicht-negative Eingabe- und Ausgabepreise',
  errorPriceListInvalid: 'Die Preisliste enthält keine verwendbaren Modelle',
  errorPriceListTooLarge: 'Die Preisliste überschreitet das Limit von 20 MB',
  errorPriceListFetchFailed: 'Die Preisliste konnte nicht von der Quell-URL geladen werden',
  errorPriceListUnavailable: 'Diese Installation kann keine Preisliste speichern',
  errorPriceListFailed: 'Die Preislisten-Aktion ist fehlgeschlagen',
  errorPriceListOverridesUnreadable:
    'Die gespeicherten Modellpreis-Overrides sind nicht lesbar. Löschen Sie sie, um sie neu anzulegen.',
  errorSystemPricingSourceUrlInvalid:
    'Die Preislisten-URL muss eine absolute http- oder https-URL sein',
  settingsModelPricesModel: 'Modell',
  settingsModelPricesInput: 'Eingabe',
  settingsModelPricesOutput: 'Ausgabe',
  settingsModelPricesCacheRead: 'Cache lesen',
  settingsModelPricesCacheWrite: 'Cache schreiben',
  settingsPriceBrowserOpen: 'Modelle & Preise',
  settingsPriceBrowserOverrideCount: (count: number) =>
    count === 1 ? '1 Override aktiv' : `${count} Overrides aktiv`,
  settingsPriceBrowserTitle: 'Modelle & Preise (USD pro 1 Mio. Token)',
  settingsPriceBrowserSearch: 'Modell suchen',
  settingsPriceBrowserOverridesOnly: 'Nur Overrides',
  settingsPriceBrowserAbove200k: '>200k Ein/Aus',
  settingsPriceBrowserState: 'Status',
  settingsPriceBrowserOverrideChip: 'Override',
  settingsPriceBrowserList: (text: string) => `Liste: ${text}`,
  settingsPriceBrowserNoPrice: 'kein Preis',
  settingsPriceBrowserCacheFallback: 'wie Eingabe',
  settingsPriceBrowserBareHint: (name: string) => `Anfragen ohne Präfix nutzen die Zeile ‚${name}‘`,
  settingsPriceBrowserDatedHint: (ids: string) =>
    `Gilt nicht für Anfragen auf gelistete Versionen (${ids}); dafür die jeweilige Zeile überschreiben`,
  settingsPriceBrowserFieldFor: (label: string, model: string) => `${label} für ${model}`,
  settingsPriceBrowserActions: 'Aktionen',
  settingsPriceBrowserStagedSummary: (changed: number, removed: number, added: number) =>
    [
      changed > 0 ? `${changed} geändert` : '',
      removed > 0 ? `${removed} entfernt` : '',
      added > 0 ? `${added} hinzugefügt` : '',
    ]
      .filter(Boolean)
      .join(', '),
  settingsPriceBrowserClearOverrides: 'Gespeicherte Overrides löschen',
  settingsPriceBrowserClearOverridesTitle: 'Gespeicherte Overrides löschen?',
  settingsPriceBrowserClearOverridesBody:
    'Alle gespeicherten Modellpreis-Overrides werden entfernt. Das lässt sich nicht rückgängig machen; den gespeicherten Wert können Sie vorher aus den Systemeinstellungen kopieren. Die Preisliste bleibt unverändert.',
  settingsPriceBrowserCleared: 'Gespeicherte Overrides gelöscht',
  settingsPriceBrowserEdit: 'Bearbeiten',
  settingsPriceBrowserApply: 'Übernehmen',
  settingsPriceBrowserEditCancel: 'Eingabe verwerfen',
  settingsPriceBrowserRemoveOverride: 'Override entfernen',
  settingsPriceBrowserAddModel: 'Modell hinzufügen',
  settingsPriceBrowserEmpty: 'Keine Modelle',
  settingsPriceBrowserClose: 'Schließen',
  settingsPriceBrowserSaved: 'Overrides gespeichert',
  settingsPriceBrowserNoLongTier: 'kein Long-Context-Tarif',
  settingsPriceBrowserDiscardTitle: 'Ungespeicherte Änderungen verwerfen?',
  settingsPriceBrowserDiscard: 'Verwerfen',
  settingsPriceBrowserInvalid:
    'Jede Zeile braucht einen eindeutigen Modellnamen sowie Eingabe- und Ausgabepreis (nicht negativ).',
  settingsPriceListTitle: 'Preisliste',
  settingsPriceListIntro:
    'Die Preisliste für Vendor-Modelle. Ohne eigene Liste gilt der eingebaute LiteLLM-Stand; eine geladene Liste ersetzt ihn, eigene Modellpreise (Overrides), die Sie unter „Modelle & Preise“ pflegen, gelten weiterhin vorrangig.',
  settingsPriceListSourceBuiltin: (ref: string, date: string) =>
    `Eingebaut: LiteLLM ${ref}, Stand ${date}`,
  settingsPriceListSourceUrl: (ref: string, date: string) => `Geladen von ${ref} am ${date}`,
  settingsPriceListSourceUpload: (ref: string, date: string) =>
    ref ? `Hochgeladen: ${ref} am ${date}` : `Hochgeladen am ${date}`,
  settingsPriceListModelCount: (count: number) => `${count} Modelle`,
  settingsPriceListSourceUrlLabel: 'Quell-URL',
  settingsPriceListSourceUrlHelp:
    'Wird nur auf Klick abgerufen, nie automatisch. Leer = LiteLLM (GitHub).',
  settingsPriceListLoad: 'Jetzt laden',
  settingsPriceListUpload: 'Datei hochladen',
  settingsPriceListReset: 'Auf eingebaute zurücksetzen',
  systemCurrencyFactor: 'USD pro EUR',
  systemCurrencyFactorHelp:
    'Umrechnungsfaktor: wie viele USD ist 1 EUR (0 = USD-Optionen ausblenden).',
  smtpTitle: 'E-Mail / SMTP',
  smtpIntro: 'SMTP-Zugang für den E-Mail-Versand von Aktivierungslinks.',
  smtpEnabledLabel: 'E-Mail-Versand aktivieren',
  smtpEnabledNote:
    'Wenn aktiv, wird der Aktivierungslink beim Anlegen und erneuten Einladen per E-Mail verschickt. Host, Port und Absenderadresse sind dann erforderlich.',
  smtpHostLabel: 'Server (Host)',
  smtpPortLabel: 'Port',
  smtpPortError: 'Bitte einen Port zwischen 1 und 65535 angeben.',
  smtpUsernameLabel: 'Benutzername (optional)',
  smtpPasswordLabel: 'Passwort',
  smtpPasswordSetPlaceholder: 'gesetzt',
  smtpPasswordNote:
    'Leer lassen, um das gespeicherte Passwort zu behalten. Wird nie zurückgegeben.',
  smtpPasswordClear: 'Passwort leeren',
  smtpFromLabel: 'Absenderadresse (From)',
  smtpFromNameLabel: 'Absendername (optional)',
  smtpTlsModeLabel: 'TLS-Modus',
  smtpTlsStartTls: 'STARTTLS',
  smtpTlsSsl: 'SSL/TLS (implizit)',
  smtpTlsNone: 'Ohne Verschlüsselung',
  smtpTestButton: 'Testmail senden',
  smtpTestToLabel: 'Empfänger der Testmail (optional)',
  smtpTestSuccess: 'Testmail gesendet.',
  smtpTestError: (err: string) =>
    err ? `Testmail fehlgeschlagen: ${err}` : 'Testmail fehlgeschlagen.',
  settingsNetbirdTitle: 'NetBird',
  settingsNetbirdIntro: 'Optionales NetBird-Netzwerk-Modul: AI-Server als NetBird-Peer verbinden.',
  settingsNetbirdEnable: 'NetBird-Modul aktivieren',
  settingsNetbirdUrl: 'NetBird-Admin-URL',
  settingsNetbirdGroups: 'Gruppennamen (optional)',
  settingsNetbirdToken: 'API-Token',
  settingsNetbirdTokenSet: 'gesetzt',
  settingsNetbirdTokenClear: 'Token löschen',
  settingsNetbirdTokenNote: 'Der Token wird verschlüsselt gespeichert und nie wieder angezeigt.',
  settingsNetbirdTest: 'Verbindung testen',
  settingsNetbirdTestOk: 'NetBird-Verbindung erfolgreich.',
  settingsNetbirdTestFailed: (err: string) =>
    err ? `NetBird-Verbindung fehlgeschlagen: ${err}` : 'NetBird-Verbindung fehlgeschlagen.',
  settingsNetbirdOnly: 'Nur NetBird-Transport',
  settingsNetbirdOnlyHelp:
    'Wenn aktiv, läuft der Gateway↔AI-Server-Verkehr ausschließlich über das NetBird-Overlay: Server außerhalb des Mesh werden nicht mehr angesprochen und der öffentliche Listener lehnt Agent-Meldungen ab (sofern ein Agent-Listener konfiguriert ist).',
  settingsNetbirdAgentDownloadOnly: 'Agent-Download auf NetBird beschränken',
  settingsNetbirdAgentDownloadOnlyHint:
    'Der curl-Download per Agent-Token ist dann nur über das NetBird-Netz erreichbar (Portal-Download bleibt verfügbar).',
  settingsNetbirdGatewayPeer: 'Gateway-Peer',
  settingsNetbirdGatewayPeerRestartHelp:
    'Der NetBird-Peer, der das Gateway repräsentiert. Die Auswahl erfolgt automatisch (leer oder veraltet wird ersetzt) und die Bind-Adresse des Agent-Listeners wird live aktualisiert — ohne Neustart des Gateways.',
  settingsNetbirdGatewayPeerName: 'Gateway-Peer-Name',
  settingsNetbirdGatewayPeerNameHelp:
    'Wird vor/nach dem Enroll automatisch auf den Gateway-Peer angewendet (Umbenennung via NetBird).',
  settingsNetbirdOnlyNoListenerWarning:
    '„Nur NetBird-Transport“ ist aktiv, aber es ist kein Agent-Listener konfiguriert. Die eingehende Isolierung ist NICHT aktiv, bis OP_AI_GATEWAY_AGENT_ADDR gesetzt oder ein gültiger Gateway-Peer ausgewählt ist — der öffentliche Agent-Pfad bleibt offen.',
  settingsNetbirdStatusTitle: 'Transport-Status',
  settingsNetbirdListenerActive: (addr: string) =>
    addr ? `Agent-Listener aktiv auf ${addr}` : 'Agent-Listener aktiv',
  settingsNetbirdListenerInactive: 'Kein Agent-Listener konfiguriert',
  settingsNetbirdGatewayPeerConnected: 'Gateway-Peer verbunden',
  settingsNetbirdGatewayPeerDisconnected: 'Gateway-Peer nicht verbunden',
  settingsNetbirdGatewayKeyCreate: 'Gateway-Setup-Key erstellen',
  settingsNetbirdGatewayKeyTitle: 'Gateway-Setup-Key',
  settingsNetbirdGatewayKeyHelp:
    'Wird einmalig angezeigt — trage ihn in NB_SETUP_KEY des NetBird-Sidecars ein.',
  settingsNetbirdSidecarEnroll: 'Sidecar enrollen',
  settingsNetbirdSidecarEnrolled:
    'Key ins geteilte Volume geschrieben — der Sidecar enrollt sich selbst.',
  settingsNetbirdSidecarNoKeyFile:
    'OP_AI_GATEWAY_NETBIRD_KEY_FILE ist nicht gesetzt — siehe Runbook.',
  settingsNetbirdManagePolicies: 'Policies automatisch verwalten',
  settingsNetbirdManagePoliciesHelp:
    'Der Gateway pflegt least-privilege NetBird-Zugriffspolicies: Gateway → Server, nur auf den Ports der aktiven Anwendungen.',
  settingsNetbirdPolicyScope: 'Policy-Scope',
  settingsNetbirdPolicyScopeAuto: 'Automatisch',
  settingsNetbirdPolicyScopeAll: 'Alle',
  settingsNetbirdPolicyScopeSelected: 'Nur ausgewählte',
  settingsNetbirdPolicyScopeEffective: (scope: string) => `aktuell: ${scope}`,
  settingsNetbirdDenyByDefault: 'Deny-by-default',
  settingsNetbirdDenyByDefaultHelp:
    'Betrifft die kontoweite NetBird-Policy "Default" (alle Peers) — neue Peers werden standardmäßig abgelehnt, sofern nicht explizit ausgewählt.',
  settingsNetbirdDenyByDefaultWarn:
    'Achtung: Deny-by-default wirkt sich auf ALLE Peers im NetBird-Konto aus, nicht nur auf vom Gateway verwaltete.',
  settingsNetbirdPolicyCouplingWarn:
    'Deny-by-default ohne automatische Policy-Verwaltung kann den Gateway von seinen Servern aussperren.',
  settingsNetbirdDenyEnforce: 'Bei Drift automatisch erzwingen',
  settingsNetbirdDenyEnforceHelp:
    'Korrigiert eine manuell geänderte "Default"-Policy aktiv zurück auf deny-by-default (statt nur bei neuen Policies).',
  settingsNetbirdPeerInterval: 'Peer-Sync-Intervall (Sekunden)',
  settingsNetbirdPeerIntervalHelp:
    'Wie oft der Gateway NetBird-Peers abgleicht (mindestens 10 Sekunden).',
  settingsNetbirdReconcileInterval: 'Reconcile-Intervall (Sekunden)',
  settingsNetbirdReconcileIntervalHelp:
    'Wie oft der Gateway Zugriffspolicies abgleicht (mindestens 10 Sekunden, muss ≥ dem Peer-Sync-Intervall sein).',
  settingsNetbirdIntervalError:
    'Beide Intervalle müssen mindestens 10 Sekunden betragen, und das Peer-Sync-Intervall darf das Reconcile-Intervall nicht überschreiten.',
  settingsNetbirdIntervalOrder:
    'Das Peer-Sync-Intervall muss kleiner oder gleich dem Reconcile-Intervall sein (beide mindestens 10 Sekunden).',
  settingsNetbirdReenrollConfirmTitle: 'Erneut enrollen?',
  settingsNetbirdReenrollConfirmBody:
    'Es existiert bereits ein Gateway-Peer. Diese Aktion kann die aktuelle Konfiguration verändern. Fortfahren?',
  settingsNetbirdReenrollConfirmAction: 'Fortfahren',
  settingsNetbirdGatewayPeerChangeConfirmTitle: 'Gateway-Peer ändern?',
  settingsNetbirdGatewayPeerChangeConfirmBody:
    'Das Ändern des Gateway-Peers (Auswahl oder Name) kann dazu führen, dass die ServerAgenten die Verbindung zum Gateway verlieren. Ihre Agent-Konfiguration (z. B. gateway_url auf die NetBird-IP) muss dann evtl. angepasst werden. Fortfahren?',
  settingsNetbirdGatewayPeerChangeConfirmAction: 'Fortfahren',
  settingsNetbirdAllowPingGateway: 'Gateway per NetBird pingbar',
  settingsNetbirdAllowPingGatewayHelp:
    'Erlaubt allen NetBird-Servern, den Gateway-Peer per ICMP zu pingen (Policy op-gw-ping-gateway).',
  settingsNetbirdAllowPingAllServers: 'Alle Server pingbar',
  settingsNetbirdAllowPingAllServersHelp:
    'Erlaubt dem Gateway, jeden NetBird-Server per ICMP zu pingen (Policy op-gw-ping-servers). Ist dies aus, zählen nur Server mit „Ping erlauben“.',
  settingsNetbirdTokenValid: (date: string, days: number) =>
    `Token gültig bis ${date} (noch ${days} Tage)`,
  settingsNetbirdTokenValidUnknown: 'Token-Ablauf unbekannt',
  settingsNetbirdTokenRotateBefore: 'Auto-Rotation: Tage vor Ablauf',
  settingsNetbirdTokenRotateBeforeHelp: '0 = aus',
  settingsNetbirdRotate: 'Token rotieren',
  settingsNetbirdRotateConfirmTitle: 'Token rotieren?',
  settingsNetbirdRotateConfirmBody:
    'Es wird ein neuer NetBird-API-Token erstellt, geprüft und aktiviert; der bisherige Token wird danach best-effort gelöscht. Fortfahren?',
  settingsNetbirdRotateConfirmAction: 'Rotieren',
  settingsNetbirdRotateOk: (date: string, days: number) =>
    `Neuer Token erstellt, gültig bis ${date} (noch ${days} Tage).`,
  settingsNetbirdRotateOldDeleted: 'Der alte Token wurde gelöscht.',
  settingsNetbirdRotateOldUnknown:
    'Der alte Token war nicht eindeutig — bitte manuell im NetBird-Dashboard entfernen.',
  settingsNetbirdRotateFailed:
    'Rotation fehlgeschlagen — der bisherige Token ist weiter aktiv (Rollback).',
  settingsNetbirdSectionAdmin: 'Admin-Verbindung',
  settingsNetbirdSectionNetwork: 'Netzwerk',
  settingsNetbirdSectionPeer: 'Peer-Einstellungen',
  settingsNetbirdSectionPolicies: 'Policies-Einstellungen',
  settingsNetbirdSectionNetworkIntro: 'Globale NetBird-Konto-Einstellungen (betreffen alle Peers).',
  settingsNetbirdDnsDomain: 'DNS-Domain',
  settingsNetbirdNetworkRange: 'Netzwerkbereich (IPv4-CIDR)',
  settingsNetbirdNetworkRangeV6: 'IPv6-Netzwerkbereich (CIDR)',
  settingsNetbirdIPv6Groups: 'IPv6 aktivieren für Gruppen',
  settingsNetbirdIPv6GroupsHelp: 'Nur Peers in diesen Gruppen erhalten eine IPv6-Adresse.',
  settingsNetbirdNetworkSaved: 'NetBird-Netzwerkeinstellungen gespeichert.',
  settingsNetbirdNetworkRangeInvalid: 'Netzwerkbereich muss ein gültiger CIDR sein.',
  settingsNetbirdNetworkSaveConfirmTitle: 'Globale Netzwerkeinstellungen speichern?',
  settingsNetbirdNetworkSaveConfirmBody:
    'Dies sind globale NetBird-Konto-Einstellungen und betreffen ALLE Peers im Netzwerk. Wirklich speichern?',
  settingsNetbirdNetworkSaveConfirmAction: 'Speichern',
  settingsNetbirdTestSaveConfirmTitle: 'Test erfolgreich',
  settingsNetbirdTestSaveConfirmBody:
    'Die Verbindung funktioniert. Möchtest du die geänderten Admin-Einstellungen jetzt speichern?',
  settingsNetbirdTestSaveConfirmAction: 'Speichern',
  settingsNetbirdAdminRequired:
    'Erst eine funktionierende Admin-Verbindung einrichten und speichern.',
  confirm: 'Bestätigen',
  certificates: 'Zertifikate',
  settingsCertificatesTitle: 'Zertifikate',
  settingsCertificatesIntro: 'ACME- oder self-signed-Zertifikate für die NetBird-internen Namen.',
  certificatesSettingsTitle: 'Einstellungen',
  certificatesMeshTitle: 'Mesh-Endpunkt des Gateways',
  certificatesMeshTLSActive: 'TLS aktiv',
  certificatesMeshTLSInactive: 'TLS nicht aktiv',
  certificatesMeshAddress: 'Adresse',
  certificatesMeshFingerprint: 'Aktiver Fingerprint',
  certificatesMeshExpires: 'Läuft ab',
  certificatesMeshCARotationPendingTitle: 'CA-Rotation wartet auf ServerAgenten',
  certificatesMeshCARotationPending: 'Neuer Root noch nicht dauerhaft geladen bei',
  certificatesMeshRequireTLS: 'Klartext auf dem Mesh-Listener verweigern',
  certificatesMeshRequireTLSHint:
    'Einmal aktiviert, wird jede unverschlüsselte Agent-Verbindung abgewiesen, bis diese Option wieder ausgeschaltet wird.',
  certificatesMeshRequireTLSNotObserved:
    'Erst aktivierbar, wenn kürzlich ein ServerAgent über TLS verbunden hat.',
  certificatesMeshRequireTLSConfirmTitle: 'Klartext auf dem Mesh-Listener verweigern?',
  certificatesMeshRequireTLSConfirmBody:
    'Der Riegel ist strikt: Agenten, die weiterhin Klartext sprechen, verlieren die Verbindung (keine Telemetrie, Server fällt aus dem Routing). Rückweg nur über das Ausschalten hier oder die Notfall-Umgebungsvariable.',
  certificatesMeshRequireTLSPending: 'Noch nicht über TLS gesehen — würde ausgesperrt',
  certificatesMeshTLSPortMode: 'Verschlüsselter Agent-Port',
  certificatesMeshTLSPortModeFollowEnv: 'folgt Standard (ENV)',
  certificatesMeshTLSPortModeCombined: 'Kombiniert (ein Port für TLS und Klartext)',
  certificatesMeshTLSPortModeSeparate: 'Separater TLS-Port',
  certificatesMeshTLSPort: 'TLS-Port',
  certificatesMeshTLSPortSeparateActive: 'Separater TLS-Port aktiv',
  certificatesMeshTLSPortSeparateInactive: 'Separater TLS-Port nicht aktiv',
  certificatesMeshTLSPortModeConfirmTitle: 'Verschlüsselten Agent-Port ändern?',
  certificatesMeshTLSPortModeConfirmBody:
    'Diese Änderung bindet den Mesh-Listener des Gateways sofort neu (separater TLS-Port wird hinzugefügt/entfernt bzw. der Haupt-Port wechselt zwischen Klartext-Erkennung und reinem TLS). Alle aktuell verbundenen ServerAgenten trennen sich kurz und verbinden sich neu.',
  certificatesHTTPSSwitchTitle: 'HTTPS-Auto-Switch',
  certificatesHTTPSSwitchMode: 'Umschalt-Modus',
  certificatesHTTPSSwitchModeManual: 'Manuell (kein automatisches Umschalten)',
  certificatesHTTPSSwitchModeAuto: 'Automatisch (alle Server, außer ausgeschlossene)',
  certificatesHTTPSSwitchModeSelected: 'Ausgewählt (nur einbezogene Server)',
  certificatesHTTPSSwitchModeConfirmTitle: 'Auf automatisches Umschalten wechseln?',
  certificatesHTTPSSwitchModeConfirmBody:
    'Im Automatik-Modus schaltet der Gateway die Anwendungen berechtigter Server künftig selbstständig von http auf https um (sofern nicht einzelne Server ausgeschlossen sind). Das kann bestehende Verbindungen kurzzeitig unterbrechen.',
  certificatesHTTPSSwitchUnreachableTitle:
    'Anwendungen nicht erreichbar (TLS defekt, kein automatischer Rückfall)',
  certificatesHTTPSSwitchUnreachableBody:
    'Der TLS-Listener des Agenten meldet sich für diese Anwendungen als nicht aktiv. Der Gateway schaltet sie NICHT automatisch auf unverschlüsseltes http zurück — sie bleiben auf https und sind bis zur Behebung nicht erreichbar:',
  certificatesProxyListenPortBase: 'Proxy-Listen-Port (Startwert)',
  settingsCertEnabled: 'Zertifikatsverwaltung aktiv',
  settingsAcmeEmail: 'ACME-E-Mail',
  settingsAcmeDirectory: 'ACME-Directory',
  settingsAcmeDirectoryProduction: "Let's Encrypt (Produktion)",
  settingsAcmeDirectoryStaging: "Let's Encrypt (Staging, zum Testen)",
  settingsAcmeDirectoryCustom: 'Eigene URL',
  settingsAcmeOwnSettings: 'Eigene ACME-Einstellungen verwenden',
  settingsAcmeWeeklyLimit: 'Wochenlimit (Zertifikate)',
  settingsAcmeWeeklyLimitUnlimited: 'unbegrenzt',
  settingsCertBaseDomain: 'Basis-Domain (leer = aus NetBird)',
  settingsCertGatewayDomain: 'Gateway-FQDN (leer = aus dem Gateway-Peer)',
  settingsCertServerScope: 'Server-Umfang',
  settingsCertScopeAll: 'Alle NetBird-Server (außer abgewählte)',
  settingsCertScopeSelected: 'Nur ausgewählte Server',
  settingsCertManagePublicDomain: 'Öffentliche Domain mitverwalten',
  settingsCertPublicDomains: 'Öffentliche Domains (Komma-getrennt)',
  settingsCertPublicTitle: 'Öffentliche Domains',
  settingsCertPublicIssuerMode: 'Aussteller (öffentliche Domains)',
  settingsCertPublicIssuerModeFollowGlobal: 'wie interne/globale Einstellung',
  certificatesPublicButtonDownloadBundle: 'Bundle herunterladen',
  certificatesPublicButtonDownloadKey: 'Schlüssel herunterladen',
  settingsCertRenewBeforeDays: 'Erneuern ab Restlaufzeit (Tage)',
  settingsCertIssuerMode: 'Aussteller',
  settingsCertIssuerAcme: 'ACME (öffentlich vertrauenswürdig)',
  settingsCertIssuerSelfSigned: 'Eigene interne CA (self-signed)',
  settingsCertSelfSignedValidity: 'Laufzeit der Zertifikate (Tage)',
  settingsCertCaRenewBeforeDays: 'CA erneuern ab Restlaufzeit (Tage)',
  certificatesCaTitle: 'Interne CA',
  certificatesCaSubject: 'Aussteller-Name',
  certificatesCaNone: 'Noch keine CA erzeugt.',
  certificatesCaDownloadRoot: 'Root-Zertifikat herunterladen',
  certificatesCaDownloadBundle: 'Bundle herunterladen (aktuell + vorherig)',
  certificatesCaPrevious: 'Vorheriger Root (im Bundle bis)',
  certificatesCaRotate: 'CA erneuern',
  certificatesCaRotateConfirmTitle: 'CA erneuern?',
  certificatesCaRotateConfirmBody:
    'Es wird ein neuer Root erzeugt. Der bisherige bleibt im Bundle, bis er abläuft; danach werden alle Zertifikate mit dem neuen Root neu ausgestellt. Clients, die den Root importiert haben, müssen das neue Bundle erhalten.',
  certificatesCaHint:
    'Clients müssen diesen Root einmal importieren — Gateway und ServerAgent erhalten ihn automatisch.',
  certificatesCaStillNeeded:
    'Der Aussteller ist ACME, dieser Root wird aber noch für bestehende Zertifikate gebraucht.',
  certificatesReissueAll: 'Alle Zertifikate jetzt neu ausstellen',
  certificatesReissueAllConfirmTitle: 'Alle Zertifikate neu ausstellen?',
  certificatesReissueAllConfirmBody:
    'Bestehende Zertifikate bleiben gültig, bis ihr Ersatz da ist. Löse das erst aus, wenn die Clients dem neuen Aussteller vertrauen (bei eigener CA: Root importiert bzw. Bundle verteilt).',
  certificatesSwitchHint:
    'Ein Wechsel des Ausstellers greift schrittweise: bestehende Zertifikate bleiben gültig und werden bei ihrer normalen Erneuerung ersetzt.',
  certificatesColDomain: 'Domain',
  certificatesColKind: 'Typ',
  certificatesColStatus: 'Status',
  certificatesColIssued: 'Erstellt',
  certificatesColExpires: 'Läuft ab',
  certificatesColRemaining: 'Restlaufzeit (Tage)',
  certificatesColInstalled: 'Installiert',
  certificatesInstalledStale: 'Der Agent meldet ein anderes Zertifikat',
  certificatesInstalledNever: 'Noch nie von einem Agenten gemeldet',
  certificatesColTransport: 'Transport',
  certificatesTransportTLS: 'TLS',
  certificatesTransportPlain: 'Klartext',
  certificatesTransportNever: 'Noch nie über den Mesh-Listener beobachtet',
  certificatesColError: 'Letzter Fehler',
  certificatesKindGateway: 'Gateway',
  certificatesKindServer: 'Server',
  certificatesKindPublic: 'Öffentlich',
  certificatesStatusActive: 'aktiv',
  certificatesStatusPending: 'ausstehend',
  certificatesStatusError: 'Fehler',
  certificatesStatusSkipped: 'übersprungen',
  certificatesRenewNow: 'Jetzt erneuern',
  certificatesEmpty: 'Noch keine Zertifikate.',
  certificatesLastErrorTitle: 'Zertifikatsverwaltung angehalten',
  certificatesScopeFlipConfirmTitle: 'Server-Umfang auf „Nur ausgewählte“ umstellen?',
  certificatesScopeFlipConfirmBody:
    "Zertifikate für Server, bei denen das Kontrollkästchen „Zertifikat für diesen Server verwalten“ (im Bearbeitungsformular des AI-Servers) NICHT aktiviert ist, werden beim nächsten Durchlauf gelöscht — einschließlich ihrer privaten Schlüssel. Eine erneute Ausstellung zählt gegen das wöchentliche Let's-Encrypt-Limit von 5 Duplikaten pro Woche.",
  certificatesColAttempts: 'Versuche',
  certificatesColNextAttempt: 'Nächster Versuch',
  certificatesColFingerprint: 'Fingerprint',
  certificatesKindEdge: 'Gateway-nginx',
  certificatesEdgeIntro:
    'TLS zwischen dem vorgelagerten Reverse-Proxy und der eigenen nginx dieses Gateways.',
  settingsCertEdgeEnabled: 'Edge-Zertifikat aktiv',
  settingsCertEdgeIssuerMode: 'Aussteller (Edge-Zertifikat)',
  settingsCertEdgeNames: 'Namen (Komma-getrennt — DNS-Namen oder IP-Adressen)',
  certificatesEdgeNone: 'Noch kein Edge-Zertifikat ausgestellt.',
  certificatesEdgeNameConflict: (name: string) =>
    `Der konfigurierte Name „${name}“ kollidiert mit einem Namen, den das Gateway bereits als internes Zertifikat verwaltet (Gateway-, Server- oder öffentliche Domain) — deshalb wird dafür keine Edge-Zertifikatszeile erzeugt. Einen anderen Namen wählen oder die interne Verwendung dieses Namens ändern.`,
  certificatesEdgeDeliveryLocalWritten: (path: string, when: string) =>
    `Das Gateway liefert das Zertifikat selbst an sein eigenes nginx aus, unter „${path}“ (zuletzt geschrieben: ${when}).`,
  certificatesEdgeDeliveryLocalPending: (path: string) =>
    `Das Gateway wird das Zertifikat selbst an sein eigenes nginx ausliefern, unter „${path}“ — noch nicht geschrieben, das passiert beim nächsten Reconcile-Durchlauf.`,
  certificatesEdgeDeliveryLocalNotWanted: (path: string) =>
    `Das Gateway würde das Zertifikat selbst an sein eigenes nginx ausliefern, unter „${path}“ — aber aktuell wird dort nichts geschrieben: dafür müssen sowohl der Schalter oben aktiv sein als auch mindestens ein Name konfiguriert sein.`,
  certificatesEdgeDeliveryDownloadNote:
    'Das Gateway kann dieses Zertifikat nicht selbst an sein nginx ausliefern (kein Ausgabe-Verzeichnis konfiguriert) — Zertifikatskette und privater Schlüssel müssen heruntergeladen und auf dem vorgelagerten Proxy platziert werden.',
  certificatesEdgeDeliveryFailedNote: (path: string, err: string) =>
    `Die letzte Auslieferung an „${path}“ ist fehlgeschlagen (${err}) — bis das behoben ist, müssen Zertifikatskette und privater Schlüssel heruntergeladen und auf dem vorgelagerten Proxy platziert werden.`,
  certificatesEdgeButtonDownloadBundle: 'Zertifikatskette herunterladen',
  certificatesEdgeButtonDownloadKey: 'Privaten Schlüssel herunterladen',
  certificatesEdgeButtonShowProxyConfig: 'nginx-Konfiguration anzeigen',
  certificatesEdgeProxyConfigDialogTitle: 'Generierte nginx-Konfiguration',
  certificatesEdgeProxyConfigSnapshotNote:
    'Diese Konfiguration ist eine Momentaufnahme der aktuell gespeicherten Einstellungen: lässt sich der Mesh-Name des Gateways gerade nicht auflösen, erscheint er als „# unbekannt - bitte eintragen“; ein erneutes Erzeugen kann später ein anderes Ergebnis liefern.',
  certificatesEdgeProxyConfigCopy: 'Kopieren',
  certificatesEdgeProxyConfigClose: 'Schließen',
  certificatesEdgeButtonReissue: 'Jetzt neu ausstellen',
  certificatesEdgeReissueConfirmTitle: 'Edge-Zertifikat jetzt neu ausstellen?',
  certificatesEdgeReissueConfirmBody:
    'Das aktuell gültige Zertifikat bleibt in Betrieb, bis der Ersatz da ist. Die nächste Ausstellung nutzt den gerade konfigurierten Aussteller-Modus für dieses Zertifikat.',
  certificatesEdgeGateTitle: 'Klartext-Riegel',
  certificatesEdgeGateIntro:
    'Verweigert unverschlüsselte Portal-/API-Anfragen, sobald tatsächlich verschlüsselter Datenverkehr beobachtet wurde. Kein Ersatz für eine echte Netzwerkgrenze.',
  settingsCertEdgeRequireHttps: 'Unverschlüsselte Anfragen verweigern',
  certificatesEdgeGateDisabledHint:
    'Dieser Schalter lässt sich nur bedienen (ein- ODER ausschalten), solange eine verschlüsselte Anfrage aktuell beobachtet wird.',
  certificatesEdgeGateArmedNotEnforcingHint:
    'Der Riegel ist eingeschaltet, verweigert derzeit aber NICHTS: ohne eine aktuelle verschlüsselte Beobachtung entschärft er sich selbst. Klartext funktioniert also gerade wieder — er greift wieder, sobald verschlüsselter Verkehr erneut beobachtet wird.',
  certificatesEdgeGateLastEncrypted: (when: string) => `Zuletzt verschlüsselt: ${when}`,
  certificatesEdgeGateLastEncryptedNever: 'Noch nie beobachtet',
  certificatesEdgeGateLastPlain: (when: string) => `Zuletzt unverschlüsselt: ${when}`,
  certificatesEdgeGateLastPlainNever: 'Noch nie beobachtet',
  certificatesEdgeGateProbeButton: 'TLS jetzt prüfen',
  certificatesEdgeGateArmConfirmTitle: 'Unverschlüsselte Anfragen wirklich verweigern?',
  certificatesEdgeGateArmConfirmBody:
    'Nach dem Einschalten verweigert dieses Gateway jede unverschlüsselte Portal-/API-Anfrage — mit vier Ausnahmen, die IMMER erreichbar bleiben: die ACME-Challenge-Route (/.well-known/acme-challenge/), der Healthcheck (/healthz), die Agent-Route auf dem öffentlichen Mux (/api/agent/v1/) sowie interne Aufrufe, die das Gateway über loopback an sich selbst richtet (z. B. Hintergrund-Chat-Läufe). Das bedeutet NICHT „null Klartext“ — wer direkten Netzwerkzugriff auf den Backend-Port hat, kann diesen Riegel durch Fälschen des Hop-Headers umgehen.',
  errorCertificateEdgeHttpsNotObserved:
    'Es ist zuletzt keine verschlüsselte Anfrage bei diesem Gateway angekommen. Prüfe, ob der vorgeschaltete Proxy TLS terminiert, bevor du https erzwingst.',
  errorCertificateEdgeArmRequiresHttps:
    'Diese Anfrage selbst kam unverschlüsselt an. Schalte den Riegel über https ein, damit die Route, die du benutzt, dich nicht aussperren kann.',
  certificatesEdgeProbeOk: (name: string) =>
    name
      ? `Der Edge-Listener präsentiert ein gültiges, vertrauenswürdiges Zertifikat für „${name}“.`
      : 'Der Edge-Listener präsentiert ein gültiges, vertrauenswürdiges Zertifikat.',
  certificatesEdgeProbeUnreachable: (target: string) =>
    `Nicht erreichbar unter „${target}“ — die TCP-Verbindung oder der TLS-Handshake sind fehlgeschlagen.`,
  certificatesEdgeProbeBootstrap:
    'nginx liefert noch das wegwerfbare Bootstrap-Zertifikat aus — das Gateway hat noch kein echtes Zertifikat übergeben.',
  certificatesEdgeProbeNameMismatch: (name: string, found: string) =>
    `Das präsentierte Zertifikat deckt „${name}“ nicht ab (gefunden: ${found}).`,
  certificatesEdgeProbeChainUntrusted: 'Die Zertifikatskette lässt sich nicht verifizieren.',
  certificatesEdgeProbeExpired:
    'Das präsentierte Zertifikat ist abgelaufen (oder noch nicht gültig).',
  certificatesEdgeProbeNotConfigured:
    'Der Selbsttest ist nicht konfiguriert (OP_AI_GATEWAY_CERT_EDGE_PROBE_TARGET ist leer) — das Gateway kann seine eigene nginx nicht von sich aus erreichen.',
  serverCertificateInclude: 'Zertifikat für diesen Server verwalten',
  serverCertificateExclude: 'Für diesen Server KEIN Zertifikat verwalten',
  serverHTTPSSwitchInclude: 'Diesen Server in HTTPS-Auto-Switch einbeziehen',
  serverHTTPSSwitchExclude: 'Diesen Server vom HTTPS-Auto-Switch ausschließen',
  settingsPingTitle: 'Server-Ping',
  settingsPingServerLabel: 'Server',
  settingsPingButton: 'Ping ausführen',
  settingsPingOk: (ms: number) => `Erreichbar · ${ms} ms`,
  settingsPingFailed: (err: string) =>
    err ? `Ping fehlgeschlagen: ${err}` : 'Ping fehlgeschlagen.',
  profileLanguageTitle: 'Sprache',
  profileLanguageLabel: 'Standardsprache',
  systemSaved: 'Gespeichert.',
  roleSystemAdmin: 'System-Admin',
  save: 'Speichern',
  colorMode: 'Farbmodus',
  colorModeAuto: 'Automatisch',
  colorModeLight: 'Hell',
  colorModeDark: 'Dunkel',
  language: 'Sprache',
  openNavigation: 'Navigation öffnen',
  collapseNavigation: 'Navigation einklappen',
  tokenModelOverrideEnable: 'Modell-Override aktivieren',
  tokenModelLabel: 'Modell',
  tokenOverrideMapTitle: 'Modell-Override',
  tokenOverrideMapNote:
    'Ordne angefragte Modelle je einem Gateway-Modell zu. Ein angefragtes Modell ohne Eintrag nutzt den Rest-Eintrag (Catch-all); ohne Catch-all bleibt es unverändert.',
  tokenOverrideFromLabel: 'Angefragtes Modell',
  tokenOverrideFromPlaceholder: 'z. B. gpt-4o',
  tokenOverrideToLabel: 'Gateway-Modell',
  tokenOverrideAddRow: 'Zuordnung hinzufügen',
  tokenOverrideRemoveRow: 'Zuordnung entfernen',
  tokenOverrideCatchAllLabel: 'Rest (Catch-all)',
  tokenOverrideCatchAllNote:
    'Überschreibt alle angefragten Modelle ohne eigene Zuordnung. Leer = keine Überschreibung für die übrigen Modelle.',
  tokenOverrideCatchAllShort: 'Rest',
  tokenOverrideOffer: 'Als Modellname anbieten',
  tokenOverrideOfferHint:
    'Bietet das angefragte Modell selbst als Namen in der Modell-Liste an (erbt die API-Flavors des Zielmodells).',
  tokenOverrideHideTarget: 'Zielmodell ausblenden',
  tokenOverrideHideTargetHint:
    'Entfernt den Namen des Zielmodells aus der Modell-Liste. Zeigen mehrere Zuordnungen auf dasselbe Ziel, genügt eine gesetzte Zeile, um es auszublenden.',
  // Appended to a saved override target, rule target or fallback whose
  // Models() row has no served flavor, which the save refuses (see
  // OverrideTargetSelect).
  tokenOverrideTargetUnavailable: '(nicht verfügbar)',
  serverOverrideLabel: 'Server-Override',
  serverOverrideNote:
    'Erzwingt jede Anfrage auf einen bestimmten Server, den Sie verwalten. Leer = kein Override.',
  serverOverrideNone: '(Kein Override)',
  serverOverrideForceLabel: 'Auch bei nicht erreichbarem Server erzwingen',
  serverOverrideForceHelp:
    'Wenn deaktiviert, schlägt eine Anfrage fehl, sobald der Server deaktiviert oder nicht erreichbar ist, statt anderswo hin auszuweichen.',
  serverOverrideFilteredHint: 'Die Modellauswahl zeigt nur Modelle, die dieser Server anbietet.',
  serverOverrideLockedHint: 'Vom Token vorgegeben',
  errorServerOverrideForbidden: 'Server-Override ist für dieses Konto nicht autorisiert.',
  errorServerOverrideServerUnavailable:
    'Der Server-Override-Server ist deaktiviert oder nicht erreichbar.',
  errorServerOverrideModelUnavailable:
    'Der Server-Override-Server bietet das angeforderte Modell nicht an.',
  tokenUnknownRedirect: 'Umleitung bei unbekanntem Modell',
  tokenUnknownRedirectHint:
    'Leitet eine Anfrage nach einem Modellnamen, den es nicht gibt, an das zuletzt genutzte Modell oder den Fallback um, statt fehlzuschlagen. Modelle, die es gibt, dieser Token aber nicht aufrufen darf, werden weiterhin abgelehnt – dafür ist die folgende Option da.',
  tokenUnknownRedirectBlocked: 'Auch gesperrte Modelle umleiten',
  tokenUnknownRedirectBlockedHint:
    'Ohne diese Option greift die Umleitung nur bei einem völlig unbekannten Modellnamen. Aktiviert greift sie auch, wenn das Modell existiert, dieser Token es aber nicht aufrufen darf.',
  tokenUnknownFallback: 'Fallback-Modell',
  tokenLastUsedModel: 'Zuletzt genutztes Modell',
  tokenLastUsedModelNone: 'Noch nicht verwendet',
  tokenClaudeAliases: 'Claude-Desktop-Modell-Aliase',
  tokenClaudeAliasesHint:
    'Bietet zusätzlich zu jedem Modell, das dieser Token nutzen darf, einen neutralen Alias (anthropic-local-…) an, damit Claude Desktop und Claude Code lokale Modelle auswählen können, deren Namen sie sonst ausfiltern. Die Anzeigenamen bleiben ehrlich, und die Originalmodelle bleiben unverändert verfügbar.',
  tokenDecisionsConfidenceNormalize: 'Entscheidungs-Konfidenz normalisieren',
  tokenDecisionsConfidenceNormalizeHint:
    'Meldet die Konfidenz von Entscheidungen (/v1/decisions und /v1/systemone) immer auf einer Skala von 0 bis 1, auch wenn das Modell eine andere Skala verwendet.',
  tokenDecisionsEmulation: 'Entscheidungen per Emulation beantworten',
  tokenDecisionsEmulationHint:
    'Erlaubt, dass die Entscheidungsanfragen dieses Tokens auf einem Konto, dessen Besitzer es zulässt, per Emulation beantwortet werden. Die Antworten sind als emuliert gekennzeichnet.',
  vendorAccountDecisionEmulationTitle: 'Entscheidungs-Emulation',
  vendorAccountDecisionEmulationLabel: 'Entscheidungen per Chat-Modell emulieren',
  vendorAccountDecisionEmulationHelp:
    'Entscheidungsanfragen werden beantwortet, indem das Chat-Modell des Kontos Wahrscheinlichkeiten schätzt. Die Werte sind nicht kalibriert, das Konto ersetzt kein natives Entscheidungsmodell. Jede Antwort ist als emuliert gekennzeichnet, und jeder Token muss zusätzlich zustimmen. Klassifikationsverkehr über ein Consumer-Abonnement erweitert die Nutzungsbedingungs-Hinweise des Abonnements.',
  vendorAccountDecisionEmulationSaved: 'Einstellung gespeichert.',
  usageDecisionEmulated: 'Emuliert',
  tokenClaudeCodeUsageDisplay: 'Claude-Code-Token-Format',
  tokenClaudeCodeUsageDisplayHint:
    'Das Geheimnis bekommt die Form, die Claude Code braucht, damit es Nutzungslimits liest, wenn dieser Token als ANTHROPIC_AUTH_TOKEN verwendet wird. Die Limits selbst werden nur mit „Nutzungslimits senden“ gesendet. Bei einem bestehenden Token erzeugt eine Änderung ein neues Geheimnis.',
  tokenClaudeCodeUsageRotateWarning:
    'Beim Speichern wird der Token rotiert: Das bisherige Geheimnis funktioniert danach nicht mehr, das neue wird einmalig angezeigt.',
  tokenClaudeCodeBadge: 'Claude Code',
  tokenSendUsageLimits: 'Nutzungslimits senden',
  tokenSendUsageLimitsHint:
    'Clients (Claude Code, Codex CLI) zeigen dann die verbleibende Nutzung an. Claude Code braucht dafür zusätzlich das Claude-Code-Token-Format. Wirkt sofort, das Geheimnis bleibt unverändert.',
  tokenSendUsageLimitsServiceHint:
    'Clients (Claude Code, Codex CLI) zeigen dann die verbleibende Nutzung an. Wirkt sofort, das Geheimnis bleibt unverändert.',
  tokenCodexModelSwitchPrompt: 'Codex: Wechsel auf gpt-5.4-mini anbieten',
  tokenCodexModelSwitchPromptHint:
    'Wirkt nur zusammen mit „Nutzungslimits senden“. Codex bietet dann bei 90 % seines Hauptfensters den Wechsel auf gpt-5.4-mini an, auch wenn das Limit des Gateways das angezeigte ist.',
  tokenUsageLimitsBadge: 'Nutzungslimits',
  tokenLogCommunicationLabel: 'Kommunikation speichern',
  tokenSecretLabel: 'Geheim',
  chatSessionName: 'Chat-Sitzung (ohne Token)',
  chatSessionHint: 'Einstellungen für Chat ohne Token',
  chatSessionVendorAccessNote:
    'Wähle, welche Anbieter die Chat-Sitzung ohne Token nutzen darf. Ohne Änderung gilt: alle eigenen Anbieter, auch Gruppen.',
  chatSessionVendorAccessUnavailable:
    'Der Anbieter-Zugriff konnte gerade nicht gelesen werden und lässt sich nicht bearbeiten. Die beiden Optionen oben kannst du trotzdem speichern.',
  tokenModelOverrideColumn: 'Modell-Override',
  errorPortalTokenModelOverrideInvalid: 'Ausgewähltes Modell ist nicht verfügbar',
  tokenProjectLabel: 'Projekt',
  tokenProjectNote: 'Ordnet diesen Token einem Projekt zu, dem Sie angehören (optional).',
  tokenProjectNone: '(Kein Projekt)',
  tokenProjectColumn: 'Projekt',
  errorTokenProjectNotMember: 'Sie sind kein Mitglied dieses Projekts.',
  tokenVendorAccessLabel: 'Anbieter-Zugriff',
  tokenVendorAccessNote: 'Wähle, welche Anbieter dieser Token nutzen darf.',
  // "Alle" deckt nur die eigenen Konten des Token-Besitzers ab; ein geteiltes Konto
  // (ADR-050) braucht immer seinen eigenen Eintrag, auch neben "Alle".
  tokenVendorAccessAll: 'Alle eigenen Anbieter (auch künftige)',
  tokenVendorAccessAllHint:
    'Nutzt alle eigenen Konten unter ihrem eigenen Prefix. Mit dir geteilte Anbieter gehören nicht dazu: Sie werden unten einzeln gewählt.',
  tokenVendorAccessAccountsLabel: 'Eigene Anbieter',
  tokenVendorAccessGroupsLabel: 'Gruppen',
  tokenVendorAccessIncludeGroups: 'inkl. Gruppen',
  tokenVendorAccessSharedLabel: 'Mit mir geteilte Anbieter',
  tokenVendorAccessSharedHint:
    'Angezeigt werden nur nutzbare Anbieter, die du über eine Ressourcengruppe erreichst. Wähle sie einzeln aus; „Alle eigenen Anbieter“ schaltet sie nicht automatisch frei.',
  tokenVendorAccessPrefixToggle: 'Prefix überschreiben',
  tokenVendorAccessPrefixLabel: 'Prefix',
  tokenVendorAccessPrefixEmptyHint: 'Leer = Modelle unter Originalnamen ohne Prefix.',
  tokenVendorAccessNone: 'Keine Anbieter verbunden.',
  // Service-Token: ein Dienst besitzt keine Konten; der Anbieter-Zugriff lässt sich beim
  // Erstellen und Bearbeiten wählen, eine Rotation behält ihn.
  serviceTokenVendorAccessNote:
    'Ein Dienst besitzt keine eigenen Anbieter-Konten. Nutzbar sind nur Konten, die mit diesem Dienst geteilt sind (der Dienst gehört zu einer Ressourcengruppe, die das Konto enthält); jedes wird einzeln gewählt. Die Auswahl lässt sich über „Bearbeiten“ ändern; eine Rotation behält sie bei.',
  serviceTokenVendorAccessAccountsLabel: 'Geteilte Anbieter',
  serviceTokenVendorAccessNone: 'Es sind keine geteilten Anbieter verfügbar.',
  serviceTokenRotateKeepsVendorAccess:
    'Der Anbieter-Zugriff des Tokens bleibt bei der Rotation unverändert.',
  errorTokenVendorAccessInvalid:
    'Anbieter-Zugriff ungültig: Ein gewähltes Konto ist für diesen Token nicht erreichbar, oder ein Prefix ist ungültig.',
  errorTokenVendorAccessConflict:
    'Zwei Anbieter liefern denselben Modellnamen — vergib einen eigenen Prefix.',
  errorPortalPrincipalForbidden:
    'Für diese Änderung fehlt die Berechtigung. Manche Einstellungen lassen sich nur über eine Portal-Sitzung oder mit einem Admin-Token ändern.',
  activityEmpty: 'Keine Anfragen',
  activityStatsLabel: 'Statistik',
  activityTilesButton: 'Kacheln',
  activityTilesTitle: 'Kacheln anpassen',
  activityTotalRequests: 'Anfragen',
  activityErrorCount: 'Fehler',
  activityCachedTokens: 'Cached',
  activityCacheWriteTokens: 'Cache-Write',
  activityInputTokens: 'Verarbeitet',
  activityOutputTokens: 'Generiert',
  activityEnergyTile: 'Energie',
  activityCostTile: 'Kosten',
  activityPromptSpeed: 'Prompt-Verarbeitung',
  activityTokenSpeed: 'Token-Generierung',
  activityNoData: 'Keine Daten',
  activityCount: 'Anzahl',
  activityPromptSpeedUnit: 'Prompt-Token/s',
  activityTokenSpeedUnit: 'Token/s',
  activitySearchLabel: 'Suche (ID, Modell, Server, Token)',
  activityFilterModel: 'Modell',
  activityFilterServer: 'Server',
  activityFilterStatus: 'Status',
  activityFilterStatusAll: 'Alle',
  activityRangeLabel: 'Zeitraum',
  activityRange24h: 'Letzte 24 Stunden',
  activityRange7d: 'Letzte 7 Tage',
  activityRange30d: 'Letzte 30 Tage',
  activityRangeAll: 'Gesamter Zeitraum',
  activityRangeCustom: 'Benutzerdefiniert',
  activityRangeFrom: 'Von',
  activityRangeTo: 'Bis',
  activityScopeLabel: 'Umfang',
  activityScopeOwn: 'Meine Aktivität',
  activityScopeAll: 'Alle Nutzer',
  activityScopeSpecificUser: 'Bestimmter Nutzer',
  activityUserFilterLabel: 'Benutzer',
  activityTokenFilterLabel: 'API-Token',
  activityFilterAll: 'Alle',
  activityColumns: 'Spalten',
  activityRefresh: 'Aktualisieren',
  activityColTime: 'Zeit',
  activityColInput: 'Prompt',
  activityColOutput: 'Generiert',
  activityColPromptSpeed: 'Prompt (t/s)',
  activityColTokenSpeed: 'Ausgabe (t/s)',
  activityColLiveTokenSpeed: 'Tokens/s (live)',
  activityColLiveOutputTokens: 'Generiert (live)',
  activityColTTFT: 'TTFT',
  activityLiveTpsUpstream: 'Vom Inferenzserver gemeldet',
  activityLiveTpsGateway: 'Vom Gateway berechnet aus {n} vom Server gemeldeten Tokens',
  activityLiveTpsNone:
    'Nicht gemessen — der Inferenzserver hat keine Rate gemeldet, und es konnte noch keine berechnet werden; beides hängt vom Inferenzserver, von der Anfrage des Clients und vom Responses-Live-Timings-Schalter ab',
  activityColPath: 'Pfad',
  activityColContentType: 'Content-Type',
  activityColCached: 'Cached',
  activityColCacheWrite: 'Cache-Write',
  activityColStream: 'Stream',
  tableRequestedModel: 'Angefragt',
  activityColProviderModel: 'Provider-Modell',
  activityColProviderPath: 'Provider-Pfad',
  activityColSession: 'Session',
  activityColAgent: 'Agent',
  activityColService: 'Dienst',
  activityColEnergyWh: 'Energie (Wh)',
  activityColEnergyMarginalWh: 'Energie marginal (Wh)',
  activityColEnergySource: 'Energie-Quelle',
  activityColCostEur: 'Kosten',
  activityColCompareCost: 'Hätte gekostet',
  activityColCompareCostModel: (id: string) => `Hätte gekostet (${id})`,
  compareModelLabel: 'Vergleich mit API-Modell',
  compareModelOff: 'Aus',
  compareCostInput: 'Eingabe',
  compareCostOutput: 'Ausgabe',
  compareCostCacheRead: 'Cache-Lesen',
  compareCostCacheWrite: 'Cache-Schreiben',
  compareCostPriceNote: 'Preise pro 1 Mio. Token aus der Preistabelle',
  compareCostEstimatedNote: 'Cache-Aufteilung aus der Sitzung geschätzt',
  activityColBillingUnit: 'Abrechnungseinheit',
  activityColBillingQuantity: 'Abrechnungsmenge',
  activityColNonTokenRequests: 'Nicht-Token-Anfragen',
  activityNotTokenMetered: 'Nicht in Token abgerechnet',
  activityEnergyPartsTitle: 'Energie je Host',
  activityEnergyPartHead: 'Head',
  activityEnergyPartMember: (n: number) => `Mitglied ${n}`,
  activityEnergyPartsLabel: (wh: string) => `Energie ${wh} Wh, je Host aufgeschlüsselt`,
  activityEnergyMarginalPartsTitle: 'Energie marginal je Host',
  activityEnergyMarginalPartsLabel: (wh: string) =>
    `Energie marginal ${wh} Wh, je Host aufgeschlüsselt`,
  activityMixedUnitsHint: (n: number) => `Summe ohne ${n} nicht in Token abgerechnete Anfrage(n).`,
  energySourceHelpMeasured:
    'Gemessen: echte Leistungstelemetrie des Servers deckt das Zeitfenster dieser Anfrage lückenlos ab.',
  energySourceHelpEstimated:
    'Geschätzt: die konfigurierte Wattzahl des Servers (estimated_watts), über das Anfragefenster integriert und mit gleichzeitigen Anfragen geteilt.',
  energySourceHelpModeled: 'Modelliert: ein Koeffizient für Wh pro Ausgabe-Token wurde angewandt.',
  energySourceHelpUnpriceable:
    'Keine Grundlage: diese Anfrage wird nicht in Token abgerechnet, und der Server hat weder Telemetrie noch eine konfigurierte Wattzahl. Setze estimated_watts für diesen Server, um sie zu bepreisen.',
  energySourceHelpPending:
    'Noch nicht bepreist: der Energie-Reconciler hat diese Zeile noch nicht verarbeitet.',
  energySourceHelpMemberUnpriced:
    'Unvollständig: der Energieanteil eines Cluster-Mitglieds ließ sich nicht bepreisen (weder Telemetrie noch eine konfigurierte Wattzahl); die Summe ist ein Mindestwert.',
  billingUnitHelpImage: 'Diese Anfrage wird pro Bild abgerechnet, nicht in Token.',
  billingUnitHelpAudioSecond: 'Diese Anfrage wird pro Audiosekunde abgerechnet, nicht in Token.',
  activityCostUnit: 'Kosten-Einheit',
  vendorCostApiEquiv: (usd: string) => `API-Gegenwert: ${usd}`,
  vendorCostUnpriced: (model: string) =>
    `Kein Preis für Modell ${model} — Override in den Systemeinstellungen anlegen`,
  vendorUnpricedNote: (n: number) => `${n} Anfragen ohne Preis nicht enthalten`,
  vendorCostFactor: (factor: string) => `Faktor ${factor}`,
  vendorCostFactorLearned: (factor: string, usd: string) =>
    `Faktor ${factor} (aus ${usd} $ Nutzung gelernt)`,
  vendorPriceTitle: 'Abo-Preis',
  vendorPriceSave: 'Preis speichern',
  vendorPriceMonthly: 'Preis pro Monat',
  vendorPriceCurrency: 'Währung',
  vendorPriceFactor: 'Fester Faktor (optional)',
  vendorPriceFactorHelp:
    'Wochen-% pro 1 $ API-Gegenwert, wird genutzt solange kein Faktor gelernt ist',
  vendorPriceFactorHelpCredits:
    'Credits pro 1 $ API-Gegenwert, wird genutzt solange kein Faktor gelernt ist',
  vendorPriceAuto: 'Nutzung automatisch abrufen',
  vendorPriceAutoHelp:
    'Fragt die Nutzung beim Anbieter ab, solange über dieses Konto gearbeitet wird, höchstens alle 10 Minuten',
  vendorPriceAutoFirstNote: 'Mit dem ersten gespeicherten Preis wird dies eingeschaltet.',
  vendorPriceNoRateNote: 'Ohne Umrechnungskurs werden die Kosten dieses Kontos in $ angezeigt.',
  vendorCostsTitle: 'Kosten',
  vendorCostsPeriodLabel: 'Zeitraum',
  vendorCostsPeriodDay: 'Tag',
  vendorCostsPeriodWeek: 'Woche',
  vendorCostsPeriodMonth: 'Monat',
  vendorCostsBreakdownLabel: 'Aufschlüsselung',
  vendorCostsByModel: 'nach Modell',
  vendorCostsByUser: 'nach Benutzer',
  vendorCostsColPeriod: 'Zeitraum',
  vendorCostsColRequests: 'Anfragen',
  vendorCostsColApiEquiv: 'API-Gegenwert',
  vendorCostsColCost: 'Kosten',
  vendorCostsColModel: 'Modell',
  vendorCostsColUser: 'Benutzer',
  vendorCostsEmpty: 'Keine Anfragen in diesem Zeitraum.',
  vendorCostsSubscriptionLine: (month: string, usd: string, price: string, ratio: string) =>
    `Abo-Wert ${month}: API-Gegenwert ${usd} $ bei ${price} Abo-Preis → ${ratio}×`,
  vendorCostsSubscriptionLineNoRatio: (month: string, usd: string, price: string) =>
    `Abo-Wert ${month}: API-Gegenwert ${usd} $ bei ${price} Abo-Preis`,
  vendorCostsWindowLine: (date: string, pct: string, observed: string, gateway: string) =>
    `Fenster bis ${date}: ${pct} % verbraucht ≈ ${observed}, davon über Gateway ≈ ${gateway}`,
  vendorCostsCreditsLine: (date: string, used: string, limit: string, cost: string) =>
    `Credits bis ${date}: ${used}/${limit} ≈ ${cost}`,
  vendorCostsEstimateNote: '≈ geschätzt aus dem Nutzungsfenster des Anbieters',
  vendorCostsDeletedUser: (id: string) => `Gelöschter Benutzer (${id})`,
  vendorCostsDeletedService: (id: string) => `Gelöschter Dienst (${id})`,
  vendorCostsNoUser: 'Ohne Benutzer',
  vendorCostMonthLine: (month: string, cost: string, usd: string) =>
    `${month}: ${cost} · API-Gegenwert ${usd} $`,
  errorVendorPriceInvalid:
    'Ungültiger Preis: Preis und Faktor müssen positiv sein, die Währung EUR oder USD',
  errorVendorCostInvalidQuery: 'Ungültige Abfrage des Kostenberichts',
  vendorCostMethodApiPrice: 'Preis laut Preisliste',
  vendorCostMethodLearned: 'Geschätzt (aus Kontingent gelernt)',
  vendorCostMethodFallbackLearned: 'Geschätzt (Ersatz-Lernwert)',
  vendorCostMethodManual: 'Manuell festgelegt',
  activityCostBreakdown: (energy: string, vendor: string) => `Strom ${energy} · Anbieter ${vendor}`,
  activityGroupBy: 'Gruppieren nach',
  activityGroupAddLevel: '+ Ebene',
  activityGroupRemoveLevel: 'Ebene entfernen',
  activityGroupClear: 'Leeren',
  activityGroupNone: 'Keine',
  activityGroupSession: 'Session',
  activityGroupServer: 'Server',
  activityGroupUser: 'Nutzer',
  activityGroupToken: 'Token',
  activityGroupModel: 'Modell',
  activityGroupService: 'Dienst',
  activityGroupProject: 'Projekt',
  activityGroupCount: 'Anzahl',
  activityGroupSpan: 'Zeitraum',
  activityGroupTokenNone: '(Sitzung)',
  activityGroupServiceNone: '(kein Dienst)',
  activityGroupProjectNone: '(kein Projekt)',
  currencyUnitEur: 'Euro (€)',
  currencyUnitEurCent: 'Euro-Cent (ct)',
  currencyUnitUsd: 'US-Dollar ($)',
  currencyUnitUsdCent: 'US-Cent (US-ct)',
  activityColDuration: 'Dauer',
  activityColOwner: 'Benutzer',
  activityOwnerDisplayLabel: 'Benutzer anzeigen',
  activityOwnerName: 'Name',
  activityOwnerId: 'ID',
  activityTimeDisplayLabel: 'Zeit anzeigen',
  activityTimeAbsolute: 'Datum & Uhrzeit',
  activityTimeRelative: 'Relativ',
  activityRowsPerPage: 'Zeilen pro Seite',
  activityOf: 'von',
  activityNextPage: 'Nächste Seite',
  activityPrevPage: 'Vorherige Seite',
  activityColView: 'Ansicht',
  activityActiveTitle: 'Laufende Verbindungen',
  activityActiveEmpty: 'Keine laufenden Verbindungen',
  activityActiveElapsed: 'Laufzeit',
  activityActiveSession: 'Sitzung (ohne Token)',
  activityTsWindowLabel: 'Fenster',
  activityTsBucketLabel: 'Auflösung',
  activityChartsTitle: 'Zeitverlauf',
  activityChartsToggle: 'Diagramme ein-/ausklappen',
  tsUnitMin: 'Min',
  tsUnitHour: 'Std',
  tsUnitDay: 'Tag',
  tsUnitDays: 'Tage',
  tsUnitWeek: 'Woche',
  tsUnitWeeks: 'Wochen',
  tsUnitMonth: 'Monat',
  tsUnitMonths: 'Monate',
  tsUnitYear: 'Jahr',
  tsUnitYears: 'Jahre',
  activityTsConnections: 'Verbindungen',
  activityTsConnectionsThroughput: 'Anfragen/Bucket',
  activityTsConcurrency: 'Gleichzeitig',
  activityTsPromptThroughput: 'Prompt-Tokens/s',
  activityTsCompletionThroughput: 'Completion-Tokens/s',
  activityTsTokenThroughput: 'Tokens/s',
  activityTsUnitReqPerSec: '',
  activityTsUnitTokPerSec: 'Tok/s',
  activityEnergyChart: 'Energieverbrauch',
  serverPerformance: 'Leistung',
  serverPerfWindowLabel: 'Zeitfenster',
  serverPerfLive: 'Live',
  serverPerfPaused: 'Pausiert',
  serverPerfPauseToggle: 'Live/Pause',
  serverPerfNoAgent: 'Kein Agent meldet Daten für diesen Server.',
  serverPerfStale: (secondsAgo: number) => `Letzte Meldung vor ${secondsAgo}s`,
  serverPerfGpuUtil: 'GPU-Auslastung',
  serverPerfGpuVram: 'GPU-VRAM',
  serverPerfGpuVramMb: 'VRAM (MB)',
  serverPerfGpuTemp: 'GPU-Temperatur',
  serverPerfGpuPower: 'GPU-Leistung',
  serverPerfCpu: 'CPU-Auslastung',
  serverPerfCpuCores: 'CPU pro Core',
  serverPerfCpuPower: 'CPU-Leistung',
  serverPerfCpuTemp: 'CPU-Temperatur',
  serverPerfSystemPower: 'System-Leistung',
  serverPerfMem: 'Arbeitsspeicher',
  serverPerfLoad: 'Load-Average',
  serverPerfNet: 'Netzwerk',
  serverPerfMemUsed: 'RAM',
  serverPerfSwapUsed: 'Swap',
  serverPerfLoad1: '1 min',
  serverPerfLoad5: '5 min',
  serverPerfLoad15: '15 min',
  serverPerfNetRx: 'Empfangen',
  serverPerfNetTx: 'Gesendet',
  serverPerfTokThroughput: 'Token-Durchsatz',
  serverPerfUnitPct: '%',
  serverPerfUnitCelsius: '°C',
  serverPerfUnitWatt: 'W',
  serverPerfUnitMb: 'MB',
  serverPerfUnitBytesPerSec: 'B/s',
  serverPerfDisks: 'Speicher',
  serverPerfDiskFree: (free: string, total: string) => `${free} frei von ${total}`,
  serverPerfDiskIo: (volume: string) => `Datenträger-I/O ${volume}`,
  serverPerfDiskRead: 'Lesen',
  serverPerfDiskWrite: 'Schreiben',
  serverPerfDiskUnresolved: 'Volume nicht ermittelt',
  serverPerfDiskKindStorageBinaries: 'Binaries (Storage)',
  serverPerfDiskKindStorageModels: 'Modelle (Storage)',
  serverPerfDiskKindInstallBinaries: 'Binaries (Installation)',
  serverPerfDiskKindInstallModels: 'Modelle (Installation)',
  serverAvailability: 'Verfügbarkeit',
  availabilityHealthTimeline: 'Server-Verfügbarkeit',
  availabilityAgentTimeline: 'ServerAgent-Meldungen',
  availabilityUptimeChart: 'Uptime',
  availabilityAgentChart: 'Agent-Meldequote',
  availabilityNoData: 'Noch keine Verfügbarkeitsdaten für diesen Server.',
  availabilityStateHealthy: 'Verfügbar',
  availabilityStateDegraded: 'Eingeschränkt',
  availabilityStateUnhealthy: 'Nicht verfügbar',
  availabilityStateUnknown: 'Unbekannt',
  availabilityStatePresent: 'Agent meldet',
  availabilityStateAbsent: 'Agent aus',
  availabilityUptimeSummary: (pct: string) => `Uptime: ${pct}`,
  availabilityAgentSummary: (pct: string) => `Agent: ${pct}`,
  availabilityNetbirdTimeline: 'NetBird-Verbindung',
  availabilityNetbirdChart: 'NetBird-Uptime',
  availabilityNetbirdSummary: (pct: string) => `NetBird: ${pct}`,
  availabilityStateConnected: 'Verbunden',
  availabilityStateDisconnected: 'Getrennt',
  serverHardware: 'Hardware',
  serverResourceGroupsAction: 'Ressourcengruppen',
  serverResourceGroupsTitle: 'Ressourcengruppen (Eigentümer)',
  serverResourceGroupsColGroup: 'Ressourcengruppe',
  serverResourceGroupsColMember: 'Mitglied',
  serverResourceGroupsEmpty: 'Keine berechtigten Ressourcengruppen.',
  serverResourceGroupsJoinError: 'Server konnte nicht eingetragen werden.',
  serverResourceGroupsLeaveError: 'Server konnte nicht entfernt werden.',
  hardwareNoReport: 'Noch kein Hardware-Bericht — Agent nicht verbunden.',
  hardwareCollectedAt: 'Erfasst am',
  hardwareSystem: 'System',
  hardwareCpu: 'Prozessor',
  hardwareMemory: 'Arbeitsspeicher',
  hardwareMainboard: 'Mainboard',
  hardwareBios: 'BIOS',
  hardwareGpus: 'Grafikkarten',
  hardwareOs: 'Betriebssystem',
  hardwareKernel: 'Kernel',
  hardwareArch: 'Architektur',
  hardwareHostname: 'Hostname',
  hardwareAgentVersion: 'Agent-Version',
  hardwareCpuModel: 'Modell',
  hardwareCpuVendor: 'Hersteller',
  hardwareCpuCores: 'Kerne',
  hardwareCpuThreads: 'Threads',
  hardwareBaseClock: 'Basistakt',
  hardwareRamTotal: 'Gesamt',
  hardwareNoModules: 'Keine Modul-Details verfügbar (nur Gesamtgröße).',
  hardwareDimmLocator: 'Steckplatz',
  hardwareDimmSize: 'Größe',
  hardwareDimmType: 'Typ',
  hardwareDimmSpeed: 'Takt',
  hardwareVendor: 'Hersteller',
  hardwareProduct: 'Produkt',
  hardwareVersion: 'Version',
  hardwareGpuIndex: 'Index',
  hardwareGpuName: 'Name',
  hardwareGpuVram: 'VRAM',
  hardwareGpuDriver: 'Treiber',
  hardwareGpuUuid: 'UUID',
  captureDialogTitle: 'Kommunikation',
  captureReqHeaders: 'Request-Header',
  captureReqBody: 'Request-Body',
  captureRespHeaders: 'Response-Header',
  captureRespBody: 'Response-Body',
  captureTranslatedReqTitle: 'Übersetzte Upstream-Anfrage',
  captureTranslatedRespTitle: 'Übersetzte Upstream-Antwort',
  captureTranslatedNote:
    'Nur vorhanden, wenn die eingebaute Übersetzung verwendet wurde (an den Upstream gesendete bzw. von ihm empfangene Kommunikation).',
  capturePretty: 'Formatiert',
  captureRaw: 'Roh',
  captureChat: 'Chat',
  captureCopy: 'Kopieren',
  captureTruncated: 'Gekürzt',
  captureHeaderValue: 'Wert',
  captureHttpStatus: 'HTTP-Status',
  captureCreatedAt: 'Zeitpunkt',
  captureClose: 'Schließen',
  captureSecurityNote:
    'Verschlüsselt gespeichert; sensible Header sind entfernt. Zugriff nur für Besitzer und Admins.',
  captureDelete: 'Löschen',
  captureDeleteConfirm:
    'Diese Kommunikation wirklich löschen? Die Anfrage bleibt in der Liste, aber ohne Inhalt.',
  captureLocked: 'Geheime Kommunikation (nur für den Besitzer sichtbar)',
  captureMarkSecret: 'Geheim markieren',
  captureMarkVisible: 'Sichtbar machen',
  captureThinking: 'Denken',
  captureOutput: 'Ausgabe',
  logsNav: 'Logs',
  logsTitle: 'Gateway-Logs',
  logsLevelLabel: 'Loglevel',
  logsLevelTrace: 'Trace',
  logsLevelDebug: 'Debug',
  logsLevelInfo: 'Info',
  logsLevelWarn: 'Warnung',
  logsLevelError: 'Fehler',
  logsPause: 'Pausiert',
  logsLive: 'Live',
  logsClear: 'Leeren',
  logsEmpty: 'Noch keine Logs.',
  logsColTime: 'Zeit',
  logsColLevel: 'Level',
  logsColMsg: 'Nachricht',
  logsTracingLabel: 'Tracing',
  logsTracingHelp:
    'Zeigt jeden Methodenaufruf als Span in dieser Ansicht, wenn Tracing AN ist und das Level auf „trace“ steht.',
  services: 'Dienste',
  servicesIntro: 'Dienste (Service Accounts) für autonome Prozesse anlegen und verwalten.',
  serviceListTitle: 'Dienste-Liste',
  serviceCreate: 'Dienst anlegen',
  serviceColTokenCount: 'Tokens',
  serviceColDelegates: 'Delegierte',
  serviceNameLabel: 'Name',
  serviceDescriptionLabel: 'Beschreibung',
  serviceStatusLabel: 'Status',
  serviceAllowedModelsLabel: 'Modell-Allowlist',
  serviceAllowedModelsHelp: 'Leer = alle Modelle erlaubt.',
  serviceDelegatesLabel: 'Delegierte',
  serviceDelegatesFullGroup: 'Voll-Delegierte',
  serviceDelegatesFullHelp:
    'Dürfen alle Diensteinstellungen ändern (Allowlist, Delegierte, Status, Löschen).',
  serviceDelegatesTokenGroup: 'Token-Delegierte',
  serviceDelegatesTokenHelp: 'Dürfen nur Service-Tokens verwalten, keine Einstellungen.',
  serviceDelegatesAddLabel: 'Delegierten hinzufügen',
  serviceDelegatesAdd: 'Hinzufügen',
  serviceDelegatesEmpty: 'Keine Delegierten',
  serviceDelegatesRemove: 'Entfernen',
  serviceSettingsTitle: 'Einstellungen',
  serviceSettingsReadOnlyNote:
    'Nur Voll-Delegierte und Admins können diese Einstellungen bearbeiten.',
  serviceActionDelete: 'Löschen',
  serviceDeleteConfirm: 'Dienst wirklich löschen?',
  serviceTokensTitle: 'Service-Tokens',
  serviceTokensIntro: 'Tokens für diesen Dienst erzeugen, rotieren und löschen.',
  serviceTokenCreate: 'Token erstellen',
  serviceTokenColPrefix: 'Prefix',
  serviceTokenColExpires: 'Ablauf',
  serviceTokenColLastUsed: 'Letzte Nutzung',
  serviceTokenCurlLabel: 'Beispiel-Aufruf',
  serviceAdminGroupLabel: 'Verwaltungsgruppe(n)',
  serviceAdminGroupAuto: (name: string) => `Verwaltungsgruppe: ${name}`,
  serviceAdminGroupSystemGroupLabel: 'System-Gruppe',
  serviceAdminGroupSystemGroupAuto: (name: string) => `System-Gruppe: ${name}`,
  serviceNoAdminGroupHint:
    'Du verwaltest keine Verwaltungsgruppe mit Dienst-Verwaltung — bitte einen Eigentümer/Mitverwalter bitten, dich hinzuzufügen.',
  serviceAdminGroupsSectionTitle: 'Verwaltungsgruppen',
  serviceAdminGroupsSave: 'Verwaltungsgruppen speichern',
  serviceAdminGroupsSaved: 'Verwaltungsgruppen gespeichert.',
  // Service-side resource-group self-service (#183 Phase 0): the service-manager
  // analogue of the serverResourceGroups* keys.
  serviceResourceGroupsTitle: 'Ressourcengruppen',
  serviceResourceGroupsColGroup: 'Ressourcengruppe',
  serviceResourceGroupsColMember: 'Mitglied',
  serviceResourceGroupsEmpty: 'Keine berechtigten Ressourcengruppen.',
  serviceResourceGroupsJoinError: 'Dienst konnte nicht eingetragen werden.',
  serviceResourceGroupsLeaveError: 'Dienst konnte nicht entfernt werden.',
  resourceGroups: 'Ressourcen',
  resourceGroupsIntro:
    'Ressourcengruppen bündeln Server unter einer Verwaltungsgruppen-Verknüpfung.',
  resourceGroupListTitle: 'Ressourcengruppen-Liste',
  resourceGroupCreate: 'Ressourcengruppe anlegen',
  resourceGroupNameLabel: 'Name',
  resourceGroupStatusLabel: 'Status',
  resourceGroupColSystemGroup: 'System-Gruppe',
  resourceGroupColAdminGroups: 'Verwaltungsgruppen',
  resourceGroupColServers: 'Server',
  resourceGroupSettingsTitle: 'Einstellungen',
  resourceGroupActionDelete: 'Löschen',
  resourceGroupDeleteConfirm: 'Ressourcengruppe wirklich löschen?',
  resourceGroupAdminGroupLabel: 'Verwaltungsgruppe(n)',
  resourceGroupAdminGroupAuto: (name: string) => `Verwaltungsgruppe: ${name}`,
  resourceGroupAdminGroupSystemGroupLabel: 'System-Gruppe',
  resourceGroupAdminGroupSystemGroupAuto: (name: string) => `System-Gruppe: ${name}`,
  resourceGroupNoAdminGroupHint:
    'Du verwaltest keine Verwaltungsgruppe mit Ressourcen-Verwaltung — bitte einen Eigentümer/Mitverwalter bitten, dich hinzuzufügen.',
  resourceGroupAdminGroupsSectionTitle: 'Verwaltungsgruppen',
  resourceGroupAdminGroupsSave: 'Verwaltungsgruppen speichern',
  resourceGroupAdminGroupsSaved: 'Verwaltungsgruppen gespeichert.',
  resourceGroupServersSectionTitle: 'Server',
  resourceGroupServersLabel: 'Server dieser Ressourcengruppe',
  resourceGroupServersSave: 'Server speichern',
  resourceGroupServersSaved: 'Server gespeichert.',
  // The provider-account ("Anbieter") panel of the resource-group detail (#183).
  resourceGroupVendorAccountsSectionTitle: 'Anbieter-Konten',
  resourceGroupVendorAccountsLabel: 'Anbieter-Konten dieser Ressourcengruppe',
  resourceGroupVendorAccountsSave: 'Anbieter-Konten speichern',
  resourceGroupVendorAccountsSaved: 'Anbieter-Konten gespeichert.',
  resourceGroupProvisionsSectionTitle: 'Bereitgestellt für',
  resourceGroupProvisionsColKind: 'Art',
  resourceGroupProvisionsColTarget: 'Ziel',
  resourceGroupProvisionsEmpty: 'Keine Bereitstellungen.',
  resourceGroupProvisionsAddKindLabel: 'Art',
  resourceGroupProvisionsAddTargetLabel: 'Ziel',
  resourceGroupProvisionsAddAction: 'Hinzufügen',
  resourceGroupProvisionsRemoveAction: 'Entfernen',
  resourceGroupProvisionsSave: 'Bereitstellungen speichern',
  resourceGroupProvisionsSaved: 'Bereitstellungen gespeichert.',
  resourceGroupProvisionsNoTargetsHint: 'Keine berechtigten Ziele für diese Art.',
  resourceGroupProvisionKindUser: 'Benutzer',
  resourceGroupProvisionKindUserGroup: 'Benutzergruppe',
  resourceGroupProvisionKindAdminGroup: 'Verwaltungsgruppe',
  resourceGroupProvisionKindService: 'Dienst',
  resourceGroupStorageProvisionsSectionTitle: 'Storage-Zugriff',
  resourceGroupStorageProvisionsEmpty: 'Kein Storage-Zugriff vergeben.',
  resourceGroupStorageProvisionsAddKindLabel: 'Storage-Zugriff: Art',
  resourceGroupStorageProvisionsAddTargetLabel: 'Storage-Zugriff: Ziel',
  resourceGroupStorageProvisionsAddAction: 'Storage-Zugriff hinzufügen',
  resourceGroupStorageProvisionsRemoveAction: 'Storage-Zugriff entfernen',
  resourceGroupStorageProvisionsSave: 'Storage-Zugriff speichern',
  resourceGroupStorageProvisionsSaved: 'Storage-Zugriff gespeichert.',
  errorResourceGroupProvisionTargetInvalid: 'Das gewählte Ziel ist ungültig oder nicht sichtbar.',
  // Vendor accounts ("Anbieter"): the user's own accounts at external AI
  // vendors. The error* labels each carry exactly one backend code
  // (portal_vendor_account_endpoints.go); they stay distinct on purpose.
  providers: 'Anbieter',
  providersIntro:
    'Eigene Konten bei externen KI-Anbietern (z. B. OpenAI, Anthropic) verwalten. Zugangsdaten werden nur gespeichert und nie wieder angezeigt. Ein OpenAI-Konto mit API-Schlüssel stellt gpt-6-luna an beiden Entscheidungs-Endpunkten bereit.',
  vendorAccountListTitle: 'Anbieter-Konten',
  vendorAccountListEmpty: 'Noch keine Anbieter-Konten angelegt.',
  vendorAccountCreate: 'Anbieter-Konto anlegen',
  vendorAccountNameLabel: 'Name',
  vendorAccountVendorLabel: 'Anbieter',
  vendorAccountAuthTypeLabel: 'Authentifizierung',
  vendorAccountStatusLabel: 'Status',
  vendorAccountColVendor: 'Anbieter',
  vendorAccountColAuthType: 'Authentifizierung',
  vendorAccountColCredential: 'Zugangsdaten',
  vendorAccountCredentialSet: 'Hinterlegt',
  vendorAccountCredentialMissing: 'Fehlt',
  vendorAccountStatusNeedsReconnect: 'Neu verbinden',
  vendorOpenAI: 'OpenAI',
  vendorAnthropic: 'Anthropic',
  vendorXAI: 'xAI (Grok)',
  vendorOpenRouter: 'OpenRouter',
  vendorKilo: 'Kilo Gateway',
  vendorGoogle: 'Google Gemini',
  vendorGoogleNative: 'Google Gemini (nativ)',
  vendorOpenAICompatible: 'Benutzerdefiniert (OpenAI-kompatibel)',
  vendorAuthApiKey: 'API-Schlüssel',
  vendorAuthSubscription: 'Abonnement',
  vendorAccountApiKeyLabel: 'API-Schlüssel',
  vendorAccountApiKeySetPlaceholder: '•••• gesetzt',
  vendorAccountApiKeyClear: 'Schlüssel löschen',
  vendorAccountApiKeyNote:
    'Der Schlüssel wird nur gespeichert und nie wieder angezeigt. Einen neuen Schlüssel eingeben, um ihn zu ersetzen.',
  vendorAccountSettingsTitle: 'Einstellungen',
  vendorAccountActionDelete: 'Löschen',
  vendorAccountDeleteConfirm: 'Anbieter-Konto wirklich löschen?',
  // Sharing a provider account with the co-managers of its management groups
  // (#183): the share-level control, the management-group editor and the
  // read-only view of a member that only borrows the account through a resource
  // group. "Besitzer" is the account's owner, "Mitverwalter" a co-manager of a
  // management group who holds the vendor-account permission there.
  vendorAccountSharedBy: 'Geteilt von',
  vendorAccountShareTitle: 'Freigabe',
  vendorAccountShareIntro:
    'Legt fest, wie weit dieses Anbieter-Konto mit den Mitverwaltern seiner Verwaltungsgruppen geteilt wird.',
  vendorAccountShareLevelLabel: 'Freigabestufe',
  vendorAccountShareLevelNone: 'Nicht geteilt',
  vendorAccountShareLevelShared: 'Geteilt',
  vendorAccountShareLevelFull: 'Vollständig geteilt',
  vendorAccountShareLevelNoneNote: 'Nur der Besitzer kann dieses Konto verwalten und nutzen.',
  vendorAccountShareLevelSharedNote:
    'Mitverwalter der Verwaltungsgruppen können das Konto einsehen und betreiben. Zugangsdaten, Verwaltungsgruppen und Löschen bleiben beim Besitzer.',
  vendorAccountShareLevelFullNote:
    'Mitverwalter der Verwaltungsgruppen dürfen zusätzlich Zugangsdaten, Verwaltungsgruppen und Löschen verwalten und die Freigabe zurücknehmen.',
  vendorAccountShareSubscriptionNote:
    'Ein Abonnement-Konto lässt sich höchstens auf „Geteilt“ stellen. Verbindungstest sowie Modell- und Nutzungsaktualisierung bleiben beim Besitzer.',
  vendorAccountShareTargetLabel: 'Neue Stufe',
  vendorAccountShareRaiseAction: (level: string) => `Auf „${level}“ erhöhen`,
  vendorAccountShareLowerAction: (level: string) => `Auf „${level}“ senken`,
  vendorAccountShareStopAction: 'Freigabe beenden',
  vendorAccountShareStopConfirm:
    'Freigabe wirklich beenden? Die Verwaltungsgruppen und Ressourcengruppen-Zuordnungen des Kontos werden entfernt.',
  vendorAccountShareKeepGroupsNote: 'Die bestehenden Verwaltungsgruppen bleiben erhalten.',
  vendorAccountShareNoGroupsHint:
    'Dem Konto ist keine Verwaltungsgruppe zugeordnet. Zuerst unten eine Verwaltungsgruppe zuordnen.',
  vendorAccountShareReadOnlyNote: 'Die Freigabe dieses Kontos verwaltet der Besitzer.',
  vendorAccountShareSaved: 'Freigabe gespeichert.',
  vendorAccountShareUsageLabel: 'Nutzungswerte (Ratenlimits und Ausgaben) mit Mitgliedern teilen',
  vendorAccountShareUsageHelp:
    'Mitglieder sehen dann die Ratenlimits und Ausgaben des Kontos im Portal (Kontoseite und Dashboard) und die Ratenlimit-Fenster in Claude Code und Codex.',
  vendorAccountShareUsageSaved: 'Einstellung gespeichert.',
  // Shown in place of the sharing controls while sharing is switched off (the
  // vendor_account_sharing_enabled system setting): every account behaves as
  // personal, so nothing can be raised, lowered or reassigned.
  vendorAccountSharingOffNotice:
    'Das Teilen von Anbieter-Konten ist deaktiviert. Ein Systemadministrator kann es in den Systemeinstellungen aktivieren. Bis dahin gilt jedes Konto als persönlich; gespeicherte Freigaben bleiben erhalten und wirken wieder, sobald das Teilen aktiviert wird.',
  vendorAccountSharingOffStoredLevel: (level: string) => `Gespeicherte Freigabestufe: ${level}`,
  vendorAccountAdminGroupLabel: 'Verwaltungsgruppe(n)',
  vendorAccountAdminGroupAuto: (name: string) => `Verwaltungsgruppe: ${name}`,
  vendorAccountAdminGroupSystemGroupLabel: 'System-Gruppe',
  vendorAccountAdminGroupSystemGroupAuto: (name: string) => `System-Gruppe: ${name}`,
  vendorAccountNoAdminGroupHint:
    'Du verwaltest keine Verwaltungsgruppe mit Anbieter-Konten-Verwaltung — bitte einen Eigentümer/Mitverwalter bitten, dich hinzuzufügen.',
  vendorAccountAdminGroupsSectionTitle: 'Verwaltungsgruppen',
  vendorAccountAdminGroupsSave: 'Verwaltungsgruppen speichern',
  vendorAccountAdminGroupsSaved: 'Verwaltungsgruppen gespeichert.',
  // The owner's resource-group link of a shared provider account (#183): the
  // Anbieter-Konto analogue of the serverResourceGroups* keys.
  vendorAccountResourceGroupsTitle: 'Ressourcengruppen',
  vendorAccountResourceGroupsColGroup: 'Ressourcengruppe',
  vendorAccountResourceGroupsColMember: 'Mitglied',
  vendorAccountResourceGroupsEmpty: 'Keine berechtigten Ressourcengruppen.',
  vendorAccountResourceGroupsJoinError: 'Anbieter-Konto konnte nicht eingetragen werden.',
  vendorAccountResourceGroupsLeaveError: 'Anbieter-Konto konnte nicht entfernt werden.',
  vendorGroupsTitle: 'Gruppen',
  vendorGroupsIntro:
    'Eine Gruppe fasst mehrere Konten desselben Anbieters zusammen. Anfragen gehen an das erste nutzbare Konto der Reihenfolge; ist es erschöpft, wechselt das Gateway zum nächsten.',
  vendorGroupsEmpty: 'Noch keine Gruppen angelegt.',
  vendorGroupCreate: 'Gruppe anlegen',
  vendorGroupCreateTitle: 'Neue Gruppe',
  vendorGroupEditTitle: 'Gruppe bearbeiten',
  vendorGroupActionEdit: 'Bearbeiten',
  vendorGroupDeleteConfirm: 'Gruppe wirklich löschen? Die Konten bleiben erhalten.',
  vendorGroupThresholdFiveHour: '5-Stunden-Schwelle (%)',
  vendorGroupThresholdWeekly: 'Wochen-Schwelle (%)',
  vendorGroupThresholdCredits: 'Guthaben-Schwelle (%)',
  vendorGroupThresholdHint:
    'Gilt nur, wenn das Konto diese Kategorie meldet. Ab dieser Auslastung wechselt die Gruppe zum nächsten Konto (1–100).',
  vendorGroupThresholdInvalid: 'Schwellen müssen ganze Zahlen von 1 bis 100 sein.',
  vendorGroupMembersTitle: 'Konten der Gruppe',
  vendorGroupMembersEmpty: 'Noch keine Konten in der Gruppe.',
  vendorGroupMemberPosition: (n: number) => `Position ${n}`,
  vendorGroupMemberMoveUp: (name: string) => `${name} nach oben`,
  vendorGroupMemberMoveDown: (name: string) => `${name} nach unten`,
  vendorGroupMemberRemove: (name: string) => `${name} entfernen`,
  vendorGroupMemberAddLabel: 'Konto hinzufügen',
  vendorGroupMemberAddNone: 'Keine weiteren Konten dieses Anbieters verfügbar.',
  vendorGroupMemberFreeAt: (when: string) => `Frei ab ${when}`,
  vendorGroupStateActive: 'In Verwendung',
  vendorGroupStateAvailable: 'Bereit',
  vendorGroupStateOverThreshold: 'Über Schwelle',
  vendorGroupStateCooldown: 'Pausiert (Limit)',
  vendorGroupStateNotUsable: 'Nicht nutzbar',
  vendorGroupReasonDisabled: 'Konto deaktiviert',
  vendorGroupReasonNeedsReconnect: 'Neu verbinden',
  vendorGroupReasonSubscriptionsDisabled: 'Abonnements deaktiviert',
  vendorGroupReasonNotReachable: 'Nicht erreichbar',
  vendorAccountMemberTitle: 'Geteiltes Konto',
  vendorAccountMemberNote:
    'Dieses Konto wird über eine Ressourcengruppe bereitgestellt. Seine Modelle lassen sich nutzen, das Konto selbst aber nicht verwalten.',
  vendorAccountSubscriptionCreateNote:
    'Das Konto wird zunächst ohne Zugangsdaten angelegt. Auf der Detailseite lässt es sich anschließend mit dem Abonnement verbinden.',
  // Shown on every subscription account while the system admin has turned
  // vendor_subscriptions_enabled off: the account is kept but cannot be used.
  vendorAccountSubscriptionsDisabledNotice:
    'Abonnement-Konten sind derzeit deaktiviert. Dieses Konto kann nicht genutzt werden, bis ein Systemadministrator sie wieder zulässt.',
  // The create form's reason for the disabled "Subscription" authentication option.
  vendorAccountSubscriptionsUnavailableNote:
    'Abonnement-Konten sind derzeit von einem Systemadministrator deaktiviert, daher ist nur die Anmeldung mit einem API-Schlüssel möglich.',
  // The optional model-id prefix of an account, plus the Models panel (the
  // account's current models and the "refresh models" action).
  vendorAccountModelPrefixLabel: 'Modell-Präfix (optional)',
  vendorAccountModelPrefixNote:
    'Wird jeder Modell-ID vorangestellt, z. B. „chatgpt/“ → Modelle erscheinen als „chatgpt/gpt-6-luna“. Erlaubt: Buchstaben, Ziffern und . _ ~ : / @ + - (höchstens 64 Zeichen, kein „..“).',
  // The base URL of a configurable-root account (create form; read-only on the
  // detail) and the note that such an account is api-key only.
  vendorAccountBaseUrlLabel: 'Basis-URL',
  vendorAccountBaseUrlNote:
    'Leer lassen, um die Standardadresse des Anbieters zu verwenden. Nur https, ohne Zugangsdaten, Query und Fragment. Lässt sich nach dem Anlegen nicht mehr ändern.',
  vendorAccountBaseUrlCustomNote:
    'Pflichtangabe: die Adresse der OpenAI-kompatiblen API ohne „/v1“, z. B. „https://llm.example.com“. Nur https, ohne Zugangsdaten, Query und Fragment. Lässt sich nach dem Anlegen nicht mehr ändern.',
  vendorAccountApiKeyOnlyNote:
    'Dieser Anbieter unterstützt nur die Anmeldung mit einem API-Schlüssel.',
  vendorModelsTitle: 'Modelle',
  vendorModelsIntro:
    'Die Modelle, die dieses Konto bereitstellt. Die Modell-ID ist die ID, unter der Clients das Modell am Gateway anfragen (mit Präfix).',
  vendorModelsRefreshAction: 'Modelle aktualisieren',
  vendorModelsListLabel: 'Modelle des Kontos',
  vendorModelsColName: 'Name',
  vendorModelsColId: 'Modell-ID',
  vendorModelsEmpty: 'Für dieses Konto sind noch keine Modelle hinterlegt.',
  vendorModelsRefreshed: (n: number) =>
    n === 1 ? '1 Modell aktualisiert' : `${n} Modelle aktualisiert`,
  vendorModelsRefreshUnverifiable: 'Modelle konnten nicht aktualisiert werden',
  vendorModelsRefreshUnchanged: 'Die bisherigen Modelle bleiben unverändert.',
  vendorModelsRefreshReconnect: (connectTitle: string) =>
    `Das Konto muss neu verbunden werden, bevor sich die Modelle aktualisieren lassen: im Bereich „${connectTitle}“ erneut anmelden.`,
  vendorConnectTitle: 'Abonnement verbinden',
  vendorConnectIntro:
    'Dieses Konto mit einem Abonnement verbinden (z. B. Claude Pro/Max oder ChatGPT). Zugangsdaten werden nur gespeichert und nie wieder angezeigt.',
  vendorConnectStatusLabel: 'Verbindung',
  vendorConnectStatusConnected: 'Verbunden',
  vendorConnectStatusNotConnected: 'Nicht verbunden',
  vendorConnectReconnectNote: 'Ein erneutes Verbinden ersetzt die gespeicherten Zugangsdaten.',
  vendorConnectNeedsReconnectNote:
    'Die gespeicherte Anmeldung konnte nicht erneuert werden. Das Konto muss neu verbunden werden.',
  vendorConnectSuccess: 'Konto verbunden',
  vendorConnectBrowserTitle: 'Browser-Login',
  vendorConnectBrowserIntro:
    'Beim Anbieter anmelden und den danach angezeigten Code hier einfügen.',
  vendorConnectBeginAction: 'Verbinden',
  vendorConnectBeginAgainAction: 'Neu starten',
  vendorConnectStepOpen: '1. Anmeldung öffnen',
  vendorConnectStepOpenNote:
    'Die Anmeldung öffnet sich in einem neuen Tab. Danach zu diesem Tab zurückkehren.',
  vendorConnectOpenLogin: 'Login öffnen',
  vendorConnectStepPaste: '2. Code einfügen',
  vendorConnectCodeLabel: 'Code',
  vendorConnectCodeNote:
    'Den Code einfügen, den der Anbieter nach der Anmeldung anzeigt, alternativ „Code#State“ oder die vollständige Adresse der Weiterleitung (auch wenn die Seite nicht lädt).',
  vendorConnectCompleteAction: 'Fertigstellen',
  vendorConnectImportTitle: 'Token-Import',
  vendorConnectImportIntro:
    'Bereits vorhandene Tokens einfügen, z. B. aus der Zugangsdaten-Datei eines Kommandozeilen-Clients. Sie werden nur gespeichert und nie wieder angezeigt.',
  vendorConnectAccessTokenLabel: 'Access-Token',
  vendorConnectRefreshTokenLabel: 'Refresh-Token (optional)',
  vendorConnectExpiresAtLabel: 'Gültig bis (optional)',
  vendorConnectExpiresAtNote: 'Ohne Angabe gilt das Ablaufdatum als unbekannt.',
  vendorConnectImportAction: 'Tokens importieren',
  vendorConnectGuideTitle: 'Wo finde ich das Token?',
  vendorConnectGuideClaudeTitle: 'Claude Code',
  vendorConnectGuideClaudeBody:
    'Datei ~/.claude/.credentials.json, Feld claudeAiOauth.accessToken. Unter macOS alternativ der Schlüsselbund-Eintrag „Claude Code-credentials“. Ein langlebiges Token erzeugt der Befehl claude setup-token.',
  vendorConnectGuideCodexTitle: 'Codex',
  vendorConnectGuideCodexBody: 'Datei ~/.codex/auth.json, Feld tokens.access_token.',
  vendorConnectFileAction: 'auth.json / .credentials.json hochladen',
  vendorConnectFileNote:
    'Die Datei wird nur in diesem Browser gelesen und nie hochgeladen. Übertragen werden nur Access-Token, Refresh-Token und Ablaufdatum, und der Import startet sofort.',
  vendorConnectManualHint: 'Oder die Tokens von Hand einfügen:',
  vendorConnectFileTooLarge:
    'Die Datei ist zu groß (höchstens 1 MiB). Eine Zugangsdaten-Datei hat nur wenige KiB; wurde die richtige Datei gewählt?',
  vendorConnectFileReadFailed: 'Die Datei konnte nicht gelesen werden.',
  vendorConnectFileVendorMismatch: (fileVendor: string, accountVendor: string) =>
    `Diese Datei gehört zu ${fileVendor}, dieses Konto ist aber ein ${accountVendor}-Konto. Eine passende Datei wählen.`,
  vendorConnectFileErrorNotJson:
    'Die Datei ist kein gültiges JSON. Die Zugangsdaten-Datei unverändert hochladen.',
  vendorConnectFileErrorNotObject:
    'Die Datei muss ein JSON-Objekt enthalten, wie die auth.json von Codex oder die .credentials.json von Claude Code.',
  vendorConnectFileErrorUnrecognised:
    'Die Datei ist keine bekannte Zugangsdaten-Datei. Eine auth.json von Codex oder eine .credentials.json von Claude Code hochladen.',
  vendorConnectFileErrorAmbiguous:
    'Die Datei sieht sowohl wie eine auth.json von Codex als auch wie eine .credentials.json von Claude Code aus. Sie in auth.json oder .credentials.json umbenennen oder nur eine der beiden hochladen.',
  vendorConnectFileErrorClaudeNoAccessToken:
    'In der Claude-Code-Datei fehlt claudeAiOauth.accessToken. Eine .credentials.json hochladen, die ein Access-Token enthält.',
  vendorConnectFileErrorCodexIdTokenOnly:
    'Diese auth.json enthält ein id_token, aber kein tokens.access_token. Das id_token ist ein Identitäts-Token und kann nicht importiert werden. Eine Datei mit access_token hochladen oder das access_token selbst einfügen.',
  vendorConnectFileErrorCodexNoAccessToken:
    'Diese auth.json enthält kein tokens.access_token. In Codex mit ChatGPT anmelden, damit die auth.json ein access_token enthält; ein reiner API-Schlüssel lässt sich nicht importieren.',
  vendorConnectDeviceTitle: 'Device-Code',
  vendorConnectDeviceIntro:
    'Nur für OpenAI. Einen kurzen Code auf der Seite des Anbieters eingeben; die Verbindung schließt sich danach hier automatisch ab. Funktioniert auch bei einem entfernten Gateway.',
  vendorConnectDeviceStartAction: 'Device-Code starten',
  vendorConnectDeviceCodeLabel: 'Bestätigungscode',
  vendorConnectDeviceInstructions:
    'Die Seite des Anbieters öffnen, diesen Code dort eingeben und die Anmeldung bestätigen. Diese Seite wartet und schließt die Verbindung automatisch ab.',
  vendorConnectDeviceOpenAction: 'Seite öffnen',
  vendorConnectDeviceWaiting: 'Warte auf die Bestätigung beim Anbieter …',
  vendorConnectDeviceRetrying:
    'Der Anbieter ist gerade nicht erreichbar. Es wird weiter versucht …',
  vendorConnectDeviceTimedOut:
    'Zeitlimit erreicht: Der Code wurde nicht rechtzeitig bestätigt. Den Device-Code neu starten.',
  vendorUsageTitle: 'Nutzung & Limits',
  dashboardVendorUsageTitle: 'Anbieter — Nutzung & Limits',
  dashboardVendorGroupsTitle: 'Anbieter — Gruppen',
  dashboardVendorGroupActiveMember: (name: string) => `Aktiv: ${name}`,
  dashboardVendorGroupNoActiveMember: 'Kein Konto nutzbar',
  dashboardVendorGroupLineActive: 'aktiv',
  dashboardVendorGroupLineReady: 'bereit',
  dashboardVendorGroupLineOverThreshold: (detail: string, freeAt: string) =>
    `über Schwelle: ${detail}, frei ab ${freeAt}`,
  dashboardVendorGroupLineOverThresholdBare: 'über Schwelle',
  dashboardVendorGroupLineCooldown: (until: string, model: string) =>
    `gesperrt bis ${until} (${model})`,
  dashboardVendorGroupLineNotUsable: (reason: string) => `nicht nutzbar: ${reason}`,
  dashboardVendorGroupWindowFiveHour: '5h',
  dashboardVendorGroupWindowWeekly: 'Woche',
  dashboardVendorGroupWindowCredits: 'Guthaben',
  vendorUsageIntro:
    'Verbrauch in Prozent des Limits beim Anbieter; absolute Werte nennt der Anbieter nicht. Angezeigt werden nur die Limits, die der Anbieter für dieses Konto meldet. Der Stand wird mit jeder über das Gateway bedienten Anfrage aktualisiert.',
  vendorUsageFiveHour: '5-Stunden-Limit',
  vendorUsageWeekly: 'Wochen-Limit',
  vendorUsagePercentUsed: (pct: number) => `${pct} % genutzt`,
  vendorUsageResetsIn: (time: string) => `Zurückgesetzt in ${time}`,
  vendorUsageResetPassed:
    'Das Zeitfenster wurde inzwischen zurückgesetzt; der Wert wird mit der nächsten Anfrage aktualisiert.',
  vendorUsageEmpty: 'Für dieses Konto sind noch keine Limits des Anbieters bekannt.',
  vendorUsageCreditBalance: 'Guthaben',
  vendorUsageIntroSpend:
    'Verbrauch beim Anbieter: Anteil am Limit sowie das Credit-Kontingent des Tarifs, soweit der Anbieter es nennt. Das Credit-Kontingent wird nicht mit jeder Anfrage aktualisiert, sondern beim Öffnen dieser Ansicht (höchstens alle fünf Minuten), per Schaltfläche, beim Aktualisieren der Modelle und beim erneuten Verbinden des Kontos.',
  vendorUsageSpendLabel: 'Credit-Kontingent',
  vendorUsageCredits: 'Credits',
  vendorUsageSpendNumber: (n: number) =>
    n.toLocaleString('de-DE', { maximumFractionDigits: 1, useGrouping: false }),
  vendorUsageSpendLine: (amount: string, pct: number) => `${amount} (${pct} %)`,
  vendorUsageSpendUsed: (used: string, unit: string) => `${used} ${unit} genutzt`,
  vendorUsageSpendLimit: (limit: string, unit: string) => `Limit: ${limit} ${unit}`,
  vendorUsageUnlimited: 'Unbegrenzt',
  vendorUsageNoCredits: 'Keine Credits',
  vendorUsageUpdatedAt: (ago: string) => `Zuletzt aktualisiert: ${ago}`,
  vendorUsageRefreshAction: 'Aktualisieren',
  vendorUsageRefreshed: 'Nutzung aktualisiert',
  vendorUsageRefreshUnverifiable: 'Nutzung konnte nicht aktualisiert werden',
  vendorUsageRefreshUnchanged: 'Der bisherige Stand bleibt unverändert.',
  vendorUsageRefreshUnsupported:
    'Für dieses Konto lässt sich die Nutzung nicht beim Anbieter abfragen.',
  vendorCheckTitle: 'Zugangsdaten prüfen',
  vendorCheckIntro:
    'Der Test fragt nur beim Anbieter nach, ob die gespeicherten Zugangsdaten akzeptiert werden. Er prüft nicht, ob ein bestimmtes Modell verfügbar ist: Schlägt ein Chat trotz gültiger Zugangsdaten fehl, liegt es am Modell und nicht an der Anmeldung.',
  vendorCheckAction: 'Verbindung testen',
  vendorCheckValid: 'Zugangsdaten gültig',
  vendorCheckInvalid: 'Zugangsdaten abgelehnt',
  vendorCheckUnverifiable: 'Zugangsdaten konnten nicht geprüft werden',
  vendorCheckDetail: (detail: string) => `Technische Angabe: ${detail}`,
  errorVendorAccountNotFound: 'Anbieter-Konto nicht gefunden',
  errorVendorAccountNameRequired: 'Name des Anbieter-Kontos ist erforderlich',
  errorVendorAccountVendorInvalid: 'Ungültiger Anbieter',
  errorVendorAccountAuthTypeInvalid: 'Ungültige Authentifizierungsart',
  errorVendorAccountStatusInvalid: 'Ungültiger Status des Anbieter-Kontos',
  errorVendorAccountForbidden: 'Keine Berechtigung für diese Aktion am Anbieter-Konto',
  errorVendorAccountApiKeyNotAllowed:
    'Ein API-Schlüssel kann nur bei einem Konto mit API-Schlüssel-Authentifizierung gesetzt werden',
  errorVendorAccountApiKeyInvalid:
    'Der API-Schlüssel darf nicht leer sein; zum Entfernen die Schaltfläche „Schlüssel löschen“ verwenden',
  errorVendorAccountApiKeyKeyRequired:
    'Zum Speichern eines API-Schlüssels ist ein Verschlüsselungsschlüssel auf dem Gateway erforderlich',
  errorVendorAccountsModuleDisabled:
    'Anbieter-Konten sind deaktiviert. Ein Systemadministrator kann sie in den Systemeinstellungen aktivieren.',
  errorVendorSubscriptionsDisabled:
    'Abonnement-Konten sind deaktiviert. Ein Systemadministrator kann sie in den Systemeinstellungen zulassen. Konten mit API-Schlüssel sind nicht betroffen.',
  // Sharing (#183): the two sharing switches, and the 400/409 refusals of the
  // share-level and management-group endpoints. Each carries exactly one code.
  errorVendorAccountsSharingDisabled:
    'Das Teilen von Anbieter-Konten ist deaktiviert. Ein Systemadministrator kann es in den Systemeinstellungen aktivieren.',
  errorVendorSubscriptionSharingDisabled:
    'Das Teilen von Abonnement-Konten ist deaktiviert. Ein Systemadministrator kann es in den Systemeinstellungen zulassen. Konten mit API-Schlüssel sind nicht betroffen.',
  errorVendorAccountShareLevelUnchanged:
    'Die Freigabestufe des Kontos hat sich inzwischen geändert. Die Ansicht aktualisieren und erneut versuchen.',
  errorVendorAccountSubscriptionShareCapped:
    'Ein Abonnement-Konto lässt sich höchstens auf „Geteilt“ stellen, nie vollständig.',
  errorVendorAccountAdminGroupRequired:
    'Zum Teilen ist mindestens eine Verwaltungsgruppe erforderlich.',
  errorVendorAccountAdminGroupInvalid:
    'Eine der gewählten Verwaltungsgruppen ist ungültig oder darf nicht verwendet werden.',
  errorVendorAccountAdminGroupParentMismatch:
    'Die Verwaltungsgruppen müssen unter derselben System-Gruppe liegen.',
  errorVendorAccountRootMismatch:
    'Die Verwaltungsgruppen müssen unter der System-Gruppe liegen, in der das Konto bereits geteilt ist.',
  errorVendorAccountNotShared:
    'Das ist nur bei einem geteilten Konto möglich. Zuerst die Freigabestufe erhöhen.',
  errorResourceGroupVendorAccountSystemGroupMismatch:
    'Das Anbieter-Konto muss zur System-Gruppe der Ressourcengruppe gehören.',
  errorVendorAccountNotSubscription:
    'Nur ein Konto mit Abonnement-Authentifizierung kann mit einem Abonnement verbunden werden',
  errorVendorAccountConnectTokenRequired: 'Ein Access-Token ist erforderlich',
  errorVendorAccountConnectCodeRequired:
    'Den Code einfügen, den der Anbieter nach der Anmeldung angezeigt hat',
  errorVendorAccountConnectState:
    'Für dieses Konto läuft keine Anmeldung, sie ist abgelaufen oder der eingefügte State passt nicht. Die Anmeldung neu starten.',
  errorVendorAccountConnectRejected:
    'Der Anbieter hat den Code abgelehnt. Den Code prüfen oder die Anmeldung neu starten.',
  errorVendorAccountConnectUpstream:
    'Der Anbieter ist nicht erreichbar oder hat unerwartet geantwortet. Später erneut versuchen.',
  errorVendorAccountConnectKeyRequired:
    'Zum Speichern eines Abonnements ist ein Verschlüsselungsschlüssel auf dem Gateway erforderlich',
  errorVendorAccountConnectFailed: 'Das Konto konnte nicht verbunden werden',
  errorVendorAccountConnectInvalidCredentials:
    'Der Anbieter hat das Token abgelehnt. Prüfen, ob es aktuell, vollständig kopiert und ein Access-Token (kein id_token) ist. Es wurde nichts gespeichert.',
  errorVendorAccountCheckFailed: 'Die Verbindung konnte nicht geprüft werden',
  errorVendorAccountCredentialUnreadable:
    'Die gespeicherten Zugangsdaten konnten nicht gelesen werden. Das Konto neu verbinden (bei einem API-Schlüssel: den Schlüssel neu setzen).',
  errorVendorAccountDeviceNotSupported: 'Der Device-Code-Login ist nur für OpenAI-Konten verfügbar',
  errorVendorAccountDeviceConnectState:
    'Für dieses Konto läuft kein Device-Code-Login oder er ist abgelaufen. Den Device-Code neu starten.',
  errorVendorAccountModelPrefixInvalid:
    'Ungültiges Modell-Präfix: erlaubt sind höchstens 64 Zeichen aus Buchstaben, Ziffern und . _ ~ : / @ + -, ohne „..“',
  errorVendorAccountBaseUrlRequired:
    'Für einen benutzerdefinierten OpenAI-kompatiblen Anbieter ist eine Basis-URL erforderlich',
  errorVendorAccountBaseUrlInvalid:
    'Ungültige Basis-URL: erlaubt ist nur eine https-Adresse ohne Zugangsdaten, Query und Fragment',
  errorVendorAccountRefreshFailed: 'Die Modelle konnten nicht aktualisiert werden',
  errorVendorAccountUsageRefreshFailed: 'Die Nutzung konnte nicht aktualisiert werden',
  errorVendorAccountGroupNotFound: 'Gruppe nicht gefunden',
  errorVendorAccountGroupNameRequired: 'Die Gruppe braucht einen Namen',
  errorVendorAccountGroupVendorInvalid: 'Unbekannter Anbieter für die Gruppe',
  errorVendorAccountGroupModelPrefixInvalid:
    'Ungültiges Modell-Präfix: erlaubt sind höchstens 64 Zeichen aus Buchstaben, Ziffern und . _ ~ : / @ + -, ohne „..“',
  errorVendorAccountGroupStatusInvalid: 'Ungültiger Gruppenstatus',
  errorVendorAccountGroupThresholdInvalid: 'Schwellen müssen ganze Zahlen von 1 bis 100 sein',
  errorVendorAccountGroupMemberVendorMismatch:
    'Ein Konto gehört zu einem anderen Anbieter als die Gruppe',
  errorVendorAccountGroupMemberUnreachable: 'Ein Konto ist für dich nicht erreichbar',
  errorVendorAccountGroupMemberDuplicate: 'Ein Konto ist mehrfach in der Gruppe',
  errorVendorAccountGroupPrefixConflict:
    'Dieses Präfix kollidiert mit einem anderen Konto oder einer anderen Gruppe',
  errorVendorAccountGroupForbidden: 'Keine Berechtigung für diese Aktion an der Gruppe',
  errorSystemVendorOpenAICodexClientVersionInvalid:
    'Ungültige Codex-Client-Version: mit einer Ziffer beginnen, höchstens 64 Zeichen aus Buchstaben, Ziffern und . _ + -',
  // System settings: the vendor-accounts master flag and the routing precedence.
  systemVendorAccountsIntro:
    'Optionales Anbieter-Modul: Benutzer können eigene Konten bei externen KI-Anbietern (z. B. OpenAI, Anthropic) hinterlegen.',
  systemVendorAccountsEnabledLabel: 'Anbieter aktivieren',
  systemVendorAccountsEnabledNote:
    'Aus (Standard): Der Menüpunkt „Anbieter“ ist ausgeblendet und alle Anbieter-Funktionen sind deaktiviert. Bereits angelegte Konten bleiben erhalten.',
  systemVendorSubscriptionsEnabledLabel: 'Abonnement-Konten zulassen',
  systemVendorSubscriptionsEnabledNote:
    'Abonnement-Konten (OAuth-Anmeldung mit einem ChatGPT- oder Claude-Abonnement) sind experimentell und verstoßen gegen die Nutzungsbedingungen der Anbieter für Privatkunden. Aus: Abonnement-Konten können weder angelegt noch verbunden oder genutzt werden; bereits angelegte Konten bleiben erhalten, sind aber nicht nutzbar. Konten mit API-Schlüssel sind nicht betroffen.',
  systemVendorAccountSharingEnabledLabel: 'Teilen von Anbieter-Konten zulassen',
  systemVendorAccountSharingEnabledNote:
    'Aus (Standard): Jedes Anbieter-Konto gilt als persönlich. Gespeicherte Freigaben bleiben erhalten, wirken aber nicht, und die Freigabe-Funktionen (Freigabestufe, Verwaltungsgruppen, Ressourcengruppen) sind im Portal ausgeblendet. Ein: Administratoren können ihre eigenen Konten für Verwaltungsgruppen freigeben und über Ressourcengruppen anbieten. Wirkt nur, solange Anbieter aktiviert sind.',
  systemVendorSubscriptionSharingEnabledLabel: 'Teilen von Abonnement-Konten zulassen',
  systemVendorSubscriptionSharingEnabledNote:
    'Abonnement-Konten sind experimentell und verstoßen gegen die Nutzungsbedingungen der Anbieter für Privatkunden; sie lassen sich höchstens auf „Geteilt“ stellen. Wirkt nur, solange das Teilen von Anbieter-Konten zugelassen ist (solange es aus ist, nicht änderbar). Aus: Abonnement-Konten können nicht geteilt werden. Konten mit API-Schlüssel sind nicht betroffen.',
  systemVendorAccountRoutingModeLabel: 'Vorrang bei der Anbieter-Auswahl',
  systemVendorAccountRoutingModeNote:
    'Legt fest, ob ein eigenes Anbieter-Konto Vorrang vor selbst gehosteten und gemeinsamen Servern hat. Wirkt nur, solange Anbieter aktiviert sind.',
  vendorRoutingModeVendorFirst: 'Eigenes Anbieter-Konto zuerst',
  vendorRoutingModeFallbackOnly: 'Anbieter-Konto nur als Ausweichlösung',
  systemVendorOpenAICodexClientVersionLabel: 'Codex-Client-Version (OpenAI)',
  systemVendorOpenAICodexClientVersionNote:
    'Version der Codex-App, mit der die Modellerkennung für OpenAI-Abonnements anfragt. Bei neuen OpenAI-Releases hochziehen, sonst fehlen neue Modelle. Leer lassen für den Standardwert.',
  settingsAnthropicPromptCaching: 'Anthropic Prompt-Caching',
  settingsAnthropicPromptCachingHelp:
    'Cacht wiederholten Kontext bei Anthropic-Modellen (spart Kosten; experimentell).',
  settingsResourceProvisioningEnforceLabel: 'Ressourcengruppen-Bereitstellung erzwingen',
  settingsResourceProvisioningEnforceHelp:
    'Aus: bereitgestellte Ziele sind eine zusätzliche Freigabe (Opt-in). An: nur bereitgestellte Benutzer/Gruppen/Dienste dürfen die Server der Ressourcengruppe nutzen (Deny-by-default).',
  limitsTitle: 'Limits',
  limitsSubtitle:
    'Optionale Rate-Limits, Quotas und Kosten-Budgets für diesen Prinzipal. Leer/0 = aus.',
  limitRateTitle: 'Rate-Limit',
  limitRateRequestsLabel: 'Anfragen (Fenster)',
  limitRateWindowLabel: 'Fenster (Sekunden)',
  limitRequestQuotaTitle: 'Request-Quota',
  limitRequestQuotaLabel: 'Anfragen (Periode)',
  limitTokenQuotaTitle: 'Token-Quota',
  limitTokenQuotaLabel: 'Tokens (Periode)',
  limitCostBudgetTitle: 'Kosten-Budget',
  limitCostBudgetLabel: 'Betrag',
  limitPeriodLabel: 'Periode',
  limitPeriodOff: 'Aus',
  limitPeriodHour: 'Stunde',
  limitPeriodDay: 'Tag',
  limitPeriodWeek: 'Woche',
  limitPeriodMonth: 'Monat',
  errorLimitValidationFailed: 'Limit-Konfiguration ist ungültig.',
  vendorLimitBudgetTitle: 'Anbieter-Kostenbudget',
  vendorLimitBudgetHelp:
    'Budget für die Kosten bei externen Anbietern. Leer/0 = aus. Nach Erreichen gilt eine Toleranz, danach werden Anfragen gesperrt.',
  vendorLimitAmountLabel: 'Anbieter-Betrag',
  vendorLimitCurrencyLabel: 'Währung',
  vendorLimitToleranceLabel: 'Toleranz (%)',
  vendorLimitToleranceHelp: 'Leer = Standard (10 %)',
  vendorLimitStatusOk: 'OK',
  vendorLimitStatusWarning: 'Warnung',
  vendorLimitStatusBlocked: 'Gesperrt',
  vendorLimitStatusUnavailable: 'Stand nicht verfügbar',
  vendorLimitFigures: (spend: string, amount: string, currency: string) =>
    `${spend} / ${amount} ${currency}`,
  vendorLimitResetLine: (date: string) => `Setzt zurück am ${date}`,
  vendorLimitConversionMissing: 'Umrechnungsfaktor fehlt',
  vendorLimitKindPerUser: 'Mein Anteil am Konto',
  vendorLimitKindTotal: 'Konto gesamt',
  vendorLimitsTitle: 'Limits',
  vendorLimitsSubtitle:
    'Kostenlimits für dieses Konto, je Periode. Nach Erreichen gilt eine Toleranz, danach werden Anfragen gesperrt.',
  vendorLimitsPerUser: 'Pro Mitnutzer',
  vendorLimitsTotal: 'Konto gesamt',
  vendorLimitsRemove: 'Entfernen',
  vendorLimitsSave: 'Limits speichern',
  vendorLimitsUsersTitle: 'Verbrauch je Mitnutzer',
  vendorLimitsUserColumn: 'Mitnutzer',
  vendorLimitsSpendColumn: 'Verbrauch',
  vendorLimitsStatusColumn: 'Status',
  vendorLimitsNoUsers: 'Noch kein Verbrauch in dieser Periode.',
  vendorLimitsDeletedUser: 'Gelöschter Mitnutzer',
  vendorLimitsMineTitle: 'Meine Limits',
  vendorLimitsDashboardWarning: 'Anbieter-Limit erreicht (Toleranz läuft)',
  vendorLimitsDashboardBlocked: 'Anbieter-Limit überschritten – Anfragen gesperrt',
  vendorLimitsDashboardUnavailable: 'Stand der Anbieter-Limits derzeit nicht verfügbar',
  errorVendorLimitInvalid:
    'Ungültiges Limit: Betrag positiv, Währung EUR oder USD, Periode Tag, Woche oder Monat, Toleranz 0 bis 100',
  errorLimitUserNotFound: 'Benutzer nicht gefunden.',
  userActionLimits: 'Limits',
  userLimitsDialogSubtitle:
    'Gilt für die gesamte Nutzung dieses Benutzers (API-Tokens und Chat/Sitzung).',
  limitUsageRequestsLine: (used: number, threshold: number) =>
    `${used} / ${threshold} Anfragen in dieser Periode`,
  limitUsageTokensLine: (used: number, threshold: number) =>
    `${used} / ${threshold} Tokens in dieser Periode`,
  limitUsageCostLine: (used: number, threshold: number) =>
    `${used} / ${threshold} Kosten in dieser Periode`,
  groups: 'Gruppen',
  groupsIntro:
    'Organisiere Benutzer in Gruppen und steuere, wer wen sehen, verwalten und einladen darf.',
  groupsSystemTitle: 'System-Gruppen',
  groupsAdminTitle: 'Verwaltungsgruppen',
  groupsUserTitle: 'Meine Gruppen',
  groupsInvitationsTitle: 'Einladungen',
  groupsInvitationsEmpty: 'Keine offenen Einladungen.',
  groupsInvitedByLabel: 'Eingeladen von',
  groupsColParent: 'Übergeordnete Gruppe',
  groupsColOwner: 'Eigentümer',
  groupsColMembers: 'Mitglieder',
  groupsColManagers: 'Mitverwalter',
  groupsColMyRole: 'Meine Rolle',
  groupsOwnerSelf: 'Ich',
  groupsRoleOwner: 'Eigentümer',
  groupsRoleManager: 'Mitverwalter',
  groupsRoleMember: 'Mitglied',
  groupsPermUsers: 'Benutzer-Verwaltung',
  groupsPermGroup: 'Gruppen-Änderung',
  groupsPermServers: 'Server-Verwaltung',
  groupsPermServices: 'Dienst-Verwaltung',
  groupsPermResources: 'Ressourcen-Verwaltung',
  groupsPermVendorAccounts: 'Anbieter-Konten-Verwaltung',
  groupsPermStorageServers: 'Storage-Server verwalten',
  groupsActionRename: 'Umbenennen',
  groupsActionMembers: 'Mitglieder verwalten',
  groupsActionDelete: 'Löschen',
  groupsActionLeave: 'Verlassen',
  groupsActionAccept: 'Annehmen',
  groupsActionDecline: 'Ablehnen',
  groupsActionAdd: 'Hinzufügen',
  groupsActionInvite: 'Einladen',
  groupsActionPromote: 'Zum Mitverwalter befördern',
  groupsActionDemote: 'Als Mitverwalter entfernen',
  groupsActionRemoveMember: 'Mitglied entfernen',
  groupsActionTransfer: 'Besitz übertragen',
  groupsCreateSystemTitle: 'System-Gruppe erstellen',
  groupsCreateAdminTitle: 'Verwaltungsgruppe erstellen',
  groupsCreateUserTitle: 'Benutzer-Gruppe erstellen',
  groupsEditTitle: 'Gruppe umbenennen',
  groupsMembersTitle: (name: string) => `Mitglieder – ${name}`,
  groupsParentLabel: 'Übergeordnete Gruppe',
  groupsParentAuto: (name: string) => `Übergeordnete Gruppe: ${name}`,
  groupsNoSystemGroupHint:
    'Du bist in keiner System-Gruppe Mitglied — bitte an einen System-Admin wenden.',
  groupsNoAdminGroupHint:
    'Du bist in keiner Verwaltungsgruppe Mitglied — bitte an einen Admin wenden.',
  groupsOwnerLabel: 'Eigentümer (Admin)',
  groupsOwnerNoSystemGroupHint: 'Dieser Admin ist in keiner System-Gruppe — bitte zuerst zuordnen.',
  groupsAddMembersLabel: 'Kandidaten',
  groupsAddMembersHelp: 'Wähle Benutzer aus, die du hinzufügen bzw. einladen möchtest.',
  groupsRosterLabel: 'Aktuelle Mitglieder',
  groupsRosterEmpty: 'Keine Mitglieder.',
  groupsMemberStateInvited: 'Eingeladen',
  groupsManageLabel: 'Verwaltung',
  groupsPromoteSelectLabel: 'Mitglied',
  groupsDemoteSelectLabel: 'Mitverwalter',
  groupsTransferSelectLabel: 'Neuer Eigentümer',
  groupsDeleteConfirmTitle: 'Gruppe löschen?',
  groupsDeleteConfirmBody:
    'Die Gruppe und alle Untergruppen werden entfernt. Diese Aktion kann nicht rückgängig gemacht werden.',
  groupsDeleteCoupledHint: (names: string) =>
    `Diese Gruppe ist mit diesen gekoppelten Projekten verknüpft: ${names}. Beim Löschen werden sie zu normalen, leeren Projekten ohne Eigentümer.`,
  groupsLeaveConfirmTitle: 'Gruppe verlassen?',
  groupsLeaveConfirmBody: 'Du wirst aus dieser Gruppe entfernt.',
  groupsTransferConfirmTitle: 'Besitz übertragen?',
  groupsTransferConfirmBody:
    'Der angegebene Mitverwalter wird neuer Eigentümer dieser Gruppe. Diese Aktion kann nicht direkt rückgängig gemacht werden.',
  errorGroupNotFound: 'Gruppe nicht gefunden.',
  errorGroupNameConflict: 'Es existiert bereits eine Gruppe mit diesem Namen.',
  errorGroupNameInvalid: 'Der Gruppenname ist ungültig.',
  errorGroupParentInvalid: 'Die übergeordnete Gruppe ist ungültig.',
  errorGroupTierInvalid: 'Die Gruppen-Ebene ist ungültig.',
  errorGroupMemberNotVisible: 'Dieser Benutzer ist für dich nicht sichtbar.',
  errorGroupNotParentMember: 'Der Benutzer ist kein Mitglied der übergeordneten Gruppe.',
  errorGroupCandidateInvalid: 'Dieser Benutzer ist für diese Aktion nicht geeignet.',
  errorGroupForbidden: 'Diese Aktion ist nicht erlaubt.',
  errorUserNoSystemGroup:
    'Du bist in keiner System-Gruppe Mitglied — bitte an einen System-Admin wenden.',
  errorUserSystemGroupRequired:
    'Du bist in mehreren System-Gruppen Mitglied — bitte eine auswählen.',
  errorUserSystemGroupInvalid:
    'Diese System-Gruppe ist nicht gültig oder gehört nicht zu deinen eigenen.',
  projects: 'Projekte',
  projectsIntro: 'Ordne API-Token Projekten zu und teile die Verwaltung mit Benutzern und Gruppen.',
  projectName: 'Name',
  projectDescription: 'Beschreibung',
  projectsColOwner: 'Eigentümer',
  projectsColMyRole: 'Meine Rolle',
  projectsColMembers: 'Mitglieder',
  projectsColGroups: 'Gruppen',
  projectsColTotalTokens: 'Tokens gesamt',
  projectsOwnerSelf: 'Ich',
  projectsRoleOwner: 'Eigentümer',
  projectsRoleMember: 'Mitglied',
  projectsRoleNone: 'Keine',
  projectsActionRename: 'Umbenennen',
  projectsActionMembers: 'Mitglieder verwalten',
  projectsActionTokens: 'Tokens verwalten',
  projectsActionDelete: 'Löschen',
  projectsActionTransfer: 'Besitz übertragen',
  projectsActionAdd: 'Hinzufügen',
  projectsActionRemoveMember: 'Mitglied entfernen',
  projectsActionRemoveGroup: 'Gruppe entfernen',
  projectsCreateTitle: 'Projekt erstellen',
  projectsEditTitle: 'Projekt bearbeiten',
  projectsMembersTitle: (name: string) => `Mitglieder – ${name}`,
  projectsMembersLabel: 'Mitglieder',
  projectsMembersEmpty: 'Keine Mitglieder.',
  projectsGroupsLabel: 'Gruppen',
  projectsGroupsEmpty: 'Keine Gruppen zugeordnet.',
  projectsAddMembersLabel: 'Kandidaten (Benutzer)',
  projectsAddGroupsLabel: 'Kandidaten (Gruppen)',
  projectsTransferLabel: 'Besitz übertragen',
  projectsTransferSelectLabel: 'Neuer Eigentümer',
  projectsDeleteConfirmTitle: 'Projekt löschen?',
  projectsDeleteConfirmBody:
    'Das Projekt und alle Zuordnungen werden entfernt. Diese Aktion kann nicht rückgängig gemacht werden.',
  projectsTransferConfirmTitle: 'Besitz übertragen?',
  projectsTransferConfirmBody:
    'Das ausgewählte Mitglied wird neuer Eigentümer dieses Projekts. Diese Aktion kann nicht direkt rückgängig gemacht werden.',
  errorProjectNotFound: 'Projekt nicht gefunden.',
  errorProjectNameConflict: 'Es existiert bereits ein Projekt mit diesem Namen.',
  errorProjectTransferNotMember:
    'Der neue Eigentümer muss ein aktuelles Mitglied des Projekts sein.',
  errorProjectMemberNotVisible: 'Dieser Benutzer ist für dich nicht sichtbar.',
  errorProjectGroupNotVisible: 'Diese Gruppe ist für dich nicht sichtbar.',
  errorProjectForbidden: 'Diese Aktion ist nicht erlaubt.',
  projectsCoupleToggle: 'Mit einer Gruppe koppeln',
  projectsCoupleSelectLabel: 'Gruppe',
  projectsCoupleNewName: 'Name der neuen Gruppe',
  projectsCoupleModeSelect: 'Bestehende Gruppe wählen',
  projectsCoupleModeCreate: 'Neue Gruppe erstellen',
  projectsCoupledChip: (name: string) => `gekoppelt: ${name}`,
  projectsCoupledNote:
    'Dieses Projekt ist an eine Gruppe gekoppelt — Mitgliedschaft wird über die Gruppe verwaltet.',
  errorProjectCoupled:
    'Dieses Projekt ist an eine Gruppe gekoppelt; Mitgliedschaft wird über die Gruppe verwaltet.',
  errorProjectCoupleGroupInvalid: 'Diese Gruppe ist keine dir gehörende Benutzer-Gruppe.',
  errorProjectCoupleAmbiguous:
    'Wähle entweder eine bestehende Gruppe ODER erstelle eine neue, nicht beides.',
  projectsTokensTitle: (name: string) => `Tokens – ${name}`,
  projectsTokensLabel: 'Zugeordnete Tokens',
  projectsTokensEmpty: 'Keine Tokens zugeordnet.',
  projectsTokenOwner: 'Besitzer',
  projectsTokenDetach: 'Entkoppeln',
  projectsTokenDetachConfirmTitle: 'Token entkoppeln',
  projectsTokenDetachConfirmBody:
    'Dieses Token wird nicht mehr diesem Projekt zugerechnet. Das Token selbst bleibt bestehen.',
  projectsTokenDetached: 'Token entkoppelt.',
  projectsTokensColRequests: 'Anfragen',
  projectsTokensColPrompt: 'Prompt',
  projectsTokensColGenerated: 'Generiert',
  projectsTokensColTotal: 'Tokens',
  projectsTokensTotalLabel: 'Projekt gesamt',
  projectsTokensTotalNote:
    'Die Projekt-Gesamtsumme umfasst die gesamte je zugerechnete Nutzung — auch von Tokens, die inzwischen nicht mehr zugeordnet sind. Sie kann daher höher sein als die Summe der oben gezeigten Zeilen.',
  errorTokenNotFound: 'Token nicht gefunden.',
  systemAdminModeEnter: 'In System-Admin-Modus wechseln',
  systemAdminModeLeave: 'System-Admin-Modus verlassen',
  systemAdminModeActive: 'System-Admin-Modus aktiv',
  systemAdminModeDialogTitle: 'In System-Admin-Modus wechseln',
  systemAdminModeDialogBody: 'Bitte Passwort zur Bestätigung eingeben.',
  systemAdminModePasswordLabel: 'Passwort',
  settingsSystemAdminRequirePassword: 'Passwort für System-Admin-Modus verlangen',
  activityNewRequests: (n: number) =>
    n === 1 ? '1 neue Anfrage — aktualisieren' : `${n} neue Anfragen — aktualisieren`,
  activityRelativeTime: (secondsAgo: number) => {
    const s = Math.max(0, Math.floor(secondsAgo));
    if (s < 10) return 'gerade eben';
    if (s < 60) return `vor ${s} Sekunden`;
    const m = Math.floor(s / 60);
    if (m < 60) return m === 1 ? 'vor 1 Minute' : `vor ${m} Minuten`;
    const h = Math.floor(m / 60);
    if (h < 24) return h === 1 ? 'vor 1 Stunde' : `vor ${h} Stunden`;
    const d = Math.floor(h / 24);
    if (d < 30) return d === 1 ? 'vor 1 Tag' : `vor ${d} Tagen`;
    const mo = Math.floor(d / 30);
    if (mo < 12) return mo === 1 ? 'vor 1 Monat' : `vor ${mo} Monaten`;
    const y = Math.floor(d / 365);
    return y === 1 ? 'vor 1 Jahr' : `vor ${y} Jahren`;
  },
  // Storage package upload dialog (Task 13).
  storageUploadTitle: 'Paket hochladen',
  storageUploadKind: 'Art',
  storageUploadKindBinary: 'Binary',
  storageUploadKindModel: 'Modell',
  storageUploadKindBinaryDisabled:
    'Dieser Storage-Server hat kein Binary-Verzeichnis konfiguriert.',
  storageUploadKindModelDisabled: 'Dieser Storage-Server hat kein Modell-Verzeichnis konfiguriert.',
  storageUploadChooseArchive: 'Archiv wählen (.zip oder .tar.gz)',
  storageUploadChooseFiles: 'Dateien wählen (1 bis 64)',
  storageUploadName: 'Name',
  storageUploadVersion: 'Version',
  storageUploadCategory: 'Kategorie',
  storageUploadSha256: 'Erwartete SHA-256 (optional)',
  storageUploadErrArchive: 'Das Archiv muss auf .zip oder .tar.gz enden.',
  storageUploadErrName:
    'Der Name darf nur A-Z, a-z, 0-9, Punkt, Unterstrich und Bindestrich enthalten (höchstens 128 Zeichen, kein führender oder abschließender Punkt).',
  storageUploadErrVersion: 'Eine Binary braucht eine Version aus denselben Zeichen wie der Name.',
  storageUploadErrFileName: 'Dieser Dateiname ist als Pfad nicht erlaubt',
  storageUploadErrFileCount: 'Ein Modell besteht aus 1 bis 64 Dateien.',
  storageUploadErrDuplicate:
    'Dateinamen dürfen sich nicht nur in der Groß-/Kleinschreibung unterscheiden.',
  storageUploadErrSha256: 'SHA-256 sind 64 Hexadezimalziffern.',
  storageUploadErrEmptyFile: 'Leere Dateien (0 Bytes) können nicht hochgeladen werden.',
  storageUploadCancelledNote:
    'Der Upload wurde auf dem Storage-Server abgebrochen; bitte neu starten.',
  storageUploadStart: 'Hochladen',
  storageUploadCancel: 'Upload abbrechen',
  storageUploadClose: 'Schließen',
  storageUploadDone: 'Upload abgeschlossen. Der Storage-Server entpackt und prüft das Paket.',
  storageCategoryChat: 'Chat',
  storageCategoryEmbedding: 'Embedding',
  storageCategoryReranker: 'Reranker',
  storageCategoryImage: 'Bild',
  storageCategoryAsr: 'Spracherkennung (ASR)',
  storageCategoryTts: 'Sprachausgabe (TTS)',
  storageCategoryOther: 'Sonstiges',
  errorStorageUploadSessionFailed: 'Der Storage-Server hat den Upload abgebrochen',
  errorStorageUploadHashMismatch:
    'Die SHA-256 der hochgeladenen Datei stimmt nicht mit der erwarteten überein',
  errorStorageUploadSizeExceeded: 'Die Datei ist größer als angekündigt',
  errorStorageUploadNoSpace: 'Auf dem Storage-Server ist nicht genug Platz frei',
  errorStorageUploadInvalidRequest: 'Ungültige Upload-Anfrage',
  errorStorageUploadChunkTooLarge: 'Der Datenblock ist zu groß',
  errorStorageLengthRequired: 'Der Datenblock hat keine Längenangabe',
  errorStorageUploadOffsetMismatch:
    'Der Upload-Versatz stimmt nicht mit dem Storage-Server überein',
  errorStorageUploadPending: 'Der Storage-Server hat den Upload noch nicht übernommen',
  errorStorageChunkIncomplete: 'Der Datenblock kam nicht vollständig an',
  errorStorageAgentUnreachable: 'Der Storage-Server ist nicht erreichbar',
  errorStorageAgentBadResponse: 'Der Storage-Server hat unverständlich geantwortet',
  errorStorageUploadIoFailed: 'Der Storage-Server konnte die Daten nicht schreiben',
  errorStorageUploadUnauthorized: 'Der Storage-Server hat den Zugriff des Gateways abgelehnt',
  errorStorageUploadInvalid: 'Ungültige Upload-Angaben',
  errorStorageVersionNotAllowed: 'Ein Modell hat keine Version',
  errorStorageDirNotConfigured: 'Dafür ist auf dem Storage-Server kein Verzeichnis konfiguriert',
  errorStorageSpaceUnknown: 'Der freie Speicherplatz des Storage-Servers ist nicht bekannt',
  errorStorageSpaceInsufficient: 'Auf dem Storage-Server ist nicht genug Platz frei',
  errorStorageNoSecurePath:
    'Das Gateway hat keinen sicheren Weg zum Storage-Server (TLS, NetBird oder Loopback)',
  errorStoragePackageExists: 'Ein Paket mit diesem Namen existiert bereits',
  errorStoragePackageBusy: 'Das Paket wird gerade bearbeitet',
  errorStorageManageForbidden: 'Dir fehlt das Recht, diesen Storage-Server zu verwalten',
  errorStorageUploadNotFound: 'Der Upload existiert nicht mehr',
  errorStorageJobFinished: 'Der Upload ist bereits beendet',
  errorStorageSecretKeyRequired: 'Für diesen Speicher ist ein Verschlüsselungsschlüssel nötig',
  storageCatalogTitle: 'Pakete',
  storageCatalogRefresh: 'Aktualisieren',
  storageCatalogNotConfigured: 'Auf dem Agent nicht konfiguriert',
  storageMissingDeclared: 'Die Rolle „storage“ ist im Agent nicht deklariert.',
  storageMissingBinariesDir: 'Das Binary-Verzeichnis ist nicht gesetzt.',
  storageMissingModelsDir: 'Das Modell-Verzeichnis ist nicht gesetzt.',
  storageCatalogBinaries: 'Binaries',
  storageCatalogModels: 'Modelle',
  storageCatalogEmpty: 'Keine Pakete',
  storageColName: 'Name',
  storageColVersion: 'Version',
  storageColFormat: 'Format',
  storageColPlatform: 'Plattform',
  storagePlatformUnknown: 'Plattform unbekannt',
  storageScriptBadge: 'Skript',
  storageNetworkBadge: 'Netzwerk',
  storageNetworkHint:
    'Das Installationsskript braucht Netzwerkzugriff (eine Angabe des Pakets; nichts wird blockiert).',
  storageEntrypoints: 'Einstiegspunkte',
  storageColSize: 'Größe',
  storageColSource: 'Quelle',
  storageColState: 'Status',
  storageColActions: 'Aktionen',
  storageSourceUpload: 'Upload',
  storageSourceHF: 'Hugging Face',
  storagePackageStateIngesting: 'Wird verarbeitet',
  storagePackageStateReady: 'Bereit',
  storagePackageStateMissing: 'Fehlt',
  storagePackageStateFailed: 'Fehlgeschlagen',
  storagePackageStateDeleting: 'Wird gelöscht',
  storagePackageMissingHint: 'Dateien auf dem Storage-Server fehlen oder wurden verändert',
  storageShowHashes: 'SHA-256 anzeigen',
  storageHideHashes: 'SHA-256 ausblenden',
  storageUploadAction: 'Upload',
  storageImportHFAction: 'Von Hugging Face importieren',
  storageDeletePackage: 'Löschen',
  storageDeleteConfirmTitle: 'Paket löschen?',
  storageDeleteConfirmBody:
    'Das Paket wird vom Storage-Server entfernt. Das lässt sich nicht rückgängig machen.',
  storageDeleteCancel: 'Abbrechen',
  storageHFTokenYes: 'HF-Token konfiguriert: ja',
  storageHFTokenNo: 'HF-Token konfiguriert: nein',
  hfImportTitle: 'Von Hugging Face importieren',
  hfRepo: 'Repository (Besitzer/Name)',
  hfRevision: 'Revision (Branch, Tag oder Commit)',
  hfListFiles: 'Dateien auflisten',
  hfListing: 'Dateiliste wird geladen …',
  hfListingTimeout: 'Die Dateiliste kam nicht rechtzeitig an.',
  hfRetry: 'Erneut versuchen',
  hfBack: 'Zurück',
  hfNotImportable: 'Dateiname nicht als Paketpfad zulässig',
  hfTruncated:
    'Die Liste ist unvollständig: das Repository enthält mehr Dateien, als angezeigt werden.',
  hfFilesHeading: 'Dateien',
  hfName: 'Paketname',
  hfImportStart: 'Importieren',
  hfNoFileChosen: 'Wähle mindestens eine Datei.',
  hfImportDone: 'Der Import läuft. Den Fortschritt zeigt der Bereich „Jobs“.',
  hfClose: 'Schließen',
  storageJobsActive: 'Aktive Jobs',
  storageJobsHistory: 'Verlauf',
  storageJobsNoneActive: 'Keine aktiven Jobs',
  storageJobsNoHistory: 'Noch keine Jobs',
  storageJobsLoadMore: 'Mehr laden',
  storageJobsCancel: 'Abbrechen',
  storageJobColKind: 'Art',
  storageJobColPackage: 'Paket',
  storageJobColUser: 'Benutzer',
  storageJobColResult: 'Ergebnis',
  storageJobColError: 'Fehler',
  storageJobColStarted: 'Gestartet',
  storageJobColFinished: 'Beendet',
  storageJobEta: 'Restzeit',
  storageJobKindUpload: 'Upload',
  storageJobKindHFImport: 'Hugging-Face-Import',
  storageJobKindStorageDelete: 'Paket löschen',
  storageJobKindCopy: 'Kopieren',
  storageJobKindInstalledDelete: 'Installation löschen',
  storageJobStateQueued: 'Wartet',
  storageJobStateRunning: 'Läuft',
  storageJobStateDone: 'Erledigt',
  storageJobStateFailed: 'Fehlgeschlagen',
  storageJobStateCancelled: 'Abgebrochen',
  storageJobPhaseQueued: 'Wartet',
  storageJobPhaseTransferring: 'Überträgt',
  storageJobPhaseVerifying: 'Prüft',
  storageJobPhaseExtracting: 'Entpackt',
  storageJobPhaseInstalling: 'Installiert',
  storageJobPhaseScripting: 'Installationsskript läuft',
  storageJobShowScriptLog: 'Skript-Log anzeigen',
  storageJobHideScriptLog: 'Skript-Log ausblenden',
  storageActionCatalog: 'Pakete',
  storageActionJobs: 'Jobs',
  errorStorageHFListingExpired: 'Die Dateiliste ist abgelaufen; bitte neu anfordern',
  errorStorageHFListingNotReady: 'Die Dateiliste ist noch nicht fertig',
  errorStorageHFInvalidRepo: 'Ungültiger Repository-Name (erwartet: Besitzer/Name)',
  errorStorageHFListingLimit: 'Zu viele Dateilisten angefordert; bitte später erneut versuchen',
  errorStorageHFImportInvalid: 'Ungültige Import-Angaben',
  errorHFInvalidRepo: 'Ungültiger Repository-Name',
  errorHFInvalidRequest: 'Ungültige Anfrage an Hugging Face',
  errorHFNotFound: 'Repository oder Revision bei Hugging Face nicht gefunden',
  errorHFUnauthorized:
    'Zugriff verweigert: das Repository ist geschützt oder der HF-Token fehlt oder ist ungültig',
  errorHFRateLimited: 'Hugging Face begrenzt die Anfragen; bitte später erneut versuchen',
  errorHFUnavailable: 'Hugging Face ist nicht erreichbar',
  errorHFBadResponse: 'Hugging Face hat unverständlich geantwortet',
  errorHFHashMismatch: 'Die SHA-256 einer Datei stimmt nicht mit Hugging Face überein',
  errorHFSizeMismatch: 'Die Größe einer Datei stimmt nicht mit Hugging Face überein',
  errorHFIoFailed: 'Der Storage-Server konnte die Datei nicht schreiben',
  errorHFNoSpace: 'Auf dem Storage-Server ist nicht genug Platz frei',
  errorHFResultMismatch: 'Der Storage-Server meldete andere Dateien als angefordert',
  errorJobAgentSilent: 'Der Storage-Server hat sich nicht mehr gemeldet',
  errorJobFailed: 'Der Job ist fehlgeschlagen',
  errorJobSnapshotInvalid: 'Der Job enthält keine gültigen Paketangaben',
  errorJobCancelled: 'Der Job wurde abgebrochen',
  errorJobCancelledInstalled:
    'Der Job wurde abgebrochen, die Dateien waren aber schon installiert; das Paket kann gelöscht werden',
  errorUploadExpired: 'Der Upload ist abgelaufen',
  errorUploadResultMismatch: 'Der Storage-Server meldete andere Dateien als hochgeladen',
  errorUploadInvalidSession: 'Die Upload-Sitzung ist ungültig',
  errorUploadSessionUnknown: 'Der Storage-Server kennt diese Upload-Sitzung nicht (mehr)',
  errorPackageFilesMissing: 'Dateien des Pakets fehlen auf dem Storage-Server',
  errorCopyTargetNotConfigured: 'Auf dem KI-Server ist kein Installationsverzeichnis konfiguriert',
  errorCopyKindNotConfigured:
    'Für diese Paketart ist auf dem KI-Server kein Installationsverzeichnis konfiguriert',
  errorCopyNoNetworkPath:
    'Es gibt keinen sicheren Netzwerkpfad zwischen Storage-Server und KI-Server (NetBird oder TLS)',
  errorCopySpaceUnknown: 'Der freie Platz auf dem KI-Server ist nicht bekannt',
  errorCopySpaceInsufficient: 'Auf dem KI-Server ist nicht genug Platz frei',
  errorCopyAlreadyRunning: 'Dieses Paket wird bereits auf den KI-Server kopiert',
  errorStorageCopyFailed: 'Der Kopierjob konnte nicht angelegt werden',
  errorStoragePackageNotReady: 'Das Paket ist nicht bereit zum Kopieren',
  errorStorageCopyInvalid: 'Die Kopieranfrage ist ungültig',
  errorCopyPackageDeleted: 'Das Paket wurde gelöscht',
  errorCopyGrantExpired: 'Die Freigabe für den Download ist abgelaufen',
  errorCopySecretUnavailable: 'Das Geheimnis des Kopierjobs ist nicht lesbar',
  errorCopyResultInvalid: 'Der KI-Server meldete ein ungültiges Ergebnis',
  errorJobServerDeleted: 'Der Server wurde gelöscht',
  errorCopyHashMismatch: 'Eine Datei stimmt nicht mit der erwarteten SHA-256-Prüfsumme überein',
  errorCopySizeMismatch: 'Eine Datei hat nicht die erwartete Größe',
  errorCopySourceChanged: 'Das Paket hat sich auf dem Storage-Server geändert',
  errorCopySourceUnreachable: 'Der Storage-Server ist vom KI-Server aus nicht erreichbar',
  errorCopyRefused: 'Der Storage-Server hat die Übertragung abgelehnt',
  errorCopyPlaintextRefused: 'Der KI-Server überträgt nicht unverschlüsselt über dieses Netz',
  errorCopyTlsVerifyFailed: 'Das TLS-Zertifikat des Storage-Servers konnte nicht geprüft werden',
  errorCopySecretMissing: 'Dem KI-Server fehlt das Geheimnis für den Download',
  errorInstallTargetExists: 'Das Paket ist auf dem KI-Server bereits installiert',
  errorInstallNoSpace: 'Auf dem KI-Server ist nicht genug Platz frei',
  errorInstallSpaceUnknown: 'Der freie Platz auf dem KI-Server konnte nicht ermittelt werden',
  errorInstallRecordFailed: 'Die Installation konnte auf dem KI-Server nicht festgehalten werden',
  errorArchiveListingMismatch: 'Das Archiv enthält andere Dateien als angegeben',
  errorArchiveCorrupt: 'Das Archiv ist beschädigt',
  errorArchiveDuplicate: 'Das Archiv enthält einen Pfad doppelt',
  errorArchiveFormat: 'Das Archivformat wird nicht unterstützt',
  errorArchiveSpecialFile: 'Das Archiv enthält eine Sonderdatei',
  errorArchiveSymlink: 'Das Archiv enthält einen symbolischen Link',
  errorArchiveTooLarge: 'Das entpackte Archiv wäre zu groß',
  errorArchiveTooManyEntries: 'Das Archiv enthält zu viele Einträge',
  errorArchiveUnsafePath: 'Das Archiv enthält einen unsicheren Pfad',
  errorArchiveZip: 'Das ZIP-Archiv konnte nicht gelesen werden',
  errorCopyBadResponse: 'Der Storage-Server gab eine unerwartete Antwort',
  errorCopyFileUnknown: 'Der Storage-Server kennt die angeforderte Datei nicht',
  errorCopyGrantUnknown: 'Der Storage-Server kennt die Freigabe nicht',
  errorCopyInvalidJob: 'Der Kopierjob ist ungültig',
  errorCopyIoFailed: 'Beim Kopieren trat ein Schreib- oder Lesefehler auf',
  errorCopyRangeInvalid: 'Der angeforderte Dateibereich ist ungültig',
  errorCopySourceRefused: 'Der Storage-Server nimmt Anfragen von diesem KI-Server nicht an',
  errorCopyUnauthorized: 'Der Storage-Server hat das Geheimnis des Kopierjobs abgelehnt',
  errorCopyHelperUnavailable: 'Der WSL-Install-Helper dieser Distribution ist nicht verfügbar',
  errorCopyPlatformMismatch: 'Das Paket ist für eine andere Plattform gebaut',
  errorCopyScriptsNotAllowed:
    'Installationsskripte sind auf diesem Ziel nicht erlaubt (Agent-Einstellung „install_allow_scripts“)',
  errorCopyScriptsUnsupported:
    'Der Agent dieses KI-Servers ist zu alt für Pakete mit Installationsskript',
  errorInstallEntrypointMissing:
    'Ein Einstiegspunkt ist keine ausführbare Datei des installierten Pakets',
  errorInstallPackageChanged:
    'Das installierte Paket enthält Einträge, die es nicht installiert hat; sie wurden behalten',
  errorInstallPlatformMismatch: 'Das Paket ist für eine andere Plattform gebaut',
  errorInstallScriptFailed: 'Das Installationsskript ist fehlgeschlagen',
  errorInstallScriptInterrupted:
    'Das Installationsskript wurde durch einen Neustart des Agents unterbrochen',
  errorInstallScriptRootRefused:
    'Installationsskripte laufen nie, solange der Agent als root läuft',
  errorInstallScriptTimeout: 'Das Installationsskript hat sein Zeitlimit überschritten',
  errorInstallScriptsNotAllowed: 'Installationsskripte sind auf diesem KI-Server nicht erlaubt',
  errorInstallSnapshotTooLarge: 'Das installierte Paket hat zu viele Einträge',
  errorInstallWslHelperUnavailable: 'Der WSL-Install-Helper ist nicht verfügbar',
  errorInstallWslTargetUnknown:
    'Das WSL-Installationsziel ist auf diesem KI-Server nicht konfiguriert',
  errorHelperBadArgs: 'Die Argumente des WSL-Install-Helpers sind ungültig',
  errorHelperBadPath: 'Ein Pfad für den WSL-Install-Helper ist ungültig',
  errorHelperCancelled: 'Der Befehl des WSL-Install-Helpers wurde abgebrochen',
  errorHelperProtocol: 'Die Eingabe des WSL-Install-Helpers ist fehlerhaft',
  errorHelperRootMissing: 'Das WSL-Installationsverzeichnis ist kein Verzeichnis',
  errorHelperRootRefused: 'Der WSL-Install-Helper läuft nie als root',
  errorArchiveDescriptorInvalid: 'Die Datei op-package.json des Archivs ist ungültig',
  storageCopyAction: 'Auf KI-Server kopieren',
  errorCopyAlreadyPresent: 'Das Paket ist auf dem KI-Server bereits vorhanden',
  errorCopyCollision:
    'Auf dem KI-Server liegt unter demselben Namen und derselben Version ein anderes Paket',
  errorInstallPackageInUse:
    'Das Paket wird von einer Laufzeit-Instanz verwendet und bleibt erhalten',
  errorInstallLedgerUnavailable:
    'Das Installationsverzeichnis des KI-Servers ist nicht lesbar; es wurde nichts gelöscht',
  errorStorageInstalledPackagesUnsupported:
    'Der Agent dieses KI-Servers meldet keine installierten Pakete',
  errorStorageInstalledPackageNotFound: 'Das installierte Paket existiert nicht mehr',
  errorStoragePackageNotFound: 'Das Paket existiert nicht mehr',
  errorStorageUploadFailed: 'Der Upload konnte nicht verarbeitet werden',
  errorStorageCatalogFailed: 'Der Paketkatalog konnte nicht geladen werden',
  errorStorageHFFailed: 'Die Hugging-Face-Anfrage konnte nicht verarbeitet werden',
  errorStorageInstalledFailed: 'Die installierten Pakete konnten nicht geladen werden',
  errorStorageJobFailed: 'Die Jobs konnten nicht geladen werden',
  errorStorageInvalidLimit: 'Das Limit muss eine nicht-negative ganze Zahl sein',
  errorStorageDeleteFailed: 'Der Storage-Server konnte das Paket nicht löschen',
  errorStoragePackagePathExists:
    'Am Zielpfad des Pakets auf dem Storage-Server liegt bereits etwas',
  serverActionCopyJobs: 'Kopien und Installationen',
  installedPackagesTitle: 'Installierte Pakete',
  installedPackagesNone: 'Keine installierten Pakete.',
  installedPackagesUnsupported:
    'Der Agent dieses KI-Servers ist zu alt und meldet keine installierten Pakete. Bitte den Agent aktualisieren.',
  installedPackagesOptInBanner:
    'Installierte Binaries laufen erst, wenn die Agent-Einstellung „runtime_allow_installed_binaries“ aktiviert ist.',
  installedPackagesColKind: 'Art',
  installedPackagesColCategory: 'Kategorie',
  installedPackagesColName: 'Name',
  installedPackagesColVersion: 'Version',
  installedPackagesColSize: 'Größe',
  installedPackagesColInstalled: 'Installiert am',
  installedPackagesColPath: 'Pfad',
  installedPackagesColTarget: 'Ziel',
  installedPackagesTargetNative: 'Nativ',
  installedPackagesStateChanged: 'Zustand geändert',
  installedPackagesStateDiffers: 'Der Zustand auf dem Datenträger weicht von der Installation ab.',
  installedPackagesVerificationOk: (since: string) => `Prüfung ok seit ${since}`,
  installedPackagesVerificationFailed: (cls: string, since: string) =>
    `Prüfung fehlgeschlagen (${cls}) seit ${since}`,
  installedPackagesVerifyClassFileMissing: 'Datei fehlt',
  installedPackagesVerifyClassFileChanged: 'Datei geändert',
  installedPackagesVerifyClassUnexpectedFile: 'unerwartete Datei',
  installedPackagesVerifyClassLinkChanged: 'Link geändert',
  installedPackagesVerifyClassVerificationError: 'Prüffehler',
  installedPackagesWitnessHint:
    'Nur zur Anzeige: Ein Start wird dadurch weder erlaubt noch blockiert.',
  installedPackagesColStatus: 'Status',
  installedPackagesKindBinary: 'Binary',
  installedPackagesKindModel: 'Modell',
  installedPackagesCopyPath: 'Pfad kopieren',
  installedPackagesCopied: 'Pfad kopiert',
  installedPackagesCopyFailed: 'Der Pfad konnte nicht kopiert werden',
  installedPackagesDelete: 'Löschen',
  installedPackagesDeleteConfirmTitle: 'Installation löschen?',
  installedPackagesDeleteConfirmBody: (name: string) =>
    `${name} wird vom KI-Server entfernt. Es werden nur Dateien gelöscht, die der Agent selbst installiert hat; fremde Dateien bleiben erhalten.`,
  installedPackagesDeleteCancel: 'Abbrechen',
  installedPackagesDeleting: 'Wird gelöscht',
  installedPackagesDeleted: 'Gelöscht, wird aus der Liste entfernt',
  installedPackagesDeleteFailed: 'Löschen fehlgeschlagen',
  installedPackagesRefresh: 'Aktualisieren',
  installedPackagesDisk: (free: string, total: string) => `Speicher: ${free} frei von ${total}`,
  copyDialogTitle: 'Auf KI-Server kopieren',
  copyDialogIntro:
    'Wähle die Ziele (einen KI-Server nativ oder eine seiner WSL-Distributionen), auf die das Paket kopiert werden soll.',
  copyDialogLoading: 'Ziele werden geladen …',
  copyDialogNoTargets: 'Du verwaltest keinen KI-Server, auf den kopiert werden kann.',
  copyDialogFits: 'Passt',
  copyDialogDoesNotFit: 'Passt nicht',
  copyDialogFree: 'Frei',
  copyDialogRequired: 'Benötigt',
  copyDialogStart: 'Kopieren',
  copyDialogCancel: 'Abbrechen',
  copyDialogClose: 'Schließen',
  copyDialogResults: 'Ergebnis je Ziel',
  copyDialogPlatformWarning:
    'Plattform nicht geprüft: Das Paket oder der KI-Server nennt keine passende Plattform',
  copyDialogDistroStopped: 'Distribution gestoppt – die Kopie startet sie',
  copyDialogQueued: 'Kopierjob angelegt',
  copyDialogProgressHint: 'Den Fortschritt zeigt „Kopier-Jobs“ in der Liste der KI-Server.',
  errorMirrorNotFound: 'Das Mirror-Objekt wurde nicht gefunden',
  errorMirrorNameTaken: 'Ein Mirror-Objekt mit diesem Namen existiert bereits',
  errorMirrorNameInvalid:
    'Der Name ist ungültig oder reserviert (Kleinbuchstaben, Ziffern und Bindestriche, höchstens 32 Zeichen; v1, r und files sind reserviert)',
  errorMirrorTypeUnknown: 'Kein Server-Agent meldet diesen Quelltyp',
  errorMirrorConfigInvalid: 'Die Mirror-Konfiguration ist ungültig',
  errorMirrorProfileConflict: 'Ein Profil enthält höchstens eine Quelle je Variantengruppe',
  errorMirrorCacheListUnsupported:
    'Der Agent dieses Servers kann den Cache nicht auflisten und keine einzelnen Einträge löschen; Agent aktualisieren.',
  errorMirrorCacheListLimit: 'Es laufen bereits zu viele Auflistungen. Gleich erneut versuchen.',
  errorMirrorCacheListExpired: 'Die Auflistung ist abgelaufen. Erneut anzeigen.',
  errorMirrorProfilePrimary: 'Genau eine Quelle des Profils muss die primäre Quelle sein',
  errorMirrorProfileTargetInvalid: 'Das Ziel des Profils ist ungültig',
  errorMirrorSourceInUse:
    'Die Quelle wird noch von einem Profil oder einem Storage-Server verwendet',
  errorMirrorProfileInUse: 'Das Profil ist noch einem Server zugewiesen',
  errorMirrorPrefillRunning: 'Für dieses Profil läuft bereits ein Prefill',
  errorMirrorNoResolver: 'Kein Storage-Server kann den Prefill dieses Profils auflösen',
  errorMirrorSecretKeyRequired:
    'Für Mirror-Leseschlüssel in einem dateibasierten Speicher ist ein Verschlüsselungsschlüssel nötig',
  errorMirrorNotAiServer: 'Der Server hat nicht die KI-Rolle',
  errorMirrorNotStorageServer: 'Der Server hat nicht die Storage-Rolle',
  errorMirrorRequestFailed: 'Die Mirror-Anfrage ist fehlgeschlagen',
  errorMirrorPrefillTooLarge:
    'Der Prefill hat zu viele Dateien gespeichert (höchstens 20 000 Pfade und 512 KiB Artefaktliste)',
  errorMirrorPrefillStalled: 'Der Prefill kam sechs Stunden lang nicht voran',
  errorMirrorPrefillSuperseded: 'Ein neuerer Prefill hat diesen abgelöst',
  errorMirrorPrefillFailed: 'Der Prefill ist fehlgeschlagen',
  errorMirrorResolverLost: 'Der auflösende Storage-Server ist weggefallen',
  errorMirrorDeleteStalled: 'Das Löschen des Caches kam sechs Stunden lang nicht voran',
  errorMirrorSourceUnknown: 'Der Server bedient diese Quelle nicht',
  errorMirrorUpstreamFailed:
    'Die Upstream-Quelle war nicht erreichbar oder antwortete mit einem Fehler',
  errorMirrorNoNetworkPath: 'Kein Netzwerkpfad zu einem Storage-Server, der diese Quelle bedient',
  errorMirrorBadRequest: 'Die Anfrage an den Mirror ist ungültig',
  errorMirrorMethodNotAllowed: 'Der Mirror erlaubt nur GET und HEAD',
  errorMirrorHostNotAllowed: 'Eine Weiterleitung oder ein Datei-Host ist nicht erlaubt',
  errorMirrorIntegrityFailed: 'Die Prüfsumme einer Datei stimmt nicht',
  errorMirrorIntegrityUnknown: 'Für die Datei ist keine Prüfsumme veröffentlicht',
  errorMirrorIoFailed: 'Lesen oder Schreiben im Mirror-Speicher ist fehlgeschlagen',
  errorMirrorPrefillNoWheel: 'Für das Paket gibt es kein passendes Wheel (nur ein Quellpaket)',
  errorMirrorPrefillResolveFailed: 'Die Abhängigkeiten konnten nicht aufgelöst werden',
  errorMirrorPrefillToolMissing:
    'Das Werkzeug für den Prefill (uv) ist auf dem Storage-Server nicht eingerichtet',
  errorMirrorPrefillTypeUnsupported: 'Der Storage-Server kann diesen Eintragstyp nicht vorab laden',
  errorMirrorSourceForbidden: 'Der Schlüssel öffnet diese Quelle nicht',
  errorMirrorSpaceExhausted: 'Der Mirror-Speicher ist voll (Aufbewahrung: behalten)',
  errorMirrorUnauthorized: 'Fehlender oder ungültiger Mirror-Leseschlüssel',
  mirrorNav: 'Mirror',
  mirrorIntro:
    'Paketquellen, die Storage-Server für KI-Server zwischenspeichern, und die Profile, die KI-Servern zugewiesen werden.',
  mirrorLoading: 'Wird geladen …',
  mirrorSave: 'Speichern',
  mirrorEdit: 'Bearbeiten',
  mirrorDelete: 'Löschen',
  mirrorYes: 'Ja',
  mirrorNo: 'Nein',
  mirrorOn: 'An',
  mirrorOff: 'Aus',
  mirrorNoLimit: 'ohne Limit',
  mirrorNoTypes: 'Noch meldet kein Storage-Agent einen Quelltyp (Funktion mirror_serve).',
  mirrorColName: 'Name',
  mirrorColType: 'Typ',
  mirrorColUpstream: 'Upstream',
  mirrorColServedBy: 'Bedient von',
  mirrorColSync: 'Sync (Phase 5, inaktiv)',
  mirrorColSources: 'Quellen',
  mirrorColTarget: 'Ziel',
  mirrorColPrefill: 'Prefill-Liste',
  mirrorColAssigned: 'Zugewiesen an',
  mirrorColState: 'Status',
  mirrorColDetail: 'Details',
  mirrorColPriority: 'Priorität',
  mirrorColCredentialEnv: 'Umgebungsvariable mit Zugangsdaten',
  mirrorColEntries: 'Einträge',
  mirrorColBytes: 'Belegt',
  mirrorColPrefillBytes: 'Davon Prefill',
  mirrorFieldNone: '(keine Angabe)',
  mirrorFieldHostListHelp: 'Hostnamen, durch Kommas getrennt',
  mirrorFieldUrlHelp: 'Absolute https-URL',
  mirrorFieldPatternHelp: (a: string) => `Muster: ${a}`,
  mirrorNameHelp: 'Kleinbuchstaben, Ziffern und Bindestriche, höchstens 32 Zeichen',
  mirrorSourcesTitle: 'Quellen',
  mirrorSourcesIntro: 'Upstream-Paketquellen und die Storage-Server, die sie bedienen.',
  mirrorSourcesEmpty: 'Noch keine Quellen.',
  mirrorSourceAdd: 'Quelle anlegen',
  mirrorSourceAddFromPreset: 'Aus Vorlage anlegen',
  mirrorSourceAddTitle: 'Quelle anlegen',
  mirrorSourceEditTitle: 'Quelle bearbeiten',
  mirrorSourceRedirectHosts: 'Erlaubte Weiterleitungs-Hosts',
  mirrorSourceVariantGroup: 'Variantengruppe',
  mirrorSourceVariantGroupHelp:
    'Ein Profil enthält höchstens eine Quelle je Gruppe (z. B. pytorch)',
  mirrorSourceDeleteTitle: 'Quelle löschen',
  mirrorSourceDeleteBody: (a: string) => `Quelle „${a}“ löschen?`,
  mirrorProfilesTitle: 'Profile',
  mirrorProfilesIntro:
    'Geordnete Quellen, Zielplattform und Prefill-Liste, die einem KI-Server zugewiesen werden.',
  mirrorProfilesEmpty: 'Noch keine Profile.',
  mirrorProfileAdd: 'Profil anlegen',
  mirrorProfileAddTitle: 'Profil anlegen',
  mirrorProfileEditTitle: 'Profil bearbeiten',
  mirrorProfileAddSource: 'Quelle hinzufügen',
  mirrorProfileDeleteTitle: 'Profil löschen',
  mirrorProfileDeleteBody: (a: string) => `Profil „${a}“ löschen?`,
  mirrorPrimary: 'Primäre Quelle',
  mirrorPrimaryFor: (a: string) => `${a} als primäre Quelle verwenden`,
  mirrorMoveUp: (a: string) => `${a} nach oben`,
  mirrorMoveDown: (a: string) => `${a} nach unten`,
  mirrorRemove: (a: string) => `${a} entfernen`,
  mirrorPrefillSpec: 'Angabe',
  mirrorPrefillRepo: 'Repository',
  mirrorPrefillRepoType: 'Repository-Typ',
  mirrorPrefillRevision: 'Revision',
  mirrorPrefillInclude: 'Einschließen (Muster, kommagetrennt)',
  mirrorPrefillExclude: 'Ausschließen (Muster, kommagetrennt)',
  mirrorPrefillUrl: 'URL',
  mirrorPrefillSha256: 'SHA-256 (optional)',
  mirrorPrefillIncludeHint: '1 bis 32 Muster, durch Kommas getrennt',
  mirrorPrefillSha256Invalid: 'Genau 64 Hex-Zeichen erwartet',
  mirrorPrefillAptPackage: 'Paket',
  mirrorPrefillAptPackageHelp:
    'Paketname, optional mit =Version (z. B. curl oder libc6=2.39-0ubuntu8)',
  mirrorPrefillAptPackageInvalid:
    'Kein gültiger Paketname (Kleinbuchstaben, Ziffern, + . -; optional =Version)',
  mirrorPrefillOciImage: 'Image',
  mirrorPrefillOciImageHelp: 'Image-Referenz [Registry/]Name[:Tag|@sha256:Digest]',
  mirrorPrefillOciImageInvalid: 'Keine gültige Image-Referenz',
  mirrorPrefillOciPlatform: (a: string) => `Plattform: ${a}`,
  mirrorProfilePortOffset: (a: number) => `Port +${a} (relativ zum OCI-Basisport)`,
  mirrorPrefillUrlHttps: 'Die URL muss mit https:// beginnen',
  mirrorRepoTypeModel: 'Modell',
  mirrorRepoTypeDataset: 'Datensatz',
  mirrorUnverifiedTypeNote:
    'Dieser Quelltyp kann Dateien ohne veröffentlichten Hash speichern. Der Spiegel kann sie gegen keinen Hash prüfen; ein SHA-256 im Prefill-Eintrag legt eine Datei fest.',
  mirrorPrefillAddEntry: 'Eintrag hinzufügen',
  mirrorPrefillRemoveEntry: (a: number) => `Eintrag ${a} entfernen`,
  mirrorPrefillPanelTitle: (a: string) => `Prefill: ${a}`,
  mirrorPrefillRun: 'Prefill starten',
  mirrorPrefillNoEntries: 'Die Prefill-Liste des Profils ist leer.',
  mirrorPrefillNoRuns: 'Noch kein Prefill.',
  mirrorPrefillTriggerManual: 'manuell gestartet',
  mirrorPrefillTriggerListChanged: 'nach Änderung der Liste',
  mirrorPrefillTriggerTargetChanged: 'nach Änderung des Ziels',
  mirrorPrefillTriggerSourcesChanged: 'nach Änderung der Quellen',
  mirrorPrefillResolver: (a: string) => `aufgelöst von ${a}`,
  mirrorServerHidden: 'Server nicht sichtbar',
  mirrorPrefillFailedEntries: (a: number) =>
    a === 1 ? '1 Eintrag fehlgeschlagen' : `${a} Einträge fehlgeschlagen`,
  mirrorPrefillEntries: 'Prefill-Einträge',
  mirrorPrefillEntry: 'Eintrag',
  mirrorPrefillFills: 'Verteilung auf weitere Server',
  mirrorPrefillFillServer: 'Server',
  mirrorPrefillFillSource: 'Quelle',
  mirrorPrefillFillProgress: 'Fortschritt',
  mirrorPrefillFillCounts: (a: number, b: number, c: number) =>
    `${a} von ${b} Dateien, ${c} fehlgeschlagen`,
  mirrorStateOk: 'OK',
  mirrorStateDegraded: 'Eingeschränkt',
  mirrorStateDown: 'Nicht erreichbar',
  mirrorStateCurrent: 'Aktuell',
  mirrorStateOutdated: 'Veraltet',
  mirrorStateAbsent: 'Nicht eingerichtet',
  mirrorStateUnknown: 'Unbekannt',
  mirrorListLoadFailed: (reason: string) => `Liste konnte nicht geladen werden: ${reason}`,
  mirrorStateUserOwned: 'Eigene Benutzerkonfiguration vorhanden',
  mirrorStateHelperOutdated: 'Install-Helfer veraltet',
  mirrorStatePending: 'Ausstehend',
  mirrorStateWritten: 'Geschrieben',
  mirrorStateUnchanged: 'Unverändert',
  mirrorStateRemoved: 'Entfernt',
  mirrorStateQueued: 'Wartet',
  mirrorStateResolving: 'Wird aufgelöst',
  mirrorStateFilling: 'Wird verteilt',
  mirrorStateRunning: 'Läuft',
  mirrorStateDone: 'Fertig',
  mirrorStateFailed: 'Fehlgeschlagen',
  mirrorServerAction: 'Mirror',
  mirrorStorageTitle: (a: string) => `Mirror auf ${a}`,
  mirrorStorageEdit: 'Einstellungen bearbeiten',
  mirrorStorageNotDeclared:
    'Der Agent dieses Servers meldet die Funktion mirror_serve nicht (mirror_dir in der Agent-Konfiguration setzen).',
  mirrorStorageNotListening:
    'Der Storage-Listener dieses Servers lauscht nicht; KI-Server erreichen den Mirror nicht.',
  mirrorStorageInternet: 'Internet',
  mirrorStoragePortalOn: '(im Portal an)',
  mirrorStorageLocalSwitchOff: 'Lokaler Schalter aus',
  mirrorStorageRetention: 'Aufbewahrung',
  mirrorRetentionKeep: 'Behalten (bei vollem Speicher keine neuen Downloads)',
  mirrorRetentionLru: 'LRU (am längsten Ungenutztes zuerst entfernen)',
  mirrorStorageLimitGiB: 'Limit in GiB (0 = ohne)',
  mirrorStorageLocalLimit: (a: string) => `lokales Limit ${a}`,
  mirrorStorageUsedOf: (used: string, cap: string) => `Belegt: ${used} von ${cap}`,
  mirrorStorageUsed: (used: string) => `Belegt: ${used} (ohne Limit)`,
  mirrorStorageFull:
    'Der Mirror-Speicher ist voll (Aufbewahrung „behalten“): neue Dateien schlagen mit mirror.space_exhausted fehl. Cache-Einträge löschen oder das Limit erhöhen.',
  mirrorStorageServedSources: 'Bediente Quellen',
  mirrorStorageAddSource: 'Quelle bedienen',
  mirrorStorageNoSources: 'Dieser Server bedient keine Quelle.',
  mirrorStorageNotServed: 'nicht mehr bedient',
  mirrorCacheDelete: (a: string) => `Cache von ${a} löschen`,
  mirrorCacheDeleteBody:
    'Die gespeicherten Einträge werden auf diesem Server gelöscht; sie werden bei Bedarf erneut geladen, solange Internet an ist.',
  mirrorCacheDeletePrefix: 'Präfix (optional)',
  mirrorCacheDeletePrefixHelp:
    'Leer: die ganze Quelle. Schlüssel beginnen mit files/<projekt>/ oder simple/<projekt>/, z. B. files/vllm/',
  mirrorCacheDeleteStatus: (a: string, b: string, c: string) => {
    const below = b ? ` unter ${b}` : '';
    return `Löschen in ${a}${below}: ${c}`;
  },
  mirrorCacheDeleteEntryStatus: (key: string, source: string, state: string) =>
    `Löschen von ${key} in ${source}: ${state}`,
  mirrorCacheTitle: 'Cache durchsuchen',
  mirrorCachePrefix: 'Präfix-Filter',
  mirrorCacheShow: 'Anzeigen',
  mirrorCacheSource: 'Quelle',
  mirrorCacheColPath: 'Pfad',
  mirrorCacheColSize: 'Größe',
  mirrorCacheColOrigin: 'Herkunft',
  mirrorCacheColFetched: 'Erster Abruf',
  mirrorCacheColAccess: 'Letzter Zugriff',
  mirrorCacheUnverified: 'ungeprüft',
  mirrorCacheNext: 'Nächste Seite',
  mirrorCacheBack: 'Zurück',
  mirrorCacheMatched: (a: number) => `${a} Treffer`,
  mirrorCacheEmpty: 'Keine Einträge.',
  mirrorCacheDeleteRow: (a: string) => `Eintrag ${a} löschen`,
  mirrorCacheDeleteFilter: 'Alle Treffer des Filters löschen',
  mirrorCacheDeleteConfirm: (a: string) =>
    a
      ? `Jeder Eintrag, dessen Schlüssel mit „${a}“ beginnt, wird gelöscht.`
      : 'Jeder Eintrag dieser Quelle wird gelöscht.',
  mirrorCacheDeleteConfirmRow: (a: string) => `Der Eintrag „${a}“ wird gelöscht.`,
  mirrorCacheTimeout:
    'Der Agent hat nicht rechtzeitig geantwortet. In einigen Minuten erneut versuchen.',
  mirrorOriginOnDemand: 'Bei Bedarf',
  mirrorOriginPrefill: 'Prefill',
  mirrorOriginSync: 'Sync',
  mirrorServerTitle: (a: string) => `Mirror für ${a}`,
  mirrorServerNotDeclared:
    'Der Agent dieses Servers meldet die Funktion mirror_client nicht (mirror_client in der Agent-Konfiguration einschalten).',
  mirrorServerProfile: 'Profil',
  mirrorServerNoProfile: 'Kein Profil',
  mirrorServerContainerAccess: 'Zugriff aus Containern',
  mirrorServerContainerHelp:
    'Mit Container-Zugriff lauscht der Forwarder auch auf der Docker-Bridge; jeder Container an dieser Bridge erreicht ihn.',
  mirrorServerSaved: 'Mirror-Zuweisung gespeichert',
  mirrorServerKeyHeld: 'Leseschlüssel beim Agent',
  mirrorServerKeyIssued: (a: string) => `ausgestellt ${a}`,
  mirrorServerRotateKey: 'Schlüssel rotieren',
  mirrorServerRotateKeyBody:
    'Der Server erhält einen neuen Leseschlüssel; der alte gilt nicht mehr, sobald die Storage-Server ihr Dokument erhalten.',
  mirrorServerKeyRotated: 'Leseschlüssel rotiert',
  mirrorServerForwarder: (a: number) => `Forwarder auf Port ${a}:`,
  mirrorServerListening: 'lauscht',
  mirrorServerNotListening: 'lauscht nicht',
  mirrorServerSources: 'Quellen des Forwarders',
  mirrorServerActiveServer: 'Aktiver Storage-Server',
  mirrorServerConfig: 'Client-Konfiguration',
  mirrorServerFiles: 'Dateien',
  mirrorServerSetup: 'System-Einrichtung',
  mirrorServerSetupOptions: 'Erfasste Einrichtung',
  mirrorServerSetupOutdated:
    'Nicht wie vom Profil verlangt eingerichtet: den Einrichtungsbefehl erneut ausführen',
  mirrorServerSetupRecorded: (a: number, b: string) => {
    const rest = b ? `, ${b}` : '';
    return `Port ${a}${rest}`;
  },
  mirrorServerSetupSystemTools: 'Systemwerkzeuge',
  mirrorServerSetupContainers: 'Container',
  mirrorServerSetupCommands: 'Einrichtungsbefehl',
  mirrorServerSetupCommandsHelp:
    'Einmal je Ziel als root ausführen; erneut, wenn die Einrichtung als veraltet markiert ist.',
  mirrorServerNoSetupCommands:
    'Kein Einrichtungsbefehl: Das Einrichtungsprogramm des Agents unterstützt nichts, was das Profil braucht (pypi, Hugging Face, apt oder einen nutzbaren OCI-Port), oder der Agent meldet kein Einrichtungsprogramm.',
  mirrorCopyCommand: (a: string) => `Befehl für ${a} kopieren`,
  mirrorSetupExclusive: 'Nur über den Mirror (apt-Quellen exklusiv)',
  mirrorSetupExclusiveHelp:
    'Deaktiviert ursprüngliche apt-Einträge, deren Adressen der Mirror vollständig abdeckt (mit --remove wiederherstellbar). Andere Einträge bleiben aktiv, mit Warnung.',
  mirrorSetupIgnoreValidUntil: 'Valid-Until ignorieren',
  mirrorSetupIgnoreValidUntilWarning:
    'Signierte Paketlisten werden auch nach Ablauf ihrer Gültigkeit akzeptiert, solange der Mirror offline ist. Das schwächt den Schutz von apt vor veralteten Listen.',
  mirrorSetupDockerRestart:
    'Meldet mirror-setup, dass sich daemon.json geändert hat, Docker neu starten; das stoppt laufende Container.',
  mirrorServerPort: 'Port',
  errorMirrorPortUnavailable: 'Port nicht verfügbar',
  mirrorOciRoutesTitle: 'OCI-Images über den Mirror ziehen',
  mirrorOciRouteRewrite: (a: string, b: number) => `${a}/<image> ziehen als 127.0.0.1:${b}/<image>`,
  mirrorOciRouteDockerHub: (a: number) =>
    `Docker Hub: Images über 127.0.0.1:${a} ziehen oder den Mirror im Docker-Daemon eintragen`,
  mirrorOciRouteNoPort: 'Kein Port verfügbar (Quelle wird nicht bedient)',
  mirrorServerContainerEnv: 'Umgebung für Container',
  mirrorCopyContainerEnv: 'Umgebung kopieren',
} satisfies Record<string, PortalMessageValue>;

export type PortalMessages = typeof de;

const en: PortalMessages = {
  dashboard: 'Dashboard',
  chat: 'Chat',
  apiTokens: 'API Tokens',
  usage: 'Activity',
  models: 'Models',
  servers: 'AI Servers',
  users: 'Users',
  tools: 'Tools',
  toolsIntro: 'Tools for administrators.',
  management: 'Management',
  portalNavigation: 'Portal Navigation',
  gatewayMetrics: 'Gateway metrics',
  requests24h: 'Requests 24h',
  tokens24h: 'Tokens 24h',
  healthyHosts: 'Healthy servers',
  latencyP95: 'Latency p95',
  welcome: 'Welcome to On-Prem AI Gateway',
  welcomeTo: 'Welcome to',
  gatewayCheck: 'Check gateway',
  gatewayToken: 'Gateway token',
  loading: 'Loading...',
  resourceRetry: 'Try again',
  portalError: 'Portal API error',
  connectionLostTitle: 'Connection lost',
  connectionLostBody: 'Lost connection to the server. Reconnecting…',
  unknownUser: 'Loading user',
  errorAuthInvalidToken: 'Invalid gateway token',
  errorPortalTokenNameRequired: 'Token name is required',
  errorRequestFailed: 'Request failed',
  errorRequestBodyTooLarge:
    'The request is too large: a size limit of the gateway or of a proxy in front of it refused it.',
  requests24hDetail: 'Your requests',
  tokens24hDetail: 'Your tokens',
  healthyHostsDetail: 'healthy / total',
  latencyP95Detail: 'across your requests',
  liveModelRoutes: 'Live Model Routes',
  liveModelRoutesSubtitle: 'Active model paths, providers, and server status at a glance.',
  tableModel: 'Model',
  tableModelType: 'Type',
  tableProvider: 'Provider',
  tableHost: 'Server',
  tableStatus: 'Status',
  tableActions: 'Actions',
  tableServerId: 'Server ID',
  tableName: 'Name',
  tableApis: 'Available via',
  modelFlavorsNoImageVerdict: 'no image verdict',
  modelFlavorsNoImageVerdictTooltip:
    'Image requests are refused until the model has an "image: yes" verdict. For a group, every member needs one.',
  modelFlavorsNone: 'none',
  modelFlavorsNoneTooltipModel: 'This model is not offered under any API.',
  modelFlavorsNoneTooltipGroup: "None of this group's members is offered under any API.",
  modelFlavorsNoneTooltipAdmin:
    "Check the application's API flavors and modes and, for a model the server agent launches, its launch spec.",
  tableModelLoaded: 'Loaded',
  tableModelOffered: 'Offered',
  tableModelLoading: 'Loading',
  tableModelVision: 'Vision',
  tableScope: 'Scope',
  tableRequest: 'Request',
  tableToken: 'Token',
  tableTokens: 'Tokens',
  tableLatency: 'Latency',
  health: 'Health',
  healthHealthy: 'Healthy',
  healthDegraded: 'Degraded',
  healthUnhealthy: 'Unavailable',
  healthUnknown: 'Unknown',
  tableAgent: 'Agent',
  agentStatusActive: 'Active',
  agentStatusInactive: 'Inactive',
  agentStatusUnconfigured: 'No agent',
  statusActive: 'Active',
  statusWatch: 'Watch',
  statusStandby: 'Standby',
  statusSuccess: 'Success',
  statusError: 'Error',
  statusDisabled: 'Disabled',
  statusExpired: 'Expired',
  statusMaintenance: 'Maintenance',
  privacy: 'Privacy',
  imprint: 'Legal notice',
  sourceCode: 'Source',
  terms: 'Terms of use',
  chatIntro:
    'Chat with the active gateway models — replies stream live, with Markdown and image attachments.',
  chatModel: 'Model',
  chatStreamLabel: 'Chat history',
  emptyChatMessage: 'No messages yet.',
  messageLabel: 'Message',
  mockResponsePrefix: 'Mock reply for',
  send: 'Send',
  userRole: 'You',
  assistantRole: 'Gateway',
  tokensIntro: 'Active portal and API keys for gateway access.',
  tokenCreate: 'Create token',
  tokenEditTitle: 'Edit token',
  tokenCreatedName: 'Codex Portal Token',
  oneTimeSecret: 'One-time token',
  copied: 'Copied!',
  tokenListTitle: 'Token list',
  usageIntro: 'Recent gateway requests with token, server, and latency metadata.',
  usageTableTitle: 'Usage metadata',
  stubIntro: 'This section will be expanded in a follow-up plan.',
  signIn: 'Sign in',
  signInIntro: 'Sign in to the portal with your email and password.',
  emailLabel: 'Email',
  passwordLabel: 'Password',
  loginButton: 'Sign in',
  loginTotpTitle: 'Two-factor verification',
  loginTotpIntro: 'Enter the 6-digit code from your authenticator app.',
  loginTotpEnrollTitle: 'Set up two-factor',
  loginVerifyButton: 'Verify',
  logout: 'Sign out',
  profile: 'Profile',
  changePassword: 'Change password',
  currentPasswordLabel: 'Current password',
  newPasswordLabel: 'New password',
  confirmPasswordLabel: 'Confirm password',
  changePasswordButton: 'Change password',
  changePasswordSuccess: 'Password changed.',
  setPasswordTitle: 'Set password',
  setPasswordIntro: 'Set a password for your account.',
  setPasswordButton: 'Save password',
  setPasswordSuccess: 'Password set. You are now signed in.',
  passwordMismatch: 'The passwords do not match.',
  totpTitle: 'Two-factor (TOTP)',
  totpIntro: 'Protect your account with a time-based one-time code (TOTP).',
  totpStatusEnabled: 'Two-factor authentication is active.',
  totpStatusDisabled: 'Two-factor authentication is not set up.',
  totpEnrollButton: 'Set up',
  totpEnrollScanHint: 'Scan the QR code with your authenticator app, then enter the 6-digit code.',
  totpSecretLabel: 'Secret key (manual entry)',
  totpQrAlt: 'TOTP QR code',
  totpCodeLabel: 'Authenticator code',
  totpConfirmButton: 'Activate',
  totpConfirmSuccess: 'Two-factor authentication is now active.',
  totpCopySecret: 'Copy secret key',
  totpDisableButton: 'Disable',
  totpDisableTitle: 'Disable two-factor',
  totpDisableHint: 'Enter a current code to disable.',
  totpDisableSuccess: 'Two-factor authentication has been disabled.',
  usersIntro: 'Create users, assign roles, and manage access.',
  usersTableTitle: 'Users',
  userCreate: 'Invite user',
  userCreateTitle: 'Invite a new user',
  tableEmail: 'Email',
  tableRole: 'Role',
  roleAdmin: 'Admin',
  roleUser: 'User',
  statusInvited: 'Invited',
  userInviteLink: 'Invite link (one-time)',
  userInviteCopy: 'Copy invite link',
  userInviteEmailSent: (email: string) => `Email sent to ${email}.`,
  userInviteEmailFailed: (err: string) =>
    err ? `Email could not be sent: ${err}` : 'Email could not be sent.',
  userActionDisable: 'Disable',
  userActionEnable: 'Enable',
  userActionReinvite: 'Re-invite',
  userActionEdit: 'Edit',
  userActionResetTotp: 'Reset TOTP',
  userResetTotpConfirmTitle: 'Reset TOTP?',
  userResetTotpConfirmBody:
    "The user's two-factor setup is cleared and all sessions are revoked. The user must set up TOTP again.",
  userResetTotpConfirm: 'Reset',
  userResetTotpSuccess: 'TOTP has been reset.',
  userInviteAdminGroupLabel: 'Admin group',
  userInviteAdminGroupSelect: 'Choose an admin group',
  userInviteNoAdminGroupHint: 'You do not manage any admin group to assign a new user to.',
  chatSettings: 'Settings',
  chatSystemPrompt: 'System prompt',
  chatTemperature: 'Temperature',
  chatMaxTokens: 'Max tokens',
  chatReasoningLevel: 'Reasoning',
  chatReasoningModelDefault: (label: string) => `Model default (${label})`,
  chatReasoningModelDefaultUnset: 'Model default',
  chatStop: 'Stop',
  chatNewChat: 'New chat',
  chatRunAsTokenLabel: 'Send as token',
  chatRunAsNone: 'Without token (session)',
  chatModelFromToken: 'Model set by token',
  chatModelsLoadingForToken: "Loading the token's models…",
  chatModelUnavailable: 'Model currently unavailable',
  chatModelLoaded: 'Loaded (available immediately)',
  chatModelLoadedOn: 'Loaded on',
  chatImageModelUnsupported: 'This model cannot process images as input.',
  chatImageGeneratorNoInput: 'This model generates images; it does not accept images as input.',
  chatImagePromptLabel: 'Image prompt',
  chatImageOnlyHint: 'This model generates images. This thread accepts image prompts only.',
  chatImageEditHint:
    'This model generates and edits images. Describe an image, or attach one to edit it.',
  chatAttachImageEdit: 'Attach an image to edit',
  chatImageEditSingleSource: 'An image edit takes exactly one source image.',
  chatImageEditPromptRequired: 'Describe how the image should be edited before sending.',
  chatImageEditSourceType: 'An image edit takes a PNG or JPEG image.',
  chatAudioPassthroughInvalid:
    'The advanced fields must be a JSON object, for example {"seed": 1}. Fix them or clear the field before sending.',
  chatSpeechPassthroughReserved: (field: string) =>
    `The field "${field}" in the advanced fields is reserved: the run sets model, input, stream, stream_format and response_format itself. Remove it before sending.`,
  chatTranscriptionPassthroughReserved: (field: string) =>
    `The field "${field}" in the advanced fields is reserved: the run sets model, file, response_format and stream itself. Remove it before sending.`,
  chatSpeechPromptLabel: 'Text to speak',
  chatSpeechOnlyHint:
    'This model speaks text. This thread accepts text to speak only; the reply is an audio file.',
  chatSpeechNoImageInput:
    'This model speaks text; speech synthesis does not accept images as input.',
  chatSpeechVoice: 'Voice',
  chatSpeechVoiceDefault: 'Default (model)',
  chatSpeechVoiceHint: 'Pick a voice from the list or type a name',
  chatSpeechSpeed: 'Speed',
  // See the German block: shown only for a model the gateway says takes a language.
  chatSpeechLanguage: 'Language',
  chatSpeechLanguageDefault: 'Default (model)',
  chatSpeechLanguageHint:
    'ISO-639-1 code of the language to speak in, for example de or en. Leave blank for the model default.',
  // See the German block: shown only for a model marked speech_voice_design.
  chatSpeechVoiceDescription: 'Voice description',
  chatSpeechVoiceDescriptionPlaceholder: 'e.g. a calm, deep male voice, slightly hoarse',
  chatSpeechVoiceDescriptionHint:
    'Describe the voice in your own words; the model designs the voice from it. Leave blank for the selected voice or the model default.',
  chatSpeechFormatHint: 'The audio is always returned as WAV.',
  // See the German block: shown only for a model the gateway can stream.
  chatSpeechStream: 'Play while generating (streaming)',
  chatSpeechStreamHint:
    'The model delivers its audio while it is generated, and it plays at once. The finished audio then appears as a file as usual.',
  // See the German block: the answer-audio retention control of the speech settings.
  chatAudioKeep: 'Keep audio answers',
  chatAudioKeepAll: 'Keep all',
  chatAudioKeepLast: 'Keep last N',
  chatAudioKeepLastCount: 'Answers to keep (N)',
  chatAudioKeepHint:
    'Turn this off to not store audio answers at all. That only works while the answer streams (plays while it is generated): audio that is not streamed can only be heard from storage, so it is kept anyway.',
  chatAudioKeepLastInvalid:
    'Enter a whole number of 1 or more, or choose "Keep all". While the value is invalid, every answer is kept.',
  // See the German block: the confirm of a retention change that deletes stored audio.
  chatAudioPrunePending: (keep: number, removed: number) => {
    const answers = removed === 1 ? 'answer' : 'answers';
    if (keep === 0) {
      return `The stored audio of ${removed} ${answers} will be permanently deleted because audio is no longer stored. The text stays.`;
    }
    const kept = keep === 1 ? 'answer' : 'answers';
    return `The stored audio of ${removed} older ${answers} will be permanently deleted so that only the last ${keep} ${kept} keep their audio. The text stays.`;
  },
  chatAudioPruneConfirm: 'Apply and delete audio',
  chatAudioPruneDiscard: 'Discard',
  chatSpeechAdvanced: 'Advanced',
  chatSpeechPassthrough: 'Extra request fields (JSON)',
  chatSpeechPassthroughHint:
    'A JSON object of extra fields for the speech request, for example {"instructions": "Speak slowly."} or a model-specific option such as {"seed": 1}. The fields model, input, stream, stream_format and response_format are reserved (in any letter case): if one of them appears here, the request is not sent. If you set "Voice" or "Speed" above, that value wins over a voice or speed field here. Leave blank to send nothing extra.',
  chatTranscriptionInputLabel: 'Audio to transcribe',
  chatTranscriptionOnlyHint:
    'This model turns speech into text. Attach an audio file or record right in the browser; the reply is the transcript as text.',
  chatTranscriptionNeedsAudio: 'Attach an audio file or record audio first.',
  chatTranscriptionReplayNoAudio:
    'This message has no audio, so there is nothing to transcribe. Attach an audio file or record audio and send it as a new message.',
  chatAttachAudio: 'Attach audio file',
  chatAttachedAudio: 'Attached audio',
  chatRemoveAudio: 'Remove audio',
  chatAudioRecordingLabel: 'Recording',
  chatTranscriptionConverting: 'Converting audio…',
  // See the German block: the live mode of the transcription composer (#266).
  chatTranscriptionMode: 'Input mode',
  chatTranscriptionModeFile: 'File',
  chatTranscriptionModeRecord: 'Record',
  chatTranscriptionModeLive: 'Live',
  chatTranscriptionLive: 'Transcribe while speaking (streaming)',
  chatTranscriptionLiveHint:
    'The model turns your speech into text while you speak, and the text appears at once. "Stop live recording" puts the finished transcript into the chat. The audio itself is not stored.',
  chatTranscriptionLiveStart: 'Start live recording',
  chatTranscriptionLiveStop: 'Stop live recording',
  chatTranscriptionLiveConnecting: 'Connecting…',
  chatTranscriptionLiveListening: 'Listening…',
  chatTranscriptionLiveReconnecting:
    'The connection was interrupted. Reconnecting… What is said meanwhile is lost.',
  chatTranscriptionLiveTranscript: 'Live transcript',
  chatTranscriptionLiveUse: 'Use transcript',
  chatTranscriptionLiveTurn: 'Live recording',
  chatTranscriptionLiveError: 'The live transcription failed. Try again, or record a clip instead.',
  chatTranscriptionLiveUnsupported:
    'Live transcription is not available here (browser or model). Record a clip or attach an audio file instead.',
  chatTranscriptionLiveBusy:
    'The model is already transcribing another live recording. Try again in a moment.',
  chatVoice: 'Voice Chat',
  chatVoiceHint:
    'Talk to the model: your words are transcribed live and the answer is read out. The microphone is paused while the answer is spoken.',
  chatVoiceIndicator: 'Voice Chat status',
  chatVoiceStateOff: 'Off',
  chatVoiceStateConnecting: 'Connecting… Loading the models.',
  chatVoiceStateListening: 'Listening…',
  chatVoiceStateThinking: 'Thinking…',
  chatVoiceStateSpeaking: 'Speaking…',
  chatVoiceStateDraining: 'Finishing the answer…',
  chatVoiceStateIdle: 'Not listening',
  chatVoiceMicPaused:
    'The microphone is paused until the answer has been spoken. You are not being heard right now.',
  chatVoiceIdleHint: 'Hold the talk button to speak.',
  chatVoicePushToTalk: 'Hold to talk',
  chatVoiceCancel: 'Cancel whole answer',
  chatVoiceDismiss: 'Dismiss',
  chatVoiceTranscript: 'Your words',
  chatVoiceAnswer: 'Answer',
  chatVoicePlayback: 'Answer playback',
  chatVoicePause: 'Pause',
  chatVoiceResume: 'Resume',
  chatVoiceMute: 'Mute answer',
  chatVoiceUnmute: 'Unmute answer',
  chatVoiceStopPlayback: 'Stop speaking',
  chatVoiceMicMute: 'Mute microphone',
  chatVoiceMicUnmute: 'Unmute microphone',
  chatVoiceStatePaused: 'Answer paused',
  chatVoiceStateMicMuted: 'Microphone muted',
  chatVoiceMicMutedDetail:
    'Your microphone is muted, so you are not being heard. Unmute it to talk.',
  chatVoiceUnavailableLlm: 'Select an available chat model (one that can chat) to use Voice Chat.',
  chatVoiceUnavailableAsr:
    'Voice Chat needs a transcription model with live streaming. None is available right now.',
  chatVoiceUnavailableTts:
    'Voice Chat needs a speech model with streaming. None is available right now.',
  chatVoiceUnavailableChecking: 'Checking the available voice models…',
  chatVoiceAsrModel: 'Transcription model',
  chatVoiceTtsModel: 'Speech model',
  chatVoiceModelAuto: 'Automatic (loaded model preferred)',
  chatVoiceModelUsing: (model: string) => `Uses: ${model}`,
  chatVoiceLlmNote: (model: string) =>
    `The chat model is this chat's own model: ${model}. Pick it in the model selector above.`,
  chatVoiceSystemPrompt: 'Voice Chat system prompt',
  chatVoiceSystemPromptHint:
    "Used for the answers of Voice Chat in this chat. This prompt is appended to the chat's system prompt, which still sets the persona and context. The default asks for short spoken summaries in sections (one for a short answer, several for a long one) and the full answer as text. Leave empty to use the default.",
  chatVoiceSystemPromptReset: 'Reset to default',
  chatVoiceSystemPromptEdited: 'Edited',
  chatVoiceSpokenSummary: 'Spoken summary',
  chatVoiceResynth: 'Play (re-synthesize)',
  chatVoiceResynthError: 'Could not generate the audio.',
  chatVoiceErrorAsrUnavailable:
    'The transcription model cannot be used for Voice Chat (unreachable, no live streaming, or it could not be started).',
  chatVoiceErrorLlmUnavailable:
    'The chat model cannot be used for Voice Chat (unreachable, not a chat model, or it could not be started).',
  chatVoiceErrorTtsUnavailable:
    'The speech model cannot be used for Voice Chat (unreachable, no streaming, or it could not be started).',
  chatVoiceErrorCoLoad:
    'The three models (transcription, chat, speech) cannot be loaded at the same time. That is down to the server configuration (co-residency settings and GPU VRAM budgets): pick other transcription or speech models, or contact your administrator.',
  chatVoiceErrorAudioSettings:
    'The speech settings stored with this chat are invalid or too large. Use Voice Chat in a new chat.',
  chatVoiceErrorTicket: 'Voice Chat could not be started. Try again in a moment.',
  chatVoiceErrorNoRealtimeModel:
    'No model is fast enough for Voice Chat: the transcription or speech model keeps up with the real time a conversation needs on no server, as measured. Pick a faster model, or contact your administrator.',
  chatVoiceErrorNoRealtimeAsr:
    'The transcription model is too slow for Voice Chat: as measured, it keeps up with the real time a conversation needs on no server. Pick a faster transcription model, or contact your administrator.',
  chatVoiceErrorNoRealtimeTts:
    'The speech model is too slow for Voice Chat: as measured, it keeps up with the real time a conversation needs on no server. Pick a faster speech model, or contact your administrator.',
  chatVoiceErrorRefused: 'The gateway refused Voice Chat.',
  chatVoiceErrorUnsupported:
    'Voice Chat is not available in this browser: it needs a current browser, microphone access and a secure connection (HTTPS).',
  chatVoiceErrorCapture:
    'The microphone or the audio processing failed. Switch Voice Chat on again.',
  chatVoiceErrorDropped: 'The connection was interrupted. Switch Voice Chat on again.',
  chatVoiceErrorTurn: 'That answer failed. Hold the talk button to try again.',
  chatVoiceErrorDetails: 'Details',
  chatAudioError: 'Could not attach the audio.',
  chatAudioErrorType:
    'Unsupported file type. Attach an audio file, for example WAV, MP3, M4A, OGG or WEBM.',
  chatAudioErrorSize: 'Audio is too large (max 20 MB).',
  chatAudioErrorEmpty: 'The audio file is empty.',
  chatAudioErrorDecode: 'This audio file could not be processed.',
  chatRecordStart: 'Start recording',
  chatRecordStop: 'Stop recording',
  chatRecordUse: 'Use recording',
  chatRecordDiscard: 'Discard recording',
  chatRecordElapsed: 'Recording time',
  chatRecordPreview: 'Recording preview',
  chatRecordRequesting: 'Waiting for microphone permission…',
  chatRecordDenied:
    'Microphone access was denied. Allow it in your browser settings and try again.',
  chatRecordUnsupported:
    'This browser cannot record here: recording needs a current browser and a secure connection (HTTPS). Attach an audio file instead.',
  chatRecordFailed: 'The recording failed. Check your microphone and try again.',
  chatTranscriptionLanguage: 'Language',
  chatTranscriptionLanguageHint:
    'ISO-639-1 code of the spoken language, for example en or de. Leave blank to let the model detect it.',
  chatTranscriptionPrompt: 'Prompt',
  chatTranscriptionPromptHint:
    'Optional text that guides the model, for example the spelling of names and terms in the audio.',
  chatTranscriptionTemperature: 'Temperature',
  chatTranscriptionDefault: 'Default (model)',
  chatTranscriptionDiarize: 'Identify speakers (diarization)',
  chatTranscriptionDiarizeHint:
    'Shows who said what in a file or recording. Only some models can do this; if the model finds one speaker or none, you get the ordinary transcript. It does not apply to live transcription.',
  chatTranscriptionFormatHint: 'The reply is always text (the transcript).',
  chatTranscriptionAdvanced: 'Advanced',
  chatTranscriptionPassthrough: 'Extra request fields (JSON)',
  chatTranscriptionPassthroughHint: String.raw`A JSON object of extra fields for the transcription request, for example {"key": "value"} or a model-specific option; each value keeps its JSON type. The fields model, file, response_format and stream are reserved (in any letter case): if one of them appears here, the request is not sent. Field names may not be empty or contain control characters, quotation marks (") or backslashes (\). If you set "Language", "Prompt" or "Temperature" above, that value wins over a field of the same name here. Leave blank to send nothing extra.`,
  chatTranscriptionPassthroughInvalid:
    'The advanced fields must be a JSON object, for example {"key": "value"}. Fix them or clear the field before sending.',
  chatTranscriptionPassthroughBadKey: (field: string) =>
    String.raw`The field name ${field} in the advanced fields is invalid: names may not be empty or contain control characters, quotation marks (") or backslashes (\). Fix it before sending.`,
  chatAttachMask: 'Attach a mask',
  chatAttachMaskTooltip:
    'Attach a mask (a PNG the size of the image): its transparent area marks the region to edit',
  chatAttachedMask: 'Mask',
  chatRemoveMask: 'Remove mask',
  chatMaskNeedsSource: 'A mask needs a source image. Please attach the image to edit first.',
  chatMaskErrorType: 'A mask must be a PNG image.',
  chatImageSize: 'Image size',
  chatImageSizeDefault: 'Default (model)',
  chatImageCount: 'Number of images',
  chatImageOutputFormat: 'Format',
  chatImageFormatDefault: 'Default (PNG)',
  chatImageCompression: 'Compression',
  chatImageAdvanced: 'Advanced (sd-server)',
  chatImageAdvancedDefault: 'Default (model)',
  chatImageNegativePrompt: 'Negative prompt',
  chatImageSampler: 'Sampler',
  chatImageScheduler: 'Scheduler',
  chatImageSteps: 'Steps',
  chatImageCFG: 'CFG',
  chatImageSeed: 'Seed',
  chatImageClipSkip: 'Clip skip',
  chatImageStrength: 'Strength (edit)',
  chatImageStrengthHint:
    'How far an image edit departs from the source image (0–1). Blank uses the sd-server default (0.75). Models that edit with reference images often need a higher value.',
  chatImageRunPending: 'Waiting for image',
  chatImageNoIntermediateNews:
    'No intermediate updates – the image arrives finished or not at all.',
  chatRegenerate: 'Regenerate',
  chatEdit: 'Edit',
  chatSave: 'Save',
  chatCancel: 'Cancel',
  chatAttachImage: 'Attach image',
  chatAttachedImage: 'Attached image',
  chatDownloadImage: 'Download image',
  chatRefineImage: 'Refine this image',
  chatGeneratedImage: 'Generated image',
  chatImageDownloadError: 'Could not download the image.',
  chatAudioRunPending: 'Waiting for audio',
  chatAudioNoIntermediateNews:
    'No intermediate updates – the audio arrives finished or not at all.',
  // See the German block: the pending turn of a speech run that plays while it generates.
  chatAudioStreamLive: 'Playing while it is generated',
  chatAudioStreamLiveHint: 'The finished audio appears here once the generation is complete.',
  chatAudioMute: 'Mute',
  chatAudioUnmute: 'Unmute',
  chatAudioAbort: 'Abort generation',
  chatAudioStopPlayback: 'Stop playback',
  chatGeneratedAudio: 'Generated audio',
  chatDownloadAudio: 'Download audio',
  chatAudioDownloadError: 'Could not download the audio.',
  chatAudioLoadError: 'Could not load the audio.',
  chatAudioNotStored: 'The audio for this answer is not stored.',
  chatAudioDelete: 'Delete audio',
  chatAudioDeleteConfirm:
    'Delete the audio of this answer? This cannot be undone – “Regenerate” can create it again.',
  chatAudioDeleteAction: 'Delete',
  chatTranscriptionRunPending: 'Waiting for transcript',
  chatTranscriptionNoIntermediateNews:
    'No intermediate updates – the transcript appears as soon as the model delivers text.',
  chatTranscriptionSpeaker: (number: number) => `Speaker ${number}`,
  chatTranscriptionSpeakerView: 'Transcript by speaker',
  chatReasoning: 'Reasoning',
  chatReasoningActive: 'Thinking ...',
  chatImageError: 'Could not attach the image.',
  chatImageErrorType: 'Only JPG, PNG, GIF or WEBP are supported.',
  chatImageErrorSize: 'Image is too large (max 20 MB).',
  chatImageErrorCount: 'At most 5 images per message.',
  chatCopy: 'Copy',
  chatCharsUnit: 'chars',
  chatCharsPerSecUnit: 'chars/s',
  chatTokensPerSecUnit: 'tokens/s',
  chatTtftLabel: 'TTFT',
  chatViewRaw: 'View source',
  chatViewRendered: 'View rendered',
  chatStreamingIndicator: 'Streaming…',
  chatSidebarLabel: 'Chats',
  chatListEmpty: 'No chats yet',
  chatUntitled: 'Untitled',
  chatCopyId: 'Copy chat ID',
  chatRename: 'Rename',
  chatDelete: 'Delete chat',
  chatDeleteConfirm: 'Delete this chat?',
  chatCollapseList: 'Collapse chat list',
  chatExpandList: 'Expand chat list',
  chatBusy: 'Please wait until the response finishes.',
  errorAuthInvalidCredentials: 'Email or password is incorrect',
  errorAuthCsrfRequired: 'Security header missing',
  errorAuthSessionInvalid: 'Session has expired',
  errorAuthSetPasswordTokenInvalid: 'Invite link is invalid or expired',
  errorAuthPasswordTooWeak: 'Password must be at least 10 characters',
  errorAuthTotpInvalid: 'The entered code is invalid',
  errorTotpInvalidCode: 'The entered code is invalid',
  errorTotpDisableForbidden: 'Two-factor cannot be disabled in this mode',
  errorAdminUserConflict: 'User already exists',
  errorAdminCannotDisableLastAdmin: 'Cannot remove the last active admin',
  errorAdminUserNotFound: 'User not found',
  errorPortalTokenRequired: 'Please select a token',
  errorPortalTokenForbidden: 'Token is not usable',
  tokenNameLabel: 'Name',
  tokenScopesLabel: 'Scopes',
  tokenActionEdit: 'Edit',
  tokenActionDelete: 'Delete',
  tokenActionEnable: 'Enable',
  tokenActionDisable: 'Disable',
  tokenActionSave: 'Save',
  tokenActionCancel: 'Cancel',
  tokenDeleteConfirm: 'Delete this token?',
  tokenActionRotate: 'Regenerate',
  tokenRotateConfirmTitle: 'Regenerate token?',
  tokenRotateConfirmBody:
    'The current token is invalidated immediately. A new token is generated and shown once.',
  tokenRotateConfirm: 'Regenerate',
  errorPortalTokenNameConflict: 'A token with this name already exists',
  errorPortalTokenStatusInvalid: 'Invalid token status',
  errorPortalTokenNotFound: 'Token not found',
  errorPortalTokenScopeInvalid: 'Invalid token scope',
  errorPortalTokenScopeForbidden: 'This scope is not allowed',
  serversIntro: 'Create AI servers and manage their domain and owners.',
  storageServers: 'Storage servers',
  storageServersIntro: 'Create storage servers and manage their domain and owners.',
  storageServerListTitle: 'Storage server list',
  serverRolesLabel: 'Roles',
  serverRoleAi: 'AI server',
  serverRoleStorage: 'Storage server',
  serverRolesRequiredHint: 'At least one role is required.',
  serverRolesSave: 'Save roles',
  serverRolesSaved: 'Roles saved.',
  serverListTitle: 'Server list',
  serverCreate: 'Create server',
  serverEditTitle: 'Edit server',
  serverNameLabel: 'Name',
  serverDomainLabel: 'Domain',
  serverPathSuffixLabel: 'Server path suffix',
  serverPathSuffixHelp: 'Appended to the server URL (optional).',
  serverAdminGroupLabel: 'Admin group(s)',
  serverAdminGroupAuto: (name: string) => `Admin group: ${name}`,
  serverAdminGroupSystemGroupLabel: 'System group',
  serverAdminGroupSystemGroupAuto: (name: string) => `System group: ${name}`,
  serverNoAdminGroupHint:
    'You do not manage an admin group with server management — ask an owner/co-manager to add you.',
  serverAdminGroupsSectionTitle: 'Admin groups',
  serverAdminGroupsSave: 'Save admin groups',
  serverAdminGroupsSaved: 'Admin groups saved.',
  serverEnergySection: 'Energy & cost',
  serverEnergySectionIntro: 'Optional power and cost-attribution settings for this server.',
  serverEnergySave: 'Save energy & cost',
  serverEnergySaved: 'Energy & cost saved.',
  serverEstimatedWatts: 'Estimated power (W)',
  serverEstimatedWattsHelp:
    'Typical power draw under load (W). Used to attribute energy/cost when no measured value is available. 0 = no estimate.',
  serverIdleWatts: 'Idle power (W)',
  serverIdleWattsHelp:
    'Idle power draw (W). Subtracted to compute the marginal (request-caused) energy. 0 = auto.',
  serverPricePerKwh: 'Price (per kWh)',
  priceUnitLabel: 'Price unit',
  serverPue: 'PUE factor',
  serverPueHelp:
    "Datacenter overhead factor (PUE) for cooling/infrastructure, multiplied onto the server's draw. E.g. 1.5 = +50% overhead. 0 = system default.",
  serverNetbirdEnable: 'Server in the NetBird network',
  serverNetbirdOnlyForcedNote:
    'NetBird-only transport is on — new servers are automatically in the NetBird network.',
  serverNetbirdOnlyPrecheckWarning:
    'NetBird-only transport is on: pre-selected. A server outside the NetBird network will likely be unreachable.',
  serverNetbirdDomainAuto: 'The domain is managed automatically by the NetBird peer.',
  serverNetbirdKeyTitle: 'NetBird setup key',
  serverNetbirdKeyHint:
    'This setup key is shown only once. Redeem it on the server host with the NetBird client.',
  serverNetbirdError: (err: string) =>
    err
      ? `Server created, but NetBird setup failed: ${err}`
      : 'Server created, but NetBird setup failed.',
  serverNetbirdRegenerate: 'Regenerate setup key',
  serverNetbirdRegenerateConfirm: 'Generate a new NetBird setup key? The key is shown only once.',
  serverNetbirdEnroll: 'NetBird enrollment (setup key)',
  serverNetbirdNotRegistered: 'Not registered',
  serverNetbirdConnected: 'Connected',
  serverNetbirdDisconnected: 'Disconnected',
  serverNetbirdLinkTitle: 'NetBird linkage',
  serverNetbirdEnabledLabel: 'NetBird enabled',
  serverNetbirdPeerId: 'Peer ID',
  serverNetbirdGroupId: 'Group ID',
  serverNetbirdGroups: 'NetBird groups',
  serverNetbirdGroupsUnenrolled: 'Peer not yet enrolled',
  serverNetbirdSetupKeyId: 'Setup key ID',
  serverNetbirdLinkSave: 'Save linkage',
  serverNetbirdLinkSaved: 'NetBird linkage saved.',
  serverNetbirdPeerPick: 'Pick a NetBird peer',
  serverNetbirdPeerInUse: 'This NetBird peer is already linked to another server.',
  serverNetbirdPeerLinked: 'already linked',
  serverNetbirdPeerDomainHint: (x: string) => `Domain will be: ${x}`,
  serverNetbirdDeletePeer: 'Also delete NetBird peer and setup key',
  serverNetbirdPeerDeleteWarning:
    'Server deleted, but the NetBird resources (peer/setup key) could not be fully removed.',
  serverNetbirdSetupCommand: 'Console command',
  serverNetbirdPeerManagedLabel: 'Treat as gateway-created peer',
  serverNetbirdPeerManagedHelp:
    'Controls the delete pre-selection and whether a new setup key may be generated.',
  serverNetbirdPeerNotManaged: 'A setup key can only be regenerated for gateway-managed peers.',
  serverNetbirdPolicyExclude: 'Exclude this server from policy management',
  serverNetbirdPolicyExcludeHelp:
    'The gateway manages all servers by default; this server is excluded.',
  serverNetbirdPolicyInclude: "Let the gateway manage this server's access policy",
  serverNetbirdPolicyIncludeHelp:
    'The gateway manages only selected servers by default; this server is included.',
  serverNetbirdPolicyForcedNote:
    'Deny-by-default is on — this server must be added to policy management, or it will be unreachable.',
  serverNetbirdPolicyPrecheckNote:
    'Deny-by-default is on: pre-selected. Without opt-in the server will likely be unreachable.',
  serverNetbirdPolicyOptOutDenyNote:
    'Deny-by-default is on: opt-out removes the automatic access rule — the server will then likely be unreachable.',
  serverNetbirdOnlyPolicyWarning:
    'NetBird-only transport is active: a server excluded from (or not covered by) policy management gets no automatic access rule, so the gateway may no longer be able to reach it.',
  serverNetbirdAllowPing: 'Allow ping',
  serverNetbirdPingExclude: 'Do not allow ping for this server',
  serverStatusLabel: 'Status',
  serverManagedRuntimeOnlyLabel: 'Accept only agent-managed applications',
  serverManagedRuntimeOnlyHelp:
    "While on, only a server_agent application can be created on this server; every other type is refused at creation. Two things that does not tell you: the setting is NOT retroactive — this server's existing applications keep running and stay editable to any type. And once the one server_agent application exists, the create button there disappears entirely, because exactly one agent runs per server — no creatable type is left.",
  serverOwnersLabel: 'Owners',
  serverActionEdit: 'Edit',
  serverActionSave: 'Save',
  serverActionCancel: 'Cancel',
  serverActionDelete: 'Delete',
  serverDeleteConfirm: 'Delete this server?',
  tableDomain: 'Domain',
  tableOwners: 'Owners',
  errorServerNotFound: 'Server not found',
  errorServerForbidden: 'Not allowed',
  errorServerNameRequired: 'Server name is required',
  errorServerDomainRequired: 'Domain is required',
  errorServerStatusInvalid: 'Invalid server status',
  errorServerOwnerInvalid: 'Invalid owner',
  errorServerRoleRightMissing:
    'You lack the right for one of this server roles (manage AI servers or storage servers).',
  errorServerRoleInUse:
    'The role is in use: AI server while the server has applications; storage server while storage jobs of this server are running or queued.',
  errorServerRolesEmpty: 'A server needs at least one role.',
  errorServerRoleUnknown: 'Unknown server role.',
  errorResourceGroupStorageProvisionForbidden:
    'Storage access needs the storage right on a storage server of this resource group.',
  applications: 'Applications',
  applicationsIntro: "Create and manage this server's applications.",
  modelMappings: 'Model Mappings',
  modelMappingsIntro: 'Map gateway model names to application model names.',
  applicationType: 'Type',
  applicationTypeServerAgentTaken:
    'Exactly one agent runs per server — so only one server_agent application is possible. This server already has one: edit or delete it instead of creating a second.',
  applicationTypeManagedRuntimeOnly:
    "This server only accepts agent-managed applications — so server_agent is the only type it can be created with, and the form is already set to it. The restriction applies to creating only: this server's existing applications stay editable to any type.",
  // stable_diffusion_cpp's three diverging defaults (health mode, API
  // flavors, timeout) explained where the operator can see them -- the
  // values themselves are silent. See applicationTypeDefaults.ts.
  applicationTypeStableDiffusionCppNote:
    'stable-diffusion.cpp serves image requests only. The server exposes no /v1/health endpoint, so the health check mode defaults to "Model sync" instead of "Check health path"; the timeout defaults to 10 minutes instead of 30 seconds, because a generation takes far longer than a text reply; and the API flavor defaults to "openai_images" only, instead of openai/anthropic, so this server is never offered as a text candidate.',
  // audio_cpp's three diverging defaults (API flavors, timeout, health path)
  // explained where the operator can see them. Its health check MODE is not one
  // of them: it has a real health endpoint, at /health. See
  // applicationTypeDefaults.ts.
  applicationTypeAudioCppNote:
    'audio.cpp serves speech synthesis requests only. The timeout defaults to 10 minutes instead of 30 seconds, because a synthesis can take far longer than a text reply; and the API flavor defaults to "openai_audio" only, instead of openai/anthropic, so this server is never offered as a text candidate. The health check mode stays at "Check health path", but the health path defaults to /health instead of /v1/health, because the server answers /health and returns 404 for /v1/health.',
  applicationTypeVllmSrNote:
    'vLLM Semantic Router is supported here in Engine mode only (vllm-sr serve <model> --engine); Router mode is not supported. Grant each model on the listener (listeners[].apis.systemone.models), and set the listener api_keys to this application\'s API key. The listener answers a request that runs longer than 30 s with 504 unless the client sends options.deadline_ms. Health is checked via /v1/systemone/models, because /health is on the container\'s management port. The default port is 8899, the timeout 10 minutes, and the API flavor only "decisions"; decisions passthrough is not offered. The listener answers a model it does not grant with 404 systemone_not_published, which the probe records as "decision: no"; if you grant the model later, clear the verdict in the portal (or restart the gateway) so it is probed again.',
  applicationTypeStrataNote:
    "Strata (Niko1221/Strata). Works with `strata serve` and with the desktop app's LAN share (app port + 1). Set the Strata API key as the application token — the share requires it, and a keyless Strata refuses host names. One model per Strata process. Older Strata releases answer 404 on /v1/responses: set the Responses mode to translate.",
  applicationPort: 'Port',
  applicationScheme: 'Scheme',
  applicationFlavors: 'API flavors',
  // The third flavor checkbox's label. Unlike openai and anthropic it names
  // the purpose next to the API value, because the value alone does not say
  // that it enables image generation (/v1/images/generations).
  applicationFlavorOpenaiImages: 'openai_images (image generation)',
  // The decisions flavor checkbox's label. It names the purpose instead of the
  // API value, because "decisions" alone does not say that it enables System
  // One decisions (/v1/systemone).
  applicationFlavorDecisions: 'Decisions (System One)',
  // The fourth flavor checkbox's label, for the same reason as the third's: it
  // enables speech synthesis (/v1/audio/speech).
  applicationFlavorOpenaiAudio: 'openai_audio (speech synthesis)',
  // Shown under the flavor checkboxes when none is ticked. The backend stores
  // an empty list as openai + anthropic, so the form would save something
  // other than what it shows.
  applicationFlavorsRequired:
    'Select at least one API flavor. With none selected, the application would be saved as openai + anthropic.',
  applicationNativeNote:
    'Each coding-agent endpoint can be set to Disabled, Translate into the internal format (/v1/chat/completions), or Pass-through in its native format. The endpoint is only served when the matching API flavor (openai resp. anthropic) is enabled.',
  // The live-timings switch on the shared API-variant block. Both forms
  // render that block, so all four strings carry the application* prefix its
  // neighbours already use, even though the Auto hint only ever shows on the
  // launch-spec side.
  applicationLiveTimings: 'Ask the upstream for live timings',
  applicationLiveTimingsNote:
    'Sets llama.cpp\'s "timings_per_token" on streamed Codex requests (/v1/responses), so Running connections show a tokens/sec the upstream reports for the whole request instead of one derived here, once the upstream first reports a rate. While this is on, the recorded request body is no longer exactly the body that was sent.',
  applicationLiveTimingsUnsupportedNote:
    'Live timings are available for llama.cpp only. For this type the parameter is not set, and a stored yes is cleared on the next save.',
  applicationLiveTimingsDelegatedNote:
    'For this type the model\'s launch spec decides, not the application: the switch lives under "Runtime specs" on the individual model. It takes effect only if that spec really launches a llama.cpp server. A value stored here would be replaced by the spec\'s when a request is served, so this form deliberately offers no second switch.',
  applicationLiveTimingsAutoNote:
    'Type is set to "Auto", so which kind of server the binary launches is only detected by the gateway. Left unticked, the gateway decides — a newly created llama.cpp launch spec gets live timings, any other kind does not, and an existing spec keeps its stored value. A ticked box on a spec that is not llama.cpp is refused on save — including when it arrived ticked from the stored value and nobody clicked it. If a save that was really about the binary path is refused, untick the box and save again.',
  applicationResponsesMode: 'Codex (Responses API)',
  applicationMessagesMode: 'Claude Code (Anthropic Messages)',
  applicationModeDisabled: 'Disabled',
  applicationModeTranslate: 'Translate',
  applicationModePassthrough: 'Pass-through',
  applicationDecisionsMode: 'Decisions (OpenAI Decisions)',
  applicationDecisionsModeAuto: 'Automatic',
  applicationSystemOneMode: 'Decisions (System One)',
  applicationDecisionsModeNote:
    'Only apply while decisions is ticked. OpenAI Decisions (/v1/decisions): Automatic passes through to upstreams that answer it natively and translates to System One otherwise; Pass-through is not available for llama.cpp. System One (/v1/systemone): Automatic passes through when the model answers System One and otherwise translates to OpenAI Decisions when the model answers that; Translate is not available for llama.cpp and vllm-sr. An OpenAI vendor account with an API key serves gpt-6-luna on both decision endpoints (/v1/decisions passes through, /v1/systemone is translated).',
  applicationModeEmulate: 'Emulate (chat model)',
  applicationDecisionEmulationNote:
    "Emulate answers decisions through the server's chat model. The probabilities are estimated and uncalibrated. Tokens must opt in via decisions_emulation, and the answers are marked as emulated.",
  applicationLoadedModelsLegend: 'Loaded models',
  applicationLoadedModelsPath: 'Status path',
  applicationLoadedModelsFormat: 'Format',
  applicationLoadedModelsNote:
    'Optional path the gateway polls to learn which models are currently loaded (e.g. /running for llama-swap, /props for llama.cpp, /v1/models for vLLM). Leave empty to disable. A server agent reporting loaded models takes precedence.',
  applicationLoadedFormatAuto: 'Automatic',
  applicationLoadedFormatOpenai: 'OpenAI (/v1/models)',
  applicationLoadedFormatLlamaSwap: 'llama-swap (/running)',
  applicationLoadedFormatLlamaCpp: 'llama.cpp (/props)',
  applicationLoadedFormatLitellm: 'LiteLLM (/health)',
  applicationLoadedFormatSdcpp: 'stable-diffusion.cpp (/sdapi/v1/sd-models)',
  applicationContextProbePath: 'Context probe path',
  applicationContextProbePathHelp:
    '"{model}" is replaced with the upstream model name (loaded models only).',
  applicationContextProbeNote:
    'Optional. Endpoint for context size (llama.cpp "/props"). Empty = off.',
  // server_agent: the gateway derives the values of the three probe fields
  // itself, the loaded state from the agent router's /running and the
  // context size per model through /upstream/{model}/props or the agent's
  // telemetry. The fields stay disabled and are cleared on save; this note
  // says where the values come from instead.
  applicationProbeFieldsDisabledNote:
    "For server_agent applications the gateway derives loaded state and context size itself: loaded state from the agent router's /running, context size per model from its runtime spec (through /upstream/{model}/props or the agent's telemetry). This field is locked here and cleared on save.",
  applicationPathSuffixLabel: 'App path suffix',
  applicationApiTokenLabel: 'API token',
  applicationApiTokenNote:
    'Sent to the upstream, never returned. Leave blank to keep the stored token.',
  applicationApiTokenSetPlaceholder: 'set',
  applicationApiTokenClear: 'Clear token',
  applicationApiTokenHeaderLabel: 'Token header',
  applicationApiTokenHeaderHelp:
    'Empty = Authorization: Bearer; otherwise the header name (e.g. x-api-key).',
  applicationMetricsLegend: 'Auto-update metrics',
  applicationScheduledBenchmark: 'Scheduled benchmark',
  applicationScheduledBenchmarkIntervalLabel: 'Benchmark interval (seconds)',
  applicationOpportunisticMetrics: 'Opportunistic update (from live traffic)',
  applicationMetricsNote:
    'Scheduled runs start only when the server is idle and skip locked metrics; opportunistic update writes speed from real requests.',
  applicationAdvanced: 'Advanced',
  applicationPriority: 'Priority',
  applicationWeight: 'Weight',
  applicationTimeout: 'Timeout (ms)',
  applicationAffinityTtl: 'Affinity TTL (s)',
  applicationAdmissionQueueTimeout: 'Admission queue timeout (s)',
  applicationAdmissionQueueTimeoutHelp: '0 = wait until the client aborts',
  applicationAlwaysReachable: 'Always reachable',
  applicationHealthPath: 'Health path',
  applicationHealthMode: 'Health check mode',
  applicationHealthModePath: 'Check health path',
  applicationHealthModeModelSync: 'Model sync',
  applicationHealthModeNote:
    'Model sync checks reachability via the model-discovery endpoint and reconciles models automatically on every check.',
  applicationHealthIntervalLabel: 'Health check interval',
  applicationHealthIntervalDefault: 'Default (system setting)',
  applicationHealthIntervalCustom: 'Custom',
  applicationHealthIntervalSecondsLabel: 'Interval (seconds)',
  applicationHealthIntervalNote:
    'Uses the interval from the system settings (follows changes there automatically).',
  applicationHealthIntervalCurrent: 'Current',
  applicationReachable: 'Reachable',
  applicationUnreachable: 'Unreachable',
  applicationReachableNever: 'Not checked yet',
  applicationProxyStatus: 'HTTPS proxy',
  applicationProxied: 'Proxied',
  applicationNotProxied: 'Not proxied',
  applicationProxyChipExcluded: 'Excluded',
  applicationProxyLegend: 'HTTPS proxy',
  applicationProxyExcluded: 'Not part of the TLS proxy (I manage http/https myself)',
  applicationProxyExcludedNote:
    'The gateway will not open a TLS proxy listener for this application and will never change its scheme. Choose http or https above yourself.',
  applicationProxyModeActiveNote: "This server's agent is running the gateway's TLS proxy.",
  applicationProxyModeOffNote:
    'The agent reports cert_mode=off/files: it is not running a TLS proxy at the moment. The setting is stored and takes effect as soon as it switches to proxy mode.',
  applicationProxyModeUnknownNote:
    'The agent has not reported its cert_mode yet — normal shortly after a gateway restart, or before its first certificate is installed. The setting is stored either way.',
  applicationProxyOutOfScopeNote:
    "This server is not in scope for the HTTPS auto-switch — the gateway runs no TLS proxy here and changes no application scheme. (Certificates → HTTPS auto-switch, or the server's include/exclude setting.)",
  applicationSchemeManagedNote:
    "The gateway sets this field itself: http until the agent's TLS proxy is confirmed, https afterwards.",
  applicationProxyOwnTLSWarning: (domain: string) =>
    `The gateway verifies your certificate against the system trust store and the internal CA, and expects it to be valid for ${domain}.`,
  applicationProxyPortExcluded:
    'TLS proxy port: none — this application is excluded from the proxy.',
  applicationProxyPort: (port: number) => `TLS proxy port: ${port} (assigned by the gateway).`,
  applicationProxyPortUnassigned:
    'TLS proxy port: not assigned yet — the gateway assigns it the next time the agent fetches its routes (up to 15 min over POST, up to 6 h over WebSocket).',
  mappingGatewayName: 'Gateway model name',
  mappingAppName: 'Application model name',
  mappingAppNameReadOnly: 'Edited in the runtime specification (${MODEL}).',
  tableEndpoint: 'Endpoint',
  applicationCreate: 'Create application',
  applicationEdit: 'Edit',
  applicationSave: 'Save',
  applicationCancel: 'Cancel',
  applicationDelete: 'Delete',
  applicationManage: 'Applications',
  applicationDeleteConfirm: 'Delete this application?',
  mappingCreate: 'Create mapping',
  mappingEditTitle: 'Edit mapping',
  mappingEdit: 'Edit',
  mappingSave: 'Save',
  mappingCancel: 'Cancel',
  mappingDelete: 'Delete',
  mappingManage: 'Model mappings',
  mappingDeleteConfirm: 'Delete this mapping?',
  mappingMetricsSection: 'Performance metrics',
  mappingMetricsHint:
    'Optional. 0 = unknown. Later benchmarks fill these automatically unless locked.',
  mappingContextSize: 'Context size',
  mappingEnergyWhPerToken: 'Energy (Wh/token)',
  mappingGenTokensPerSecond: 'Tokens/s (generation)',
  mappingPromptTokensPerSecond: 'Tokens/s (prompt)',
  mappingLoadTimeMs: 'Load time (ms)',
  mappingIsMtp: 'MTP model',
  mappingVisionCapable: 'Vision model',
  mappingCapabilityUnknown: 'Unknown',
  mappingCapabilityYes: 'Yes',
  mappingCapabilityNo: 'No',
  // Task 6 (2026-09-10): task 1 deleted the scorer's flat MTP bonus, so this
  // hint must no longer claim any effect on server selection. The chip is
  // display and operator-seed only now (see legacyMTPCapabilityRow, backend).
  mappingIsMtpUnknownHint:
    'Unknown = no verdict on file. MTP is never re-detected — nothing probes it on an existing mapping. This chip is informational only: it never affects server selection.',
  mappingVisionCapableUnknownHint:
    'Unknown = no verdict on file. Vision is re-detected on its own only when the upstream really is a llama.cpp /props document (within seconds, or one health tick of about 30 s); for a router, vLLM or Ollama upstream it stays undetermined until someone sets it.',
  mappingImageCapable: 'Image generation',
  mappingImageCapableUnknownHint:
    'Unknown: whether this mapping generates images is not on file. It is detected automatically in three cases: for a stable-diffusion.cpp application the gateway reaches directly (on the next health tick, about 30 s), for a stable-diffusion.cpp model the server agent launches (agent 0.7.4 or newer), once it has run, and for an Ollama model the server agent launches, once Ollama declares its "image" capability for that model (then only ever as Yes). A launch spec that has never run has no verdict yet, and an image request does not start it: tick "Pinned (never stop)" on it, start it once, or set this to Yes. Anywhere else, set it to Yes to enable image generation for this model.',
  // Image editing is NOT a detected trait: the gateway derives it from image
  // generation (image generation is Yes and this control is not No). So there
  // are only two choices -- Unknown (= derived) and No (the operator's
  // exception); a Yes would change nothing.
  mappingImageEdit: 'Image editing',
  mappingImageEditUnknownHint:
    'Unknown = derived from image generation: a model that generates images also accepts image edits (/v1/images/edits). Set it to No for a mapping that should not serve image edits, for example an upstream without /v1/images/edits. Image generation is unaffected. There is no Yes, because the gateway already derives it.',
  // Speech synthesis and transcription are detected traits like image
  // generation: a No belongs to the probe writer alone and is never offered
  // here. A model the server agent launches gets its verdict from the agent's
  // own probe of the child's /v1/models since server-agent 0.9.1, so Yes is the
  // operator's override and the fallback for an older agent or an unlisted model.
  mappingSpeechCapable: 'Speech synthesis',
  mappingSpeechCapableUnknownHint:
    'Unknown: whether this mapping synthesises speech is not on file. It is detected automatically from the "task" field of the audio.cpp server\'s /v1/models: by the gateway on the next health check for a static server it reaches directly, and by the server agent (version 0.9.1 or later) for a model it launches. Where that has not produced a verdict yet, for example with an older agent or a model the listing does not name, set it to Yes to enable speech synthesis. A Yes set here takes precedence over the automatic detection.',
  // The speech and transcription refinements: audio.cpp sets them itself from
  // the mode and task of /v1/models, and a No is reserved for that probe. Any
  // other engine (sglang_omni has no probe) needs the manual Yes.
  mappingSpeechStreaming: 'Streamed speech',
  mappingSpeechStreamingUnknownHint:
    'Unknown: a speech request with stream=true is answered with one buffered response. For audio.cpp the gateway or the server agent sets this itself from the "mode" field of /v1/models ("streaming"). Other engines such as sglang_omni are not probed: set it to Yes there so the gateway relays the speech as a stream.',
  mappingSpeechClone: 'Requires a reference voice (clone)',
  mappingSpeechCloneHint:
    'Yes marks a model that synthesises speech only in a reference voice sent with the request. It does NOT enable voice cloning: it hides the model from the portal chat\'s speech model picker, because a chat request cannot send a reference voice (unless the gateway has found preset voices for the model). For audio.cpp it is set automatically from the "task" field of /v1/models ("clon"); set it to Yes only for another engine\'s model that requires a reference voice.',
  mappingSpeechVoiceDesign: 'Voice design (voice description)',
  mappingSpeechVoiceDesignHint:
    'Yes marks a model that accepts a natural-language voice description (voice design): the portal chat\'s speech composer then offers a "Voice description" field and sends its text to the model as "instructions". No engine probe sets this; it is needed for engines without a capability probe such as sglang_omni, for example Ming-3.0-tts-0.5B with voice-design support.',
  mappingTranscriptionStreaming: 'Streamed transcription',
  mappingTranscriptionStreamingUnknownHint:
    'Unknown: a transcription request with stream=true is answered with one buffered response. For audio.cpp the gateway or the server agent sets this itself from the "mode" field of /v1/models ("streaming"). Other engines such as sglang_omni are not probed: set it to Yes there so the gateway relays the transcript as a stream.',
  mappingDecisionCapable: 'Decisions (System One)',
  mappingDecisionCapableUnknownHint:
    'Unknown: whether this mapping serves System One decisions is not on file. The decision-model probe detects it automatically. Where it has not produced a verdict yet, set it to Yes to enable POST /v1/systemone for this model. A Yes set here takes precedence over the automatic detection.',
  mappingDecisionOpenaiCapable: 'Decisions (OpenAI Decisions)',
  mappingDecisionOpenaiCapableUnknownHint:
    "Unknown: whether this mapping's upstream answers OpenAI Decisions natively is not on file. The decision-model probe detects it automatically. Where it has not produced a verdict yet, set it to Yes to pass POST /v1/decisions through for this model. A Yes set here takes precedence over the automatic detection.",
  mappingTranscriptionCapable: 'Transcription',
  mappingTranscriptionCapableUnknownHint:
    'Unknown: whether this mapping transcribes audio is not on file. It is detected automatically from the "task" field of the audio.cpp server\'s /v1/models ("asr" means transcription): by the gateway on the next health check for a static server it reaches directly, and by the server agent (version 0.9.1 or later) for a model it launches. Where that has not produced a verdict yet, for example with an older agent or a model the listing does not name, set it to Yes to enable transcription. A Yes set here takes precedence over the automatic detection.',
  // Embedding and reranker are not detected traits: nothing in the gateway
  // probes either one and neither pair is reserved, so both controls offer all
  // three states like vision and the operator's verdict is the only source.
  // They set the model's ROLE (a vector encoder / a reranker rather than a text
  // generator), see DeriveRole in the backend.
  mappingEmbeddingCapable: 'Embedding model',
  mappingEmbeddingCapableUnknownHint:
    'Unknown = no verdict on file. The gateway does not detect embedding models itself; it is set automatically only for an Ollama model the server agent launches and for which Ollama declares the "embedding" capability. Anywhere else, set it to Yes to mark the model as an embedding model (a vector encoder, not a text generator). The gateway derives the model\'s role from it.',
  mappingRerankCapable: 'Reranker model',
  mappingRerankCapableUnknownHint:
    "Unknown = no verdict on file. The gateway does not detect reranker models; only an operator marks them. Set it to Yes to mark the model as a reranker (it scores query/document pairs, it does not generate text). The gateway derives the model's role from it.",
  mappingRealtimeCapable: 'Realtime (WebSocket)',
  mappingRealtimeCapableUnknownHint:
    'Unknown = no verdict on file. Nothing detects realtime models; /v1/realtime routes a model only when this is Yes, on an sglang_omni server started with --enable-realtime whose agent is 0.20.0 or later.',
  mappingReasoning: 'Reasoning levels',
  mappingReasoningModeAuto: 'automatic',
  mappingReasoningModeLevels: 'set levels',
  mappingReasoningModeNone: 'no reasoning',
  mappingReasoningLevels: 'Offered levels',
  mappingReasoningDefault: 'Default level',
  mappingReasoningDefaultUnset: 'Template default (not set)',
  mappingReasoningDefaultHint: 'Sent when a client requests no level.',
  mappingReasoningLevelsRequired: 'Select at least one level.',
  mappingReasoningOffOnly: '“Off” must not be the only reasoning level.',
  mappingReasoningSourceProbed: (date: string) =>
    `detected automatically (llama.cpp) · detected on ${date}`,
  mappingReasoningSourceManual: 'manual',
  mappingReasoningSourceBuiltin: 'Strata default',
  mappingReasoningUnknownHint:
    'Nothing detected yet: recent llama.cpp builds report their levels in /props, older backends and vLLM do not. Behind llama-swap or an agent router a model is checked only while it is loaded; a model that was never loaded stays undetected. Without levels the gateway forwards no requested reasoning level; set them here in that case.',
  mappingReasoningDetected: (levels: string) => `Detected levels: ${levels}`,
  mappingReasoningDetectedNone: 'Detected levels: none',
  mappingReasoningBuiltinLevels: (levels: string) =>
    `Levels documented by Strata: ${levels}. Without a requested level Strata decides.`,
  mappingReasoningDefaultMark: (label: string) => `${label} (default)`,
  reasoningLevelOff: 'Off',
  reasoningLevelMinimal: 'Minimal',
  reasoningLevelLow: 'Low',
  reasoningLevelMedium: 'Medium',
  reasoningLevelHigh: 'High',
  reasoningLevelXhigh: 'Very high',
  reasoningLevelMax: 'Maximum',
  mappingMetricsLocked: 'Metrics locked',
  mappingMaxConcurrency: 'Max concurrency',
  mappingRecommendedConcurrency: 'Recommended concurrency',
  mappingGenTpsAtCapacity: 'Tokens/s (max capacity)',
  mappingAudioMetricsSection: 'Audio metrics',
  mappingAudioMetricsHint:
    'Optional. For × real time and the time to first output, empty or 0 means "not measured". The audio measurement (Speed, Capacity, Both) fills these in unless the metrics are locked. The real-time concurrency holds only together with its limit and is then required: with Performance it is a measured ceiling, and 0 means "not real-time" (even one stream alone is too slow); with Resources or Cap reached it is a lower bound, and 0 means "≥ 0". "Unknown" clears both.',
  mappingAudioRateX: '× real time (one stream)',
  mappingAudioTtfaMs: 'Time to first output (ms)',
  mappingAudioRealtimeConcurrency: 'Real-time concurrency',
  mappingAudioRealtimeConcurrencyRequired: (limit: AudioConcurrencyLimit | '') =>
    audioCountRequiredEn(limit),
  mappingAudioConcurrencyLimit: 'Limited by',
  mappingAudioConcurrencyLimitUnknown: audioLimitEn(''),
  mappingAudioConcurrencyLimitPerformance: audioLimitEn('performance'),
  mappingAudioConcurrencyLimitResources: audioLimitEn('resources'),
  mappingAudioConcurrencyLimitCap: audioLimitEn('cap'),
  mappingProbeContext: 'Determine context size',
  mappingProbeContextRunning: 'Determining…',
  mappingProbeContextFailed: 'Could not determine context size',
  mappingContextProbePending:
    'Determining the context size is taking longer than expected; run it again once the server is free.',
  mappingProbeContextImagesOnly:
    'Not available: this model only generates images (its API flavors name openai_images but neither openai nor anthropic). The context size is determined with a chat prompt, which an image model does not answer.',
  mappingProbeContextDecisionsOnly:
    'Not available: this model only serves decisions (its API flavors name decisions but neither openai nor anthropic). The context size is determined with a chat prompt, which a decisions-only model does not answer.',
  mappingProbeContextAudioOnly:
    'Not available: this model only serves audio (its API flavors name openai_audio but neither openai nor anthropic). The context size is determined with a chat prompt, which an audio-only model does not answer.',
  runtimeAdmin: 'Agent-managed runtime',
  runtimeSpecs: 'Runtime specs',
  runtimeSpecEdit: 'Edit runtime spec',
  runtimeSpecBinary: 'Binary path',
  // RuntimeSpec Type: the explicit backend kind ('' = Auto, detect from the
  // binary path), plus the two path overrides. The three read-only echoes
  // right below show what the agent actually resolves this to -- including
  // in Auto mode.
  runtimeSpecType: 'Type',
  runtimeSpecTypeAuto: 'Auto (detect from binary path)',
  runtimeSpecTypeVllm: 'vLLM',
  runtimeSpecTypeLlamaCpp: 'llama.cpp',
  runtimeSpecTypeTgi: 'TGI',
  runtimeSpecTypeOllama: 'Ollama',
  runtimeSpecTypeStableDiffusionCpp: 'stable-diffusion.cpp',
  runtimeSpecTypeVllmSr: 'vLLM Semantic Router',
  runtimeSpecTypeSglang: 'SGLang',
  runtimeSpecTypeSglangOmni: 'sglang-omni',
  runtimeSpecTypeStrata: 'Strata',
  runtimeSpecTypeAudioCpp: 'audio.cpp',
  runtimeSpecTypeCustom: 'Custom',
  runtimeSpecMetricsPath: 'Metrics path (override)',
  runtimeSpecMetricsPathHelp: "Empty = use the detected/selected type's default path.",
  runtimeSpecContextProbePath: 'Context probe path (override)',
  runtimeSpecContextProbePathHelp: "Empty = use the detected/selected type's default path.",
  runtimeSpecEffectiveType: 'Effective type',
  runtimeSpecResolvedMetricsPath: 'Resolved metrics path',
  runtimeSpecResolvedContextProbePath: 'Resolved context probe path',
  runtimeSpecArgs: 'Arguments',
  runtimeSpecEnv: 'Environment variables',
  runtimeSpecWorkDir: 'Working directory',
  runtimeSpecGpus: 'GPUs',
  runtimeSpecVram: 'VRAM (MB)',
  runtimeSpecVramTotal: 'VRAM total',
  runtimeSpecRam: 'RAM',
  runtimeSpecIdleTimeout: 'Idle timeout (s)',
  runtimeSpecStartupTimeout: 'Startup timeout (s)',
  runtimeSpecPinned: 'Pinned (never stop)',
  runtimeSpecEnabled: 'Enabled',
  runtimeSpecReplicable: 'Multiple instances',
  runtimeSpecReplicableHint:
    'When every running instance is busy, the agent starts another one – only into free resources, never by evicting another model. Each instance listens on its own port, so the listen port must be 0. "Pinned" keeps instance 0 up.',
  runtimeSpecMinInstances: 'Minimum instances',
  runtimeSpecMaxInstances: 'Maximum instances',
  runtimeSpecMaxInstancesUnlimited:
    "Empty = unlimited: instances are added while free resources and the server's process limit allow.",
  runtimeSpecInstanceParallelism: 'Parallel requests per instance',
  runtimeSpecMinExceedsRealtime:
    'The minimum is above the real-time concurrency measured for this model: with that many instances busy at once, at least one no longer keeps up with real time. This is a warning only – the setting stays valid.',
  runtimeSpecMeasuredStartup: (startupMs: number) => measuredStartupEn(startupMs),
  runtimeSpecAutoIdleTimeout: (seconds: number, startupMs: number) =>
    `${measuredStartupEn(startupMs)} · idle timeout in effect: ${
      seconds > 0 ? `${seconds} s` : 'none – never unloaded'
    }`,
  runtimeSpecIdleTimeoutNever: 'never unloaded',
  runtimeSpecIdleTimeoutOverrideHint:
    'With multiple instances on an agent with instance support: 0 = no manual override – the gateway derives the idle timeout from the measured startup time. A value here applies once it is above the automatic one. An agent without instance support keeps 0 as "never unloaded".',
  runtimeCoresidency: 'Co-residency',
  runtimeCoresidencyHint:
    'Choose which model processes may run on the same server at the same time — whichever GPUs they occupy. Anything you leave unset follows the server default.',
  coresidencyModeLabel: 'Default for unset pairs',
  coresidencyModeOptOut: 'Allowed (opt-out)',
  coresidencyModeOptIn: 'Not allowed (opt-in)',
  coresidencyDefaultAllowedHint:
    'Default = allowed: two models may run together unless you explicitly forbid the pair. Your explicit settings are kept when you switch the mode.',
  coresidencyDefaultDeniedHint:
    'Default = not allowed: two models run together only if you explicitly allow the pair. Your explicit settings are kept when you switch the mode.',
  coresidencyVerdictAllow: 'Allowed',
  coresidencyVerdictForbid: 'Forbidden',
  coresidencyVerdictDefaultAllowed: 'Default (allowed)',
  coresidencyVerdictDefaultDenied: 'Default (not allowed)',
  coresidencySearch: 'Search models',
  coresidencyModelList: 'Models',
  coresidencyExceptions: (n: number) => (n === 1 ? '1 explicit setting' : `${n} explicit settings`),
  coresidencyDetailHint:
    'Which models may this one run alongside? A group sets all of its models at once; individual models can deviate from it.',
  coresidencyRoleAsr: 'Speech recognition (ASR)',
  coresidencyRoleTts: 'Speech synthesis (TTS)',
  coresidencyRoleImage: 'Image',
  coresidencyRoleEmbedding: 'Embedding',
  coresidencyRoleReranker: 'Reranker',
  coresidencyRoleChat: 'Chat',
  coresidencyRoleOther: 'Other',
  coresidencyGroupSize: (n: number) => (n === 1 ? '1 model' : `${n} models`),
  coresidencyGroupMixed: 'mixed',
  coresidencyFromGroup: 'from group',
  coresidencyGroupControl: (role: string) => `All models in group ${role}`,
  coresidencyMemberControl: (name: string) => `Co-residency with ${name}`,
  coresidencyGroupToggle: (role: string) => `Expand or collapse group ${role}`,
  coresidencyNeedTwo: 'At least two launch specs are needed to manage co-residency.',
  coresidencyNoMatch: 'No model matches the search.',
  coresidencyResize: 'Resize the model list',
  coresidencySaving:
    'The previous change is still saving — the editor accepts changes again in a moment.',
  coresidencyFileMode:
    'Read-only: the agent manages its processes from its own local file. Co-residency is maintained there, not here.',
  runtimeLimits: 'Runtime limits',
  runtimeLimitsIntro:
    'Set per-GPU VRAM budgets and the maximum number of concurrently running processes for this server.',
  runtimeGpuBudget: 'GPU VRAM budget (MB)',
  runtimeMaxProcesses: 'Max concurrent processes',
  runtimeGpuDriftWarning:
    'The hardware at this GPU index has changed since the budget was created (e.g. a driver update or a hardware swap); the server stays in service regardless.',
  runtimeGpuDriftIconLabel: 'GPU hardware warning',
  runtimeGpuDriftExpected: 'Expected',
  runtimeGpuDriftCurrent: 'Now',
  runtimeLiveStatus: 'Live status',
  // Task 6 (probe-reachability-and-model-status): whether the agent's last
  // per-model /metrics and context probe actually reached the server -- so an
  // operator who forgot llama.cpp's --metrics flag sees it instead of
  // silently reading a 0 everywhere. "na" (this runtime type has no such
  // endpoint, e.g. Ollama has no /metrics) is deliberately worded and coloured
  // apart from "unreachable" (a path IS configured but the last probe
  // failed) -- conflating them would make a healthy Ollama model look broken.
  runtimeProbesColumn: 'Probes',
  runtimeProbeMetricsPrefix: 'M',
  runtimeProbeContextPrefix: 'C',
  runtimeProbeStateOk: 'Reachable',
  runtimeProbeStateUnreachable: 'Unreachable',
  runtimeProbeStateNa: 'Not applicable',
  runtimeProbeStateRouter: 'Router mode',
  runtimeProbeTooltipOk: 'The endpoint is reachable and being queried.',
  runtimeProbeTooltipUnreachable:
    "This endpoint is currently not reachable. Check the server's arguments or configured endpoint (e.g. llama.cpp's --metrics).",
  runtimeProbeTooltipNa: 'This runtime type has no such endpoint.',
  runtimeProbeTooltipRouter:
    "This server runs in llama.cpp's multi-model router mode; this endpoint cannot answer for the server as a whole. Per-model values live behind /v1/models.",
  runtimeStateStopped: 'Stopped',
  runtimeStateStarting: 'Starting…',
  runtimeStateRunning: 'Running',
  runtimeStateDraining: 'Draining',
  runtimeStateBackoff: 'Backing off',
  runtimeStateStartFailed: 'Start failed',
  runtimeStateCrashed: 'Crashed',
  runtimeStatePendingVram: 'Pending VRAM',
  runtimeStateNotPermitted: 'Not permitted',
  runtimeLastError: 'Last error',
  runtimeForceStart: 'Force start',
  runtimeForceStop: 'Force stop',
  runtimeClearOverride: 'Clear override',
  // A live-status row's process actions. Start and Stop act once and write
  // nothing; Pin sets the persistent override.
  runtimeStart: 'Start',
  runtimeStop: 'Stop',
  runtimePinRunning: 'Pin as running',
  runtimePinStopped: 'Pin as stopped',
  runtimeStartMore: 'Starts one more instance of this model',
  runtimeStartForceStopped: 'Pinned as stopped: clear the override first',
  runtimeStartMaxInstances: (max: number) =>
    max === 1
      ? 'The one instance this launch spec allows is already in use (running, starting or still shutting down). Wait until it has shut down, or raise its maximum instances.'
      : `All ${max} instances this launch spec allows are already in use (running, starting or still shutting down). Wait until one has shut down, or raise its maximum instances.`,
  runtimeStopProtected:
    'This instance keeps the launch spec up; the agent would start it again at once. Ways out: Clear override, lower the Minimum instances, untick "Pinned", or set the launch spec\'s Admin override to "Force stop".',
  runtimeStopFeatureMissing:
    'This server\'s agent cannot stop a single instance: it lacks the feature "runtime_stop" (agent 0.17.0 and later). Update the agent.',
  runtimeStopHigherDraining:
    'A higher instance of this model is still draining. Instances stop highest first; Stop works here again once it has stopped.',
  runtimeStartFeatureMissing:
    'This server\'s agent cannot start another instance: it lacks the feature "runtime_instances" (agent 0.16.0 and later). Update the agent.',
  runtimeStartedRunning: (target: string) => `"${target}" is running.`,
  runtimeStartedStarting: (target: string) =>
    `"${target}" is starting. The status rows show its progress.`,
  runtimeStopStopping: (target: string) => `"${target}" is stopping.`,
  runtimeStopStopped: (target: string) => `"${target}" is already stopped.`,
  runtimeManagedLocally: 'Managed locally by the agent (file mode)',
  runtimeManagedOnlyBanner: 'This server only accepts agent-managed applications.',
  runtimeManagedOnlyCreateBlocked:
    "This server's server_agent application already exists, and exactly one agent runs per server — so there is no further application left to create here. Edit or delete the existing one instead.",
  runtimeIneffectiveSpecs:
    'These runtime specs live in the gateway (the "Runtime specs" tab of this application) and have no effect while the agent manages its processes from its own local file. They are not deleted, and they take effect again as soon as the agent\'s configuration source is switched back to "gateway". While file mode is active they can neither be viewed nor edited here.',
  runtimeTimeoutWarning:
    'The application timeout is shorter than the longest startup timeout among the enabled specs; a cold model start will fail as a result.',
  runtimeBinaryPathOsMismatchWarning:
    'At least one binary path does not match the operating system this server\'s agent reports (for example a Windows path like "C:\\…" on a Linux server, or the reverse). The agent will refuse to launch the process. The path is not blocked — this only reports what the telemetry shows.',
  runtimeFlavorNotOnApplicationWarning:
    'A launch spec lists an API flavor its application does not declare. That flavor has no effect.',
  runtimeTextOnStableDiffusionWarning:
    'A stable-diffusion.cpp launch spec lists a text API flavor (openai or anthropic), or no flavor at all. sd-server has no chat endpoint, so text requests to its model fail.',
  runtimeTextOnVllmSrWarning:
    'A runtime spec for vLLM Semantic Router lists a text API flavor (openai or anthropic). The worker serves POST /v1/systemone only, so text requests to its model fail.',
  runtimeNoAudioOnSglangOmniWarning:
    'The sglang-omni runtime spec lists no openai_audio flavor, so speech and transcription requests are not routed to it.',
  runtimeSpecsIntro: "Manage this application's model-mapping launch configurations.",
  runtimeSpecCreate: 'Create spec',
  runtimeSpecEditAction: 'Edit',
  runtimeSpecDelete: 'Delete spec',
  runtimeSpecDeleteConfirm: 'Really delete this runtime spec? The model mapping itself is kept.',
  runtimeSpecDeleteStateLoading:
    'Deleting is locked while it is not yet known whether this mapping has a runtime spec — the query is still running.',
  runtimeSpecDeleteStateUnknown:
    'Deleting is locked: this mapping\'s runtime spec could not be loaded, so whether one exists is unknown. Use "Edit" to load it again.',
  runtimeMappingTab: 'Model mapping',
  runtimeMappingCreateHint:
    'New models are created on the Runtime specs tab — the mapping and its specification are written together there.',
  runtimeSpecModelSection: 'Model names',
  runtimeSpecGatewayNameReadOnly: 'Edited on the Model mapping tab.',
  runtimeSpecConfigSection: 'Launch configuration',
  runtimeSpecListenPort: 'Listen port',
  runtimeSpecListenPortHelp: '0 = choose a free port automatically',
  runtimeSpecHealthPath: 'Health path',
  runtimeSpecHealthTimeout: 'Health timeout (s)',
  runtimeSpecAdmissionWaitTimeout: 'Admission wait timeout (s)',
  runtimeSpecAdminState: 'Admin override',
  runtimeSpecRamEstimate: 'RAM estimate (MB)',
  runtimeSpecRamEstimateHint:
    'Your estimate of the host RAM this process occupies, in MB. One value for the whole spec, not per GPU. 0 means "unknown", not "needs none". The agent also measures the process\'s actual RAM once it runs; the table shows the larger of the two.',
  runtimeSpecSetVisibleDevices: 'Enforce GPU assignment',
  // The single-word states the table column shows, so an operator reads the
  // enforcement mechanism at a glance: off, or via arguments, or via env var.
  runtimeSpecVisibleDevicesValueOff: 'Off',
  runtimeSpecVisibleDevicesValueArgs: 'Arguments',
  runtimeSpecVisibleDevicesValueEnv: 'Environment variable',
  runtimeSpecSetVisibleDevicesHint:
    "Without this, the GPU rows below are only a declaration: they drive the admission arithmetic and the VRAM measurement, but nothing stops the process from landing on a different card — after which the accounting is wrong and nothing warns. Switched on, the agent sets the variable its detected hardware uses (CUDA_VISIBLE_DEVICES on NVIDIA, ROCR_VISIBLE_DEVICES on AMD; nothing on Apple or a host with no recognised GPU) to exactly these indices. Note that the child then renumbers from 0 — given cards 3 and 4 it sees devices 0 and 1 — so any argument naming a device number (--main-gpu, --tensor-split) refers to that numbering from then on, while the GPU rows here stay in the host's.",
  runtimeSpecVisibleDevicesMode: 'Enforce visibility via',
  runtimeSpecVisibleDevicesModeEnv: 'Environment variable',
  runtimeSpecVisibleDevicesModeArgs: 'Via args or config file',
  runtimeSpecVisibleDevicesModeArgsHint:
    'In this mode the agent sets no visibility variable; the spec itself restricts the cards. Write a device placeholder into the args or into a config file — for llama.cpp ${CUDA_DEVICES}, ${VULKAN_DEVICES} or ${METAL_DEVICES}, depending on your build, or the generic ${DEVICES}, rendered with the device backend of the spec (on a cluster head the RPC devices first); it expands to the selected cards in the chosen order (e.g. CUDA2,CUDA3). For a server that takes its card list itself (such as Strata with "gpu" in its config file), ${HOST_GPU_IDS} and ${HOST_GPU_IDS_MAIN_LAST} (host numbering) count too. At least one of these placeholders must be present. ${FIRST_LOCAL_DEVICE} and ${CUDA_FIRST_DEVICE}/${VULKAN_FIRST_DEVICE}/${METAL_FIRST_DEVICE} name only the first device (for -mmdev) and do not count here.',
  // Runtime-Spec API Token: the MODE controls only -- the header-source
  // select + inherited-header display is below.
  runtimeSpecApiTokenMode: 'API token mode',
  runtimeSpecApiTokenModeApp: 'Use the app token',
  runtimeSpecApiTokenModeSet: 'Operator sets',
  runtimeSpecApiTokenModeRandom: 'Random (gateway-generated)',
  runtimeSpecApiTokenModeOff: 'Off',
  runtimeSpecApiTokenAppUnsetHint:
    'The application has no API token stored — authentication is off for this mapping (same as for the application itself).',
  runtimeSpecApiTokenLabel: 'API token',
  runtimeSpecApiTokenNote: 'Leave blank to keep the stored token. "Clear token" empties it.',
  runtimeSpecApiTokenSetPlaceholder: 'set',
  runtimeSpecApiTokenClear: 'Clear token',
  runtimeSpecApiTokenSetIndicator: 'Token: set',
  runtimeSpecApiTokenUnsetIndicator: 'Token: not set',
  runtimeSpecApiTokenRandomHint:
    'The gateway generates and manages this token itself; the value is never shown anywhere and can only be rotated, never read back.',
  runtimeSpecApiTokenRotate: 'Regenerate (rotate)',
  runtimeSpecApiTokenRotatePending: 'Will be regenerated on save',
  // Runtime-Spec API Token header source: which header carries the token
  // from the mode block above.
  runtimeSpecApiTokenHeaderSource: 'Header source',
  runtimeSpecApiTokenHeaderSourceApp: 'Inherit from the application',
  runtimeSpecApiTokenHeaderSourceCustom: 'Custom header',
  runtimeSpecApiTokenHeaderInheritedLabel: 'Inherited header',
  runtimeSpecApiTokenHeaderDefault: 'Authorization: Bearer (default)',
  runtimeSpecApiTokenHeaderLabel: 'Header name',
  runtimeSpecApiTokenHeaderHelp:
    'Empty = Authorization: Bearer; otherwise the header name (e.g. x-api-key).',
  runtimeSpecApiTokenHeaderMismatchWarning:
    'A custom header must match exactly what the backend expects — against a backend that only accepts "Authorization: Bearer", this mapping is otherwise left effectively unauthenticated.',
  // Runtime-Spec API Token operator guidance: the per-backend variable
  // table + the Args-leak warning + the structural unsupported-backend
  // note. Shown whenever the mode is not 'off'.
  runtimeSpecApiTokenBackendHint:
    'Reference the token in the model server configuration as "${API_TOKEN}" — preferably in Env, alternatively in Args (see table):',
  runtimeSpecApiTokenTableBackend: 'Backend',
  runtimeSpecApiTokenTableEnv: 'Env',
  runtimeSpecApiTokenTableArgs: 'Args',
  runtimeSpecApiTokenTableClient: 'Client header',
  runtimeSpecApiTokenArgsReadableMark: '⚠ readable',
  runtimeSpecApiTokenRowVllmBackend: 'vLLM',
  runtimeSpecApiTokenRowVllmEnv: 'VLLM_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowVllmArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowVllmClient: 'Authorization: Bearer',
  runtimeSpecApiTokenRowLlamaCppBackend: 'llama.cpp (`llama-server`)',
  runtimeSpecApiTokenRowLlamaCppEnv: 'LLAMA_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowLlamaCppArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowLlamaCppClient: 'Authorization: Bearer (or X-Api-Key)',
  runtimeSpecApiTokenRowTgiBackend: 'TGI (HF)',
  runtimeSpecApiTokenRowTgiEnv: 'API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowTgiArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowTgiClient: 'Authorization: Bearer',
  runtimeSpecApiTokenRowStrataBackend: 'Strata (`strata serve`)',
  runtimeSpecApiTokenRowStrataEnv: 'STRATA_API_KEY=${API_TOKEN}',
  runtimeSpecApiTokenRowStrataArgs: '--api-key ${API_TOKEN}',
  runtimeSpecApiTokenRowStrataClient: 'Authorization: Bearer (or x-api-key)',
  runtimeSpecApiTokenArgsLeakWarning:
    "This puts the token in plaintext in the process listing (ps aux, /proc/<pid>/cmdline) and possibly in the model server's own startup logs — use the environment variable (Env) instead.",
  runtimeSpecApiTokenBackendBanner:
    'Not every model server enforces an incoming token: Ollama has no native authentication, LM Studio only a GUI toggle, llama-swap only "apiKeys" in its YAML. For these backends this token secures nothing — make sure your model server actually checks the token.',
  runtimeSpecApiTokenBackendBannerOllamaHint:
    'This spec looks like it launches Ollama (based on the binary path) — see the note above.',
  runtimeSpecApiTokenBackendBannerLlamaSwapHint:
    'This spec looks like it launches llama-swap (based on the binary path) — see the note above.',
  runtimeSpecVramMeasured: 'Measured VRAM (agent-reported)',
  runtimeSpecRamMeasured: 'Measured RAM (agent-reported)',
  runtimeSpecVramBenchmark: 'Benchmark measurement (MB)',
  runtimeSpecVramApply: 'Apply',
  runtimeSpecVramApplyHint:
    'Apply only fills this row VRAM (MB) field; the number is saved when you press Save. Three numbers with three meanings: your estimate (editable, yours), the agent measurement (read-only, the agent owns it) and the benchmark measurement (read-only, the run owns it).',
  runtimeSpecVramBenchmarkFrom: 'Measured',
  runtimeSpecVramBenchmarkSourceDelta: 'Delta before/after the load',
  runtimeSpecVramBenchmarkSourceMeasured: 'Agent per-process measurement taken during the run',
  runtimeSpecVramCardVerifiedUuid: 'Card confirmed as the same one, by UUID.',
  runtimeSpecVramCardVerifiedNameTotal:
    'Card confirmed by name and total size only: two identical cards are indistinguishable that way.',
  runtimeSpecVramCardUnverifiable:
    'Cannot verify that this is still the same card: the run recorded no identifier, or this server has reported no hardware for this index right now. The number belongs to the GPU index — not to a proven card.',
  runtimeSpecVramCardDrift:
    'The card at this GPU index is not the one that was measured: the numbering has changed since (a driver update or a hardware swap). The number is therefore not offered — measure again.',
  runtimeSpecGpuIndex: 'GPU index',
  runtimeSpecGpuPick: 'Reported GPU',
  runtimeSpecGpuPickPlaceholder: 'Select a card …',
  runtimeSpecGpuNoTelemetry:
    'This server has not reported any GPUs yet — enter the GPU index by hand.',
  runtimeSpecGpuAdd: 'Add GPU',
  runtimeSpecGpuRemove: 'Remove',
  runtimeSpecAgentTooOldArgs:
    'The connected agent cannot expand the device placeholder (needs version 0.4.0 or newer) — the process would fail to start.',
  runtimeSpecAgentTooOldOrder:
    'The chosen GPU order is ignored until the agent is updated to version 0.4.0 or newer.',
  runtimeSpecMetalNonMacos:
    '${METAL_DEVICES} only works on a macOS host; the connected agent runs on a different operating system.',
  runtimeSpecEnvHint:
    "Don't put secrets in directly – resolve them from the agent's own environment with ${AGENT_ENV:NAME}; ${PORT} is replaced with the assigned port and ${MODEL} with this mapping's application model name. ${DEVICES}, ${FIRST_LOCAL_DEVICE} and ${CUDA_FIRST_DEVICE}/${VULKAN_FIRST_DEVICE}/${METAL_FIRST_DEVICE} name the GPU rows as device names; ${RPC_SERVERS} and ${RPC_DEVICES} exist only on a cluster head. ${HOST_GPU_IDS_MAIN_LAST} lists the host's card numbers in declared order, with the first declared card (the main card) moved last. Placeholders work in args too. PATH, HOME, USERPROFILE, LOCALAPPDATA, SYSTEMROOT, WINDIR, and ${AGENT_ENV:OP_AGENT_*} are reserved.",
  runtimeSpecEnvReserved:
    'PATH, HOME, USERPROFILE, LOCALAPPDATA, SYSTEMROOT, WINDIR (in any capitalisation), and references to ${AGENT_ENV:OP_AGENT_*} are reserved and cannot be used here.',
  runtimeSpecPlaceholderInvalid:
    'Invalid placeholder (likely meant to be ${PORT} or ${AGENT_ENV:NAME})',
  runtimeSpecConfigFiles: 'Config files',
  runtimeSpecConfigFilesHint:
    'Before every start the agent writes these files into a directory of its own for this spec; ${CONFIG_DIR} gives the path to it (in args, env and file content). ${PORT} and ${MODEL} are replaced in the content too. Do not put secrets in — the files sit unencrypted on the target machine; ${API_TOKEN} and ${AGENT_ENV:NAME} are not allowed here. At most 16 files of 64 KiB each.',
  runtimeSpecConfigFileName: 'File name',
  runtimeSpecConfigFileNamePlaceholder: 'e.g. models.ini',
  runtimeSpecConfigFileContent: 'Content',
  runtimeSpecConfigFileAdd: 'Add file',
  runtimeSpecConfigFileRemove: 'Remove file',
  strataImportOpen: 'Import run config',
  strataImportHint:
    'Paste the JSON file `strata launch` wrote (%LOCALAPPDATA%\\Strata\\launch\\<name>.json). It becomes the config file strata.json; the GPU order, startup timeout and model name are proposed.',
  strataImportLabel: 'Run config (JSON)',
  strataImportApply: 'Import',
  strataImportCancel: 'Cancel',
  strataImportErrorInvalidJson: 'This is not a valid JSON object.',
  strataImportErrorMissingExe: 'The "exe" field is missing.',
  strataImportErrorMissingArgs: 'The "args" field is missing or not a list.',
  strataImportWarnLayerSplit: 'layer_split is positional: reordering the GPUs changes its meaning.',
  strataImportWarnApiKey:
    'api_key was not imported: the key belongs in the spec token, not in the file.',
  strataImportWarnLogFilesCapped:
    'More than 4 replicas: only the logs of the first 4 were declared as log files.',
  strataImportWarnEngineLogNeedsAgent:
    'This server\'s agent does not report "runtime_log_files": "log" stays as in the run config and no log file is declared. The engine log can be shown once the agent is version 0.26.0 or newer; repeat the import then.',
  strataImportDone: 'Imported: strata.json, the GPU order and the startup timeout were set.',
  strataImportTooLarge: 'The imported file exceeds the 64 KiB limit.',
  strataImportNoFreeSlot: 'There is no room for another config file (maximum 16).',
  runtimeSpecConfigFileNameBlank: 'The file name is missing.',
  runtimeSpecConfigFileNameInvalid: String.raw`The name must be a single file name: no path separators (/ \), no "." or "..", no colon, no control characters.`,
  runtimeSpecConfigFileNameDuplicate:
    'File names must be unique; upper and lower case are not told apart.',
  runtimeSpecConfigFileTooLarge: 'The file is larger than 64 KiB.',
  runtimeSpecConfigFileSecretPlaceholder:
    'The content must not contain ${API_TOKEN} or ${AGENT_ENV:…} — the file is written unencrypted. Pass secrets through env or args.',
  runtimeSpecAgentNoConfigFiles:
    'The connected agent does not report "runtime_config_files" (needs version 0.10.0 or newer): it does not write these files, and ${CONFIG_DIR} is not expanded.',
  runtimeSpecLogFiles: 'Log files',
  runtimeSpecLogFilesHint:
    "The agent tails these files and shows each as its own tab in the log dialog. The path starts with ${CONFIG_DIR}/… (this spec's directory; in config files ${CONFIG_DIR} is written with / on Windows) or is absolute; outside ${CONFIG_DIR} the agent must allow the directory locally. The non-secret placeholders such as ${PORT} and ${MODEL} are allowed; ${API_TOKEN} and ${AGENT_ENV:NAME} are not. At most 4 files.",
  runtimeSpecLogFileName: 'Log stream name',
  runtimeSpecLogFileNamePlaceholder: 'e.g. server',
  runtimeSpecLogFilePath: 'Log file path',
  runtimeSpecLogFilePathPlaceholder: 'e.g. ${CONFIG_DIR}/server.log',
  runtimeSpecLogFileAdd: 'Add log file',
  runtimeSpecLogFileRemove: 'Remove log file',
  runtimeSpecLogFileNameBlank: 'The name is missing.',
  runtimeSpecLogFileNameInvalid:
    'The name must be 1 to 32 characters: letters, digits, ".", "_" and "-".',
  runtimeSpecLogFileNameReserved: '"process" is reserved for the process output.',
  runtimeSpecLogFileNameDuplicate:
    'Names must be unique; upper and lower case are not distinguished.',
  runtimeSpecLogFilePathBlank: 'The path is missing.',
  runtimeSpecLogFilePathTooLong: 'The path is longer than 1024 bytes.',
  runtimeSpecLogFilePathControl: 'The path must not contain control characters.',
  runtimeSpecLogFilePathSecret:
    'The path must not contain ${API_TOKEN} or ${AGENT_ENV:…} — it is sent and shown unencrypted.',
  runtimeSpecLogFilePathNotAbsolute:
    'The path must be absolute or start with ${CONFIG_DIR} followed by a path separator.',
  runtimeSpecLogFilePathIsConfigFile:
    "The path is one of this spec's config files in ${CONFIG_DIR}: the agent removes a log file there before the start and would delete the config file. Choose another file name.",
  runtimeSpecAgentNoLogFiles:
    'The connected agent does not report "runtime_log_files" (needs version 0.26.0 or newer): it does not tail these log files. Saving still works.',
  runtimeSpecArgsHint:
    'One argument per line — spaces separate nothing here. A flag and its value are two lines; a path containing spaces stays one. Do not hard-code the port: with listen port 0 the agent assigns it and ${PORT} fills it in.',
  runtimeSpecArgsExample: '--port\n${PORT}\n-m\nC:\\Program Files\\models\\Qwen3-27B-Q4.gguf',
  runtimeSpecArgsExampleSdcpp:
    '--listen-port\n${PORT}\n--diffusion-model\n/srv/models/flux1-dev.safetensors\n--vae\n/srv/models/ae.safetensors\n--clip_l\n/srv/models/clip_l.safetensors\n--t5xxl\n/srv/models/t5xxl_fp16.safetensors',
  runtimeSpecTypeStableDiffusionCppNote:
    'sd-server listens on --listen-port (default 1234), not --port. Weights are literal file paths — ${MODEL} is a model name, not a path. Its health path defaults to /v1/models, because the server answers /health with 404. Under "API flavors", tick only "openai_images (image generation)" here, with openai and anthropic unticked; the parent server_agent application needs "openai_images (image generation)" ticked too.',
  runtimeSpecTypeAudioCppNote:
    'audiocpp_server serves speech synthesis only. Under "API flavors", tick only "openai_audio (speech synthesis)" here, with openai and anthropic unticked; the parent server_agent application needs "openai_audio (speech synthesis)" ticked too.',
  runtimeSpecTypeVllmSrNote:
    'vllm-srun launches vLLM Semantic Router as a worker. Launch template: serve ${MODEL} --device cuda:0 --host 127.0.0.1 --port ${PORT} (device 0, because the GPU is remapped by the visible devices). Install vllm-srun from a checkout of the pinned commit (vllm-project/semantic-router@4ec449f358ce7805228fb341bdc55ea5211707fd) (pip install ./src/model-runtime) and add its venv to runtime_allow_binary_dirs. The first start downloads the model, so raise the startup timeout. The worker has no authentication and must stay on loopback. The portal warns when the worker reports an api_version with a major other than the supported one. Under "API flavors", tick only "decisions" here; the parent server_agent application needs "decisions" ticked too. Decisions passthrough is not offered.',
  runtimeSpecTypeSglangNote:
    "SGLang serves chat over /v1/chat/completions. Launch template: serve ${MODEL} --host 127.0.0.1 --port ${PORT} --enable-metrics. Set --mem-fraction-static when the card is shared, because the automatic default takes most of it. With --api-key, /health and /metrics stay open, but /v1/models then needs the key, so the context probe reads nothing. The gateway accepts chat images only as data:, http:// or https:// URLs and refuses a path on the model host. While Codex (Responses API) or Claude Code (Anthropic Messages) is set to Pass-through, the gateway does not check those requests (/v1/responses, /v1/messages); with Translate the check covers them too. On Windows, run it in the WSL execution mode. For a wheel-only install (a uv venv without the CUDA toolkit), set CUDA_HOME=<venv>/lib/python3.12/site-packages/nvidia/cu13 and LIBRARY_PATH=/usr/lib/wsl/lib in env, install build-essential and ninja-build in the distro (PATH is reserved, so the venv's ninja is not found) and apply the CUDA fixes from sgl-project/sglang#49209. No shell expands env values: use absolute paths.",
  runtimeSpecTypeSglangOmniNote:
    'sglang-omni serves chat, speech and transcription. Launch template: serve --model-path ${MODEL} --model-name ${MODEL} --host 127.0.0.1 --port ${PORT}. Keep --host 127.0.0.1: sglang-omni authenticates nothing and listens on 0.0.0.0 by default. Speech and transcription need manual capability verdicts, and the parent server_agent application needs "openai_audio (speech synthesis)" ticked too. Voice references and chat images are accepted only inline, as data: URLs, and an image edit only with an uploaded source file. The gateway does not relay chat audio (input_audio, modalities/audio): only text and inline images reach sglang-omni chat. For /v1/realtime, add --enable-realtime and set the realtime capability verdict to yes. On Windows, run it in the WSL execution mode. For a wheel-only install (a uv venv without the CUDA toolkit), set CUDA_HOME=<venv>/lib/python3.12/site-packages/nvidia/cu13 and LIBRARY_PATH=/usr/lib/wsl/lib in env, install build-essential and ninja-build in the distro (PATH is reserved, so the venv\'s ninja is not found) and apply the CUDA fixes from sgl-project/sglang#49209. No shell expands env values: use absolute paths.',
  runtimeSpecTypeStrataNote:
    'Strata (`strata serve`) serves chat over the OpenAI and the Anthropic API. On a new spec, choosing this type fills in the launch template: serve --config ${CONFIG_DIR}/strata.json --host 127.0.0.1 --port ${PORT} --output jsonl --shutdown-timeout 3, with STRATA_API_KEY=${API_TOKEN} in env. Keep --host 127.0.0.1: the agent reaches the server on loopback. As the binary, enter the absolute path of strata.cmd (C:\\Users\\<user>\\AppData\\Local\\Strata\\terminal\\current\\bin\\strata.cmd) and add it to runtime_allowed_binaries on the agent. Put the run config into the config file strata.json, without api_key: the key comes from env. The import writes the card list into strata.json as "gpu": "${HOST_GPU_IDS_MAIN_LAST}" (strata serve has no --gpu flag). Leave the visible devices off: gpu takes the host\'s card numbers, the main card last. The startup timeout is 960 s, above Strata\'s own engine wait of 900 s; set the parent server_agent application\'s timeout to at least 960000 ms, or the portal warns that a cold start is cut short. The gateway accepts chat images only as data:, http:// or https:// URLs.',
  runtimeSpecArgsCommandLine:
    'This line holds several flags, so it looks like a whole command line. Here every line is exactly one argument — pasted like this the lot is handed over as a single argument and the program rejects it. Split it into one line per flag and one per value',
  runtimeSpecArgsHardcodedPort:
    'The listen port is 0, so the agent assigns the port itself and probes exactly that one. A hard-coded port leaves the process listening somewhere else, the health check fails, and the start is recorded as failed. Use ${PORT} instead of the number — or set the listen port above to this value',
  runtimeSpecArgsEdgeWhitespace:
    'These lines start or end with a space. The field cannot show it, but the value carries it: a file name then ends in a space, the file is not found, and the message reads exactly as if it were missing. If the space is deliberate, leave it — otherwise remove it. Marked below with · (space) and → (tab):',
  runtimeSpecArgsBlankLine:
    'These lines are nothing but whitespace. They are not skipped — each is handed over verbatim as an argument made of spaces. If that is deliberate, leave it — otherwise empty the line or delete it. Marked below with · (space) and → (tab):',
  runtimeSpecPartialFailure: 'The model mapping was saved, but the spec could not be saved',
  runtimeSpecFlavorsRequired:
    'Select at least one API flavor. With none selected, the launch spec would be saved as openai + anthropic.',
  runtimeSpecFlavorsNotOnApplicationHint:
    'At least one ticked API flavor is not declared by the application. It has no effect for this launch spec while the application lacks it.',
  runtimeSpecTextFlavorsOnStableDiffusionHint:
    'sd-server has no chat endpoint. Tick only "openai_images (image generation)" for a stable-diffusion.cpp launch spec.',
  runtimeAreaPlaceholder: 'This area will be added in a later rollout step.',
  runtimeStatusUnknown: 'Unknown',
  // Task 22: live status, admin overrides, file-mode read-only.
  runtimeStreamConnecting: 'Connecting the live stream…',
  runtimeStreamOpen: 'Live stream connected',
  runtimeStreamOffline: 'Live stream interrupted',
  runtimeStreamError:
    'Live stream interrupted — this view may be stale. Which processes are running right now is unknown.',
  runtimeStatusEmpty: 'The agent currently reports no managed model process.',
  runtimeStatusSince: 'Since',
  runtimeStatusInstance: 'Instance',
  runtimeInstancesSummary: (running: number, min: number, max: number | null) =>
    `${running} running · min ${min} · max ${max ?? '∞'}`,
  runtimeStatusPid: 'PID',
  runtimeStatusPort: 'Port',
  runtimeStatusInFlight: 'In-flight requests',
  runtimeStatusRestarts: 'Restarts',
  runtimeLastErrorAt: 'Time',
  runtimeLastErrorExitCode: 'Exit code',
  runtimeLastErrorFailures: 'Failures',
  runtimeLastErrorStderr: 'stderr (tail)',
  runtimeLastErrorLogFile: (name: string) => `Log file "${name}" (tail)`,
  runtimeRestart: 'Restart',
  // Task 22, fix round 2 (accepted): the hover reason for a greyed-out
  // action. A successful restart leaves the row in exactly this state, so it
  // is the resting state every operator meets, not an edge case.
  runtimeRestartUnavailable:
    'Restart is not possible in this state: no process is running that could be stopped, and the agent would never report "stopped" — the restart would time out and leave the "force stop" override behind. Use "Start" instead.',
  // Restart is also unavailable when this row could restart, but another
  // instance of the same model rests in a state the agent would never report
  // "stopped" from.
  runtimeRestartUnavailableInstance:
    'Restart is not possible right now: another instance of this model is waiting or was refused ("Pending VRAM" or "Not permitted"). It has no process that could be stopped, and the agent would never report it "stopped" — the restart would time out and leave the "force stop" override behind.',
  runtimeRestartStopping: 'Restart: stopping…',
  runtimeRestartClearing: 'Restart: clearing the override…',
  runtimeRestartTimeout:
    'Restart timed out: the process did not report itself stopped within the wait. The "force stop" override is still in effect and has to be cleared by hand.',
  runtimeRestartVanished:
    'Restart aborted: the process is no longer reported (spec deleted?). The "force stop" override was not cleared — check the "Runtime specs" tab and clear it by hand there if the spec still exists.',
  // Task 22, fix round 1.
  runtimeRestartClearTimeout:
    'Restart: clearing the override did not complete within the time limit. "Force stop" may still be in effect — check the "Runtime specs" tab and clear it by hand there.',
  runtimeWriteTimeout:
    'The request did not complete within the time limit. Whether the override was applied is unknown — reload the page to see the current state.',
  runtimeModeUnknown:
    'The runtime mode of this server could not be determined (the request failed). Until it succeeds this screen stays entirely read-only — it is unknown whether changes made here would take effect at all.',
  runtimeModeUnknownShort: 'Unavailable while the runtime mode is unknown.',
  // Task 22b (Batch C, C1): the three remaining resources on this screen had
  // no state of their own for a failed GET -- they said "Loading…" forever.
  // Each message names the CONSEQUENCE, not just the failure: all three writes
  // replace the COMPLETE list.
  runtimeMappingsUnavailable:
    'The model mappings of this application could not be loaded. Until they do, no reported process can be matched to a model and no override actions are available on the "Live status" tab.',
  runtimeCoresidencyUnavailable:
    'The co-residency rules could not be loaded, so the editor stays hidden: an edit writes the complete document (mode and every pair), and computing it from one we could not load would delete pairs that are already saved.',
  runtimeBudgetsUnavailable:
    'The GPU budgets could not be loaded, so the form stays hidden: saving writes the complete budget list, and computing it from a list we could not load would delete budgets that are already saved.',
  runtimeWarningsUnavailable:
    'The advisory notices for this application could not be loaded, so "no notices" is not a statement here.',
  // Task 22b (Batch C, fix round 1, C4/M7): a failed REFRESH is a different
  // fact from a failed first load -- the previously loaded data is still in
  // hand. The texts above claimed nothing was loaded and nothing was possible;
  // in this state both clauses are false.
  runtimeMappingsStale:
    'The model mappings could not be refreshed. What is shown — and what every reported process is matched against — is the last list loaded, which may be out of date.',
  runtimeCoresidencyStale:
    'The co-residency rules could not be refreshed, so the editor stays hidden: an edit writes the complete document (mode and every pair), and the last one loaded may no longer be current.',
  runtimeBudgetsStale:
    'The GPU budgets could not be refreshed, so the form stays hidden: saving writes the complete budget list, and the last one loaded may no longer be current.',
  runtimeWarningsStale:
    'The advisory notices could not be refreshed. What is shown is the last state loaded.',
  // Task 22b (Batch C, C5): the backend refuses a duplicate GPU index without
  // saying which one it is -- named here, before the write.
  runtimeGpuIndexDuplicate: 'A GPU index is used more than once',
  runtimeStatusUpstream: 'Reported by the agent',
  runtimeStatusNameMismatch: 'The agent reports a different model name than the gateway mapping.',
  runtimeStatusUnresolvedShort: 'Unmatched',
  runtimeStatusUnresolved:
    'This process cannot be matched to a model mapping of this application (the stream covers the whole server, the mappings only this application). No override actions are available here.',
  runtimeAgentNeverReported:
    'This server has runtime specs configured, but no agent telemetry exists yet: the agent has never reported. The specs stay ineffective until the agent is installed on this server and connected.',
  // "load", not "parse": the same lead sentence now introduces codes raised
  // before any parsing (the file is missing, or unreadable). The wire field
  // keeps its name, `parse_error`.
  runtimeParseError: 'The agent could not load its local configuration file.',
  runtimeParseErrorJsonSyntax: 'The file is not valid JSON.',
  runtimeParseErrorDuplicateSpecId: 'Two entries in the file share the same spec id.',
  runtimeParseErrorInvalidConfigFileName:
    'An entry has an invalid or repeated name in "config_files" — each spec needs unique, single file names without a path.',
  runtimeParseErrorInvalidLogFiles:
    'An entry has an invalid, repeated or reserved name, or an unacceptable path, in "log_files".',
  runtimeParseErrorFileMissing: 'There is no file at the configured path.',
  runtimeParseErrorReadFailed:
    'The file is there but could not be read — check its ownership and permissions.',
  runtimeParseErrorUnknown: 'The reason was not reported.',
  runtimeConfigUnavailable: 'The reported configuration is therefore unavailable.',
  runtimeConfigUnrecognised:
    'Parts of the reported configuration have an unrecognised shape and are not shown.',
  runtimeFeatureMismatch:
    'This server has runtime specs configured, but the agent does not declare the "runtime_manager" feature. The specs stay ineffective until the agent is updated.',
  // T3, live managed-process output. Every message says WHY the window is
  // empty -- an unexplained empty window is indistinguishable from "this model
  // prints nothing", which is the question the operator opened it to answer.
  runtimeLogs: 'Logs',
  runtimeLogsTitle: 'Process output',
  runtimeLogsAllInstances:
    'The "All" tab shows the output of every instance of this launch spec: every line starts with [#k], k being the number of its instance. An instance\'s own tab shows only its output, without the prefix. Missing output is reported in every tab, because it cannot be attributed to one instance.',
  runtimeLogsTabsLabel: 'Instances',
  runtimeLogsTabAll: 'All',
  runtimeLogsTabInstance: (k: number) => `Instance ${k}`,
  runtimeLogsInstanceEmpty: (k: number) =>
    `The retained history holds no output from instance ${k} yet: it has written nothing since the retained history begins, or its output is no longer retained. New output appears here as it arrives.`,
  runtimeLogsIntro:
    "The stdout and stderr of this model's process (with several instances, of every instance), as they were written. The agent keeps them in memory (across a crash, too) and only transmits them while this window is open. None of it is stored — not on disk, not in the database.",
  runtimeLogsWaiting: 'Connecting…',
  runtimeLogsEmptyBuffer:
    "The agent has nothing retained for this model. That is not a statement about whether the process printed anything: the buffer lives only in the agent's memory and is lost when the agent restarts.",
  runtimeLogsUnsupported:
    'This server\'s agent does not declare the "runtime_logs" feature. It will never answer the request — this window would stay empty forever. Update the agent.',
  runtimeLogsOffline:
    'There is no live connection to this server to request a stream over. Possible reasons: the agent is not running, it is unreachable, or it is configured with the "post" transport, which has no gateway-to-agent direction.',
  runtimeLogsDisconnected:
    'The stream connection dropped. Reconnecting; the retained history will be reloaded afterwards.',
  runtimeLogsProcessStarted: (pid: number) => `Process started (pid ${pid})`,
  runtimeLogsProcessExited: (code: number) => `Process exited (exit code ${code})`,
  runtimeLogsDropped: (bytes: number) => `[${bytes} bytes of output are missing here]`,
  runtimeLogsTrimmed: (bytes: number) =>
    `Older output is no longer shown in this view (${bytes} bytes). Reopen the window to reload the agent's retained history in full.`,
  runtimeLogsProcessStartFailed: 'Process did not start',
  // #430: the source row and a declared log file's markers and statuses. The
  // agent sends only the event kind (a closed set); the wording is ours. A
  // status names the setting to change, never a path.
  runtimeLogsSourceLabel: 'Source',
  runtimeLogsSourceProcess: 'Process',
  runtimeLogsFileIntro: (name: string) =>
    `The lines the model process writes to the log file "${name}" (with several instances, those of every instance), as they were written. The agent reads the file as it grows, keeps the lines in memory (across a crash, too) and only transmits them while this window is open. The gateway stores none of it — not on disk, not in the database.`,
  runtimeLogsFileOpened: 'File opened',
  runtimeLogsFileRotated: 'File rotated — continuing in the new file',
  runtimeLogsFileTruncated: 'File truncated — reading again from its start',
  runtimeLogsFileLineCut: 'Line cut: longer than 16 KiB, the rest of the line is missing',
  runtimeLogsFileStale:
    "The previous run's file could not be removed — reading from its current end",
  runtimeLogsFileWaiting:
    'The file does not exist (yet). The agent keeps checking for it and shows its content here once the model process creates it.',
  runtimeLogsFileNotPermitted:
    'The agent does not read this file: after resolving links, its path is not inside an allowed directory, or it is not a regular file, such as a link or a file with more than one hard link. Allowed are ${CONFIG_DIR} and the directories of the agent setting "runtime_allowed_log_dirs" on the AI server.',
  runtimeLogsFileBinary:
    'The file holds mostly binary data rather than text. The agent stopped reading it for this run.',
  runtimeLogsFileMissing:
    'The run ended without the file ever being created. Check that the path matches where the model server writes its log.',
  runtimeLogsFileUnsupported:
    'This server\'s agent does not declare the "runtime_log_files" feature (needs version 0.26.0 or newer). It does not read log files — this tab would stay empty forever. Update the agent.',
  runtimeLogsFileEmpty:
    'The retained history holds nothing from this file yet. New lines appear here as the model process writes them.',
  // The command the agent actually executed, attached to that generation's own
  // start marker. The operator wrote a template; ${PORT}, ${MODEL},
  // ${HOST_GPU_IDS} and ${AGENT_ENV:NAME} are resolved only at launch -- and
  // that gap is where the bug usually is.
  runtimeCommandTitle: 'Executed command',
  runtimeCommandIntro:
    'Exactly what the agent launched for this process, with every placeholder resolved at launch time. The environment listed is the process\'s complete environment — it REPLACES the agent\'s rather than adding to it. Deliberately no "copy" button: the port was ephemeral and is stale by now, so pasted into a shell this would not be the same command.',
  runtimeCommandStartFailedHint:
    'This attempt produced no process: the exec itself failed. That is also why there is no output — this command is all there is. Check the binary and the working directory first.',
  runtimeCommandNotRetained:
    "The agent sent its retained history in full and it begins without a start marker: the agent no longer holds that generation's marker, and with it its executed command — which does not mean none was reported. Reopening will not bring it back; later generations still carry theirs.",
  runtimeCommandTrimmedHere:
    "The output shown begins without a start marker because this view trimmed its own oldest entries, not because the agent stopped retaining them. Reopen the window to load the agent's retained history again — if it still holds that generation's marker, its executed command comes with it.",
  runtimeCommandMasked:
    'Values resolved from "${AGENT_ENV:NAME}" are shown as exactly that placeholder, never as the value — the placeholder names the variable to go and check on the AI server. That exact masking covers this reported command. A model server that prints its own command line or environment at startup writes the resolved value into its output: an agent from version 0.26.0 on also replaces literal occurrences of the secrets it substituted itself, 8 bytes or longer, with their placeholder there, in the log files and in the error tail on the runtime screen. It does not catch encoded forms (URL, base64, JSON-escaped), values split across lines or shorter values, or anything an older agent sends — which is why a secret belongs in "env" as "${AGENT_ENV:NAME}" and never as plain text in an argument.',
  runtimeCommandEnvRedacted:
    'This agent takes its launch specs from a local file, so every value the spec itself sets in "env" is withheld in full: the key stays visible, the value is replaced by a mask. That is the same line the agent\'s report to the gateway already draws — a local file is the operator\'s own document and may legitimately hold a plain-text value. There is no placeholder here and nothing to look up. Arguments are not covered: an argument is reported exactly as it was written.',
  runtimeCommandTruncated:
    'The command was too long to report in full: some arguments or environment entries are missing here.',
  runtimeCommandBinary: 'Binary',
  runtimeCommandArgs: 'Arguments (one per line)',
  runtimeCommandArgsNone: 'none',
  runtimeCommandWorkDir: 'Working directory',
  runtimeCommandWorkDirInherited:
    "not set — the process inherits the agent's own working directory",
  runtimeCommandEnv: 'Environment (complete)',
  runtimeCommandEnvNone: 'empty',
  runtimeCommandUnknown: 'unknown',
  runtimeAgentVersion: 'Agent version',
  runtimeAgentFeatures: 'Declared features',
  runtimeReportCollectedAt: 'Reported at',
  modelGroups: 'Model groups',
  modelGroupCreate: 'Create group',
  modelGroupEditTitle: 'Edit group',
  modelGroupGatewayName: 'Group name',
  modelGroupDisplayName: 'Display name',
  modelGroupStatus: 'Status',
  modelGroupMode: 'Failover mode',
  modelGroupModeSticky: 'Sticky (keep member)',
  modelGroupModeClimb: 'Climb up',
  modelGroupModeHelp:
    'Climb up: switches to a higher-priority model once it is loaded; the gateway warms it in the background. Sticky: keep the chosen member while it stays available.',
  modelGroupMembers: 'Members (priority)',
  modelGroupAddMember: 'Add member',
  modelGroupMemberCount: 'Members',
  modelGroupEdit: 'Edit',
  modelGroupDelete: 'Delete',
  modelGroupDeleteConfirm: 'Delete this group?',
  modelGroupSave: 'Save',
  modelGroupCancel: 'Cancel',
  modelGroupEmpty: 'No model groups yet.',
  modelGroupNameConflict: 'That name is already taken (model or group).',
  modelGroupMoveUp: 'Move up',
  modelGroupMoveDown: 'Move down',
  modelGroupRemoveMember: 'Remove member',
  modelGroupChip: 'Group',
  modelGroupTraversal: 'Subgroup search',
  modelGroupTraversalDepth: 'Depth-first',
  modelGroupTraversalBreadth: 'Breadth-first',
  modelGroupTraversalRoundRobin: 'Round-robin',
  modelGroupTraversalHelp: 'Order in which models from subgroups are searched for failover.',
  modelGroupCycleError: 'Cycle: a group cannot contain itself.',
  modelGroupLoadedOnly: 'Loaded models only',
  modelGroupLoadedOnlyHelp:
    'Serve only members that are already loaded. If nothing is loaded anywhere, a model is loaded after all.',
  modelGroupMemberOrder: 'Order',
  modelGroupMemberOrderPriority: 'Priority',
  modelGroupMemberOrderSpeed: 'Speed',
  modelGroupMemberOrderHelp:
    'Priority: the manual order. Speed: the fastest measured member first.',
  modelGroupClimbSpeedMargin: 'Switch threshold (%)',
  modelGroupClimbSpeedMarginHelp:
    'Only with the “Speed” order: how much faster a member must be before a running session switches to it. Blank takes the default (20); an explicit 0 means “no threshold”.',
  modelGroupMinTokensPerSecond: 'Minimum speed (tokens/s)',
  modelGroupMinTokensPerSecondHelp:
    'Slower candidates are skipped. 0 or blank turns the minimum off.',
  modelGroupMinSpeedFallback: 'When nothing qualifies',
  modelGroupMinSpeedFallbackError: 'Report an error',
  modelGroupMinSpeedFallbackIgnore: 'Continue without the minimum',
  modelGroupMinSpeedFallbackHelp:
    'What happens when no candidate reaches the minimum speed: reject the request with an error, or serve it without the minimum.',
  modelVisibility: 'Visibility',
  modelVisibilityShown: 'Shown',
  modelVisibilityHidden: 'Hidden',
  modelVisibilityLocked: 'Locked',
  modelVisibilityHelp:
    'Hidden: not listed but still directly requestable. Locked: not listed and reachable only via a group.',
  modelsIntro: 'Available models, where they are loaded, and which servers offer them.',
  modelsEmpty: 'No models available (no reachable server).',
  modelDetailsAction: 'Details',
  runBenchmark: 'Benchmark',
  benchmarkAll: 'Benchmark all',
  benchmarking: 'Benchmarking…',
  benchmarkDone: 'Benchmark complete',
  benchmarkFailed: 'Benchmark failed',
  benchmarkLive: 'Live',
  benchmarkProgress: 'Progress',
  benchmarkHistory: 'Benchmark history',
  benchmarkHistoryEmpty: 'No benchmarks yet',
  benchmarkRunAt: 'Time',
  runCapacityBenchmark: 'Measure capacity',
  benchmarkCapacityAll: 'Capacity (all)',
  benchmarkCurrentConcurrency: 'Concurrency',
  benchmarkMaxConcurrency: 'Max concurrency',
  benchmarkRecommendedConcurrency: 'Recommended',
  benchmarkGenTpsAtCapacity: 'tok/s at capacity',
  benchmarkVision: 'Vision',
  benchmarkCapacityRuns: 'Capacity runs',
  benchmarkVisionRuns: 'Vision runs',
  // See the German block: the speech benchmark's figures, the time to the first byte
  // including any model start.
  benchmarkSpeechRuns: 'Speech runs',
  benchmarkSpeechTtft: 'Time to first byte (incl. model start)',
  benchmarkSpeechWall: 'Synthesis time',
  benchmarkSpeechRtf: 'Real-time factor',
  benchmarkSpeechByteRate: 'Output rate',
  benchmarkSpeechTtftNote:
    'The measurement does not stream: the audio arrives only after the whole synthesis, and a model the agent launches is loaded behind the request. The time to the first byte therefore covers the synthesis and any model start, not the time to the first streamed audio.',
  benchmarkAudioResult: (rate: number, ttftMs: number) =>
    formatRateX(rate) +
    ' real time' +
    (ttftMs > 0 ? `, first output after ${Math.round(ttftMs)} ms` : ''),
  benchmarkAudioLoadTime: (ms: number) => `load time ${ms} ms`,
  benchmarkAudioCapacityResult: (k: number, limit: AudioConcurrencyLimit | '') =>
    isAudioConcurrencyLimit(limit)
      ? `Real-time concurrency: ${audioFigureEn(k, limit)} – ${audioLimitEn(limit)}`
      : `Real-time concurrency: ${audioFigureEn(k, '')}`,
  benchmarkAudioRuns: 'Audio runs',
  benchmarkAudioCapacityRuns: 'Audio capacity runs',
  benchmarkAudioColSlowest: 'Slowest stream (× real time)',
  benchmarkAudioColMean: 'Mean (× real time)',
  benchmarkAudioColWall: 'Wall time (ms)',
  benchmarkAudioColRtf: 'Real-time factor (wall time ÷ audio length)',
  benchmarkMemoryObserved: 'Memory observed',
  benchmarkColConcurrency: 'Parallel',
  benchmarkColAggregateTps: 'Total tok/s',
  benchmarkColLatency: 'Latency (ms)',
  benchmarkColErrors: 'Errors',
  benchmarkLevelStop: 'Stop',
  benchmarkArea: 'Benchmark',
  benchmarkScope: 'Scope',
  benchmarkScopeServer: 'Whole server',
  benchmarkScopeApplication: 'Application',
  benchmarkScopeMapping: 'Model',
  benchmarkType: 'Type',
  benchmarkTypeSpeed: 'Speed',
  benchmarkTypeCapacity: 'Capacity',
  benchmarkTypeBoth: 'Both',
  benchmarkTypeVision: 'Vision',
  benchmarkStart: 'Start benchmark',
  benchmarkServerBusy: 'Server currently in use',
  benchmarkRunning: 'Benchmark running',
  benchmarkLastCompleted: 'Last completed',
  benchmarkImagesOnlyHint:
    'This model only generates images: its API flavors name openai_images but neither openai nor anthropic. Speed, Capacity, Both and Vision measure with a chat prompt, which an image model does not answer, so they are disabled.',
  benchmarkDecisionsOnlyHint:
    'This model only serves decisions: its API flavors name decisions but neither openai nor anthropic. Speed, capacity, both and vision send a chat prompt, which a decisions-only model does not answer, so they are disabled.',
  benchmarkAudioOnlyHint:
    'This model only serves audio: its API flavors name openai_audio but neither openai nor anthropic. Speed, Capacity and Both measure its audio performance here (× real time, first output, real-time concurrency). Vision measures with a chat prompt, which an audio-only model does not answer, so it is disabled.',
  benchmarkResultSkippedImagesOnly: 'skipped — generates images only, no chat prompt sent',
  benchmarkResultSkippedDecisionsOnly: 'skipped — serves decisions only, no chat prompt sent',
  benchmarkResultSkippedAudioOnly: 'skipped — generates audio only, no chat prompt sent',
  benchmarkResultSkippedNotSpeech: 'skipped — not a speech synthesis model, nothing sent',
  benchmarkResultSkippedSpeechClone:
    'skipped — a voice-clone model needs a reference voice, nothing sent',
  benchmarkResultSkippedClusterHead:
    'skipped — an RPC cluster head starts only with its members, nothing sent',
  benchmarkResultLoadTimeNotMeasured: 'load time not measured',
  benchmarkNotMeasured: 'Not measured',
  // See the German block for the two rules these texts carry: 0 always means
  // UNKNOWN in this feature, and every "no result" names the operator's next
  // action, because that action differs per reason.
  benchmarkTypeVram: 'VRAM',
  benchmarkTypeVramHint:
    'Model scope only: the run force-stops every agent-managed model on this server, then loads exactly this one model, measures it, and restores every override afterwards.',
  benchmarkVramRunningNote:
    'The server is being drained for the measurement: every agent-managed model is force_stopped for the duration and restored when the run ends.',
  benchmarkVramResultTitle: 'VRAM measurement result',
  benchmarkVramRuns: 'VRAM runs',
  benchmarkVramIsolationConfirmed: 'Isolation proven',
  benchmarkVramIsolationUnconfirmed: 'Isolation not proven',
  benchmarkVramIsolationProofAcknowledged:
    'Evidence: the agent reported having applied exactly this configuration, so the models were demonstrably stopped rather than presumed to be.',
  benchmarkVramIsolationProofBindDelay:
    'Evidence: this agent does not report which configuration it has applied (an older version). The run therefore waited out a full poll interval and then saw no running process — an inference from the absence of a process, not a direct proof. Updating the agent makes this measurement both faster and stronger.',
  benchmarkVramIsolationProofUnknown: 'An isolation proof this portal build does not know.',
  benchmarkVramNoReport:
    'The run never reached the measurement phase: nothing was stopped and nothing was measured.',
  benchmarkVramDrained: 'Force-stopped launch specs',
  benchmarkVramDrainedNote:
    'These specs were set to force_stopped for the measurement (or the run tried to) and restored afterwards. If the gateway dies between the drain and the restore, the stopped ones stay stopped until the gateway starts again, which then clears the overrides itself.',
  // See the German block: a manual speed or both run with a server_agent
  // target lifts every pin of that application for its duration and stops the
  // running models before each agent target's measurement. These notices name
  // the specs concerned, during and after it.
  benchmarkUnpinnedDuringRun:
    'These runtime specs are unpinned for this run only (or may be) and are pinned again when it ends:',
  benchmarkUnpinnedAfterRun:
    'These runtime specs were unpinned for the run and are pinned again, except any deleted during the run or whose application is no longer server_agent:',
  benchmarkRepinFailed:
    'These runtime specs may still be unpinned after the run. Check them in the runtime section and pin them by hand where needed:',
  benchmarkStoppedForMeasurement:
    'The run stopped these runtime specs before a measurement (or tried to). Pinned ones start again after the run, all others on their next request:',
  benchmarkVramRestoreFailed:
    'These specs may still be force_stopped, and those that are have to be cleared by hand. The gateway also retries at its next start.',
  benchmarkVramRestoreTakenOver:
    "The restore did not find the run's force_stopped on these specs and left them alone: either the run's own writes never stored the stop for them or already cleared it, or a write the run cannot block changed the override during the run — another gateway process on the same database, or a change saved just as the run started. They were NOT force_stopped at the restore, and there is nothing to clear by hand. Just check that the override now set on them is the one you want.",
  benchmarkVramWarnings: 'Caveats',
  benchmarkVramWarningNonManaged:
    'This server also hosts active applications the agent cannot stop. As long as their usage stays constant it cancels out of the delta; if it changes during the measurement the number is unreliable.',
  benchmarkVramWarningPostTransport:
    'The agent has no open WebSocket. Every override therefore reaches it only on its next poll, so stopping the models did not even begin until then and the server was held for correspondingly longer.',
  benchmarkVramWarningUndeclaredGpu:
    'The model also allocated on a GPU this launch spec does not declare — without set_visible_devices the process sees every card. The per-card numbers are correct, but the spec describes the model incompletely: add the missing GPU row, then measure again.',
  benchmarkVramWarningResidencyUnknown:
    "The run could not check whether this model's own process was already running again before the run loaded it: the agent's list of running models (/running, or a loaded_models_path set on the application through the API) could not be read. The baseline was taken while every model on the agent was stopped, so the number includes this process either way. If it was already running, a request sent straight to the agent or the model's own pin started it, and such a request may have influenced the measurement. Make sure nothing else sends requests to this model, and measure again if in doubt.",
  benchmarkVramWarningFirstGenerationNotMeasured:
    'The model serves images only, so it was started without generating anything. Memory the server allocates only on its first generation is missing from this number, which can be too low.',
  benchmarkVramWarningUnknown: 'A caveat this portal build does not know.',
  benchmarkVramColIndex: 'GPU',
  benchmarkVramColBaseline: 'Baseline (MB)',
  benchmarkVramColDelta: 'Delta (MB)',
  benchmarkVramColMeasured: 'Agent measurement (MB)',
  benchmarkVramColCard: 'Card identified by',
  benchmarkVramFingerprintUuid: 'by UUID',
  benchmarkVramFingerprintNameTotal:
    'by name and total size only: two identical cards are indistinguishable that way',
  benchmarkVramFingerprintNone: 'no identifying field available',
  benchmarkVramUnifiedMemory:
    'Unified memory: the figure is system RAM (Apple silicon), not dedicated VRAM.',
  benchmarkVramNotAttributable:
    'At least one measured GPU has no row on the launch spec, so there is no field there to put this number in: add the GPU row before you apply the measurement.',
  benchmarkVramInconclusiveTitle: 'No result',
  benchmarkVramInconclusiveIsolationTimeout:
    'The isolation could not be proven, so the measurement was abandoned and the overrides were cleared again. Check that the agent on this server is connected, then measure again.',
  benchmarkVramInconclusiveBaselineUnstable:
    'VRAM usage was not stable before the load: something else on this server is allocating memory. Measure again once the server is quiet.',
  benchmarkVramInconclusivePostLoadUnstable:
    'VRAM usage was not stable after the load: something else changed during the measurement. Measure again once the server is quiet.',
  benchmarkVramInconclusiveAlreadyResident:
    "After the run had stopped every model and cleared this model's override, the agent reported the model's own process running again before the run loaded it — started by a request sent straight to the agent, or by the model's pin. The run did not load it itself, so it reports no number. Make sure nothing else sends requests to this model, then measure again.",
  benchmarkVramInconclusiveBelowFloor:
    'The measured delta is below the noise floor. No model costs ~0 MB, so the number would be wrong: measure again once the server is quiet.',
  benchmarkVramInconclusiveNoSamples:
    'GPU readings stopped arriving during the run. Check the agent on this server, then measure again.',
  benchmarkVramInconclusiveRunFailed:
    'The run stopped on an error after it had already force-stopped the specs. The error is below; also check the specs named there.',
  benchmarkVramInconclusiveIsolationLost:
    "One of the launch specs this run had stopped for the measurement was running again by the end of it. The isolation therefore did not hold for the whole run, and the delta would carry that second process's memory. Stop it, then measure again.",
  benchmarkVramInconclusiveStrategyDisagreement:
    "The two independently measured numbers are too far apart: the delta across the window is much larger than the agent's own measurement of the process itself. So something else allocated memory during the load — most likely an application this gateway cannot stop. Measure again once the server is quiet.",
  benchmarkVramInconclusiveIsolationUnacknowledged:
    "This server's agent normally reports which runtime configuration it has applied, but it never confirmed the one carrying this run's stop overrides. So the document never reached it at all: check the agent itself (connected? restarted? reconciling its configuration?) rather than the models, then measure again.",
  benchmarkVramInconclusiveUnknown:
    'No result, and this portal build does not know the reason it reported.',
  modelServerTitle: 'Offered on servers',
  modelServerColServer: 'Server',
  modelServerColPrio: 'Prio',
  modelServerColModel: 'Model',
  modelServerColStatus: 'Status',
  modelServersRunningInstances: 'Running instances',
  modelServersAudioRate: '× real time',
  modelServersAudioTtft: 'First output (ms)',
  modelServersAudioConcurrency: 'Real-time concurrency',
  audioRealtimeConcurrency: (k: number, limit: AudioConcurrencyLimit | '') =>
    audioFigureEn(k, limit),
  modelServerColActive: 'Active',
  modelServerColQueue: 'Queue',
  modelServerColRuntimeApiVersion: 'Runtime API version',
  modelServerRuntimeApiVersionUnsupported: 'Version not supported',
  modelServerRuntimeApiVersionTooltipUnsupported: (major: number) =>
    `The worker reports an api_version with a major other than the supported one (${major}). The gateway keeps calling it; responses may differ.`,
  modelServerColLiveProgress: 'Live progress',
  modelServerLiveProgressSupported: 'Supported',
  modelServerLiveProgressUnsupported: 'Not supported',
  modelServerLiveProgressTooltipSupported:
    "This server supports the request's live-progress parameters; live progress can be tracked.",
  modelServerLiveProgressTooltipUnsupported:
    "This build does not support the request's live-progress parameters — its request schema has no such field, so the live figure is unavailable.",
  modelServerLiveProgressCheckedAt: (when: string) => `Checked at ${when}.`,
  modelServerColCapabilities: 'Capabilities',
  capabilityVision: 'Vision',
  capabilityVideo: 'Video',
  capabilityAudio: 'Audio',
  capabilityTools: 'Tools',
  capabilityImage: 'Image generation',
  // Embedding and reranker mark the model's ROLE (a vector encoder / a
  // reranker); both are operator-stated, see the mapping form.
  capabilityEmbedding: 'Embedding',
  capabilityRerank: 'Reranker',
  capabilityRealtime: 'Realtime (WebSocket)',
  capabilityTranscription: 'Transcription',
  // Refines "Transcription": the model delivers the transcript incrementally
  // (audio.cpp mode=streaming) instead of as one document at the end.
  capabilityTranscriptionStreaming: 'Streaming transcription',
  capabilityDecision: 'Decisions',
  capabilityDecisionOpenai: 'Decisions (OpenAI)',
  mappingDecisionsRouteTranslate: 'Translate',
  mappingDecisionsRoutePassthrough: 'Pass-through',
  mappingDecisionsRouteEmulate: 'Emulated',
  mappingDecisionsRouteDisabled: 'Disabled',
  mappingDecisionsRoute: (route: string) => `Decisions: ${route}`,
  mappingSystemOneRoute: (route: string) => `System One: ${route}`,
  capabilitySpeech: 'Speech synthesis',
  capabilitySpeechClone: 'Voice clone',
  // Refines "Speech synthesis": the model delivers its audio as it is generated
  // (audio.cpp mode=streaming) instead of as one finished WAV at the end.
  capabilitySpeechStreaming: 'Streaming speech synthesis',
  // The chip for the operator's EXCEPTION (image editing = No), not for a
  // capability: image editing is derived from image generation, so it has
  // something to show in this one direction only. See capabilityChips in
  // ModelServersSection.tsx.
  capabilityImageEditOptOut: 'Image editing disabled',
  // Appended to modelServerCapabilitiesTooltip below for this one chip only
  // (CAPABILITY_TOOLTIP_EXTRAS, ModelServersSection.tsx).
  capabilityImageEditOptOutTooltip:
    'An operator excluded this mapping from image editing. Image generation is not affected: it follows its own chip. The exception can be reset to Unknown under "Image editing" in the mapping form.',
  // "Observed", not "supported": this row exists only because real traffic
  // produced it (llama.cpp reported at least one completion with drafted
  // tokens), never because a build or a model declared the trait -- see the
  // tooltip addition below for what the chip's ABSENCE does not mean.
  capabilitySpeculationObserved: 'Speculation observed',
  // Appended to modelServerCapabilitiesTooltip below for this one chip only
  // (CAPABILITY_TOOLTIP_EXTRAS, ModelServersSection.tsx) -- the other three
  // known capabilities need no such caveat. Two things an operator must
  // know here: the chip says "observed", not "supported or guaranteed", and
  // its ABSENCE means "unknown", never "does not speculate" -- that covers a
  // model simply never routed through this mapping yet just as much as a
  // cache hit, too short a completion, a stream without a usage chunk, an
  // error response, or an upstream that reports no llama.cpp timings at all.
  capabilitySpeculationObservedTooltip:
    'Observed means at least one completion on this mapping reported drafted tokens — not that this model or build supports speculation in general. No chip means unknown, not "does not speculate": the same absence covers a model nobody has used yet, a cache hit, too short a completion, a stream without a usage chunk, an error response, or a non-llama.cpp upstream.',
  modelServerCapabilitiesTooltip:
    'Video means the binary was built with video support AND the model has a vision encoder — not that the model understands video. Tools means the chat template natively supports tool calls — not that tool calls fail without it (llama.cpp with --jinja accepts tools for every model).',
  modelServerCapabilitiesSource: (source: string) => `Source: ${source}.`,
  modelServerCapabilitiesCheckedAt: (when: string) => `Checked at ${when}.`,
  groupServersIntro: 'Models and servers this group can serve (live priority).',
  modelServerNotLoaded: 'Not loaded',
  modelServerLoading: 'Loading',
  modelServerSource: 'Source',
  modelServerUpdated: 'Updated',
  modelServerLoad: 'Load',
  modelServerLoadDisabledPerm: "Only for this server's owners and managers",
  modelServerLoadDisabledLoaded: 'Already loaded',
  modelServerLoadDisabledBusy: 'Loading…',
  modelServerLoadStarted: 'Load started',
  modelServerLoadSuccess: 'Model loaded',
  modelServerLoadError: 'Load failed',
  modelServerLoadPending:
    "The load is taking longer than expected; check the model's status in the list later.",
  modelServerBusy: 'The server is currently in use',
  modelServerAlreadyRunning: 'An operation is already running on this server',
  syncModels: 'Sync models',
  syncAdded: 'Added',
  syncDisabled: 'Disabled',
  syncUnchanged: 'Unchanged',
  syncConflicted: 'Conflicted',
  back: 'Back',
  breadcrumb: 'Breadcrumb',
  cancel: 'Cancel',
  listSearchPlaceholder: 'Search',
  listRowsPerPage: 'Rows per page',
  listRangeOf: 'of',
  listRowsSuffix: 'rows',
  listFilter: 'Filter',
  listFilterClear: 'Clear',
  listFilterMin: 'Min',
  listFilterMax: 'Max',
  listFilterFrom: 'From',
  listFilterTo: 'To',
  listRowMenu: 'Actions',
  listColumns: 'Columns',
  listColumnsReset: 'Reset to default',
  listColumnMoveLeft: 'Move left',
  listColumnMoveRight: 'Move right',
  listEmpty: 'No entries',
  yes: 'Yes',
  no: 'No',
  userEditTitle: 'Edit user',
  userSave: 'Save',
  errorApplicationNotFound: 'Application not found',
  errorApplicationTypeInvalid: 'Invalid application type',
  errorApplicationSchemeInvalid: 'Invalid scheme',
  errorApplicationPortInvalid: 'Invalid port',
  errorApplicationFlavorInvalid: 'Invalid API flavor',
  errorApplicationStatusInvalid: 'Invalid application status',
  errorApplicationConflict: 'Port is already in use',
  errorApplicationSyncFailed: 'Model sync failed',
  errorMappingNotFound: 'Mapping not found',
  errorMappingGatewayNameRequired: 'Gateway model name is required',
  errorMappingAppNameRequired: 'Application model name is required',
  errorMappingGatewayNameConflict: 'Gateway model name already exists on this server',
  errorMappingStatusInvalid: 'Invalid mapping status',
  errorRuntimeSpecNotFound: 'Runtime spec not found',
  errorRuntimeSpecBinaryRequired:
    'Binary path is required and must be absolute on the target system (for example /opt/llama/llama-server or C:\\llama\\llama-server.exe)',
  errorRuntimeSpecArgsInvalid: 'Invalid arguments',
  errorRuntimeSpecEnvInvalid: 'Invalid environment variables',
  errorRuntimeSpecGpuInvalid: 'Invalid GPU configuration',
  errorRuntimeSpecTuningInvalid:
    'Numeric values (timeouts, port, RAM estimate) must be zero or greater',
  errorRuntimeSpecAdminStateInvalid: 'Invalid admin state',
  errorRuntimeSpecVisibleDevicesNoGpus:
    'Enforcing GPU assignment needs at least one GPU row: an empty visibility value does not mean "no restriction", it means the process sees no GPU at all.',
  errorRuntimeSpecVisibleDevicesArgsNoPlaceholder:
    'In the "Via args or config file" mode, enforcing GPU assignment needs a device placeholder in the args or a config file: ${CUDA_DEVICES}, ${VULKAN_DEVICES}, ${METAL_DEVICES}, ${DEVICES}, ${HOST_GPU_IDS} or ${HOST_GPU_IDS_MAIN_LAST}. Otherwise the agent sets nothing and the selection is lost.',
  errorRuntimeSpecVisibleDevicesConflict:
    'This variable is already set by hand. Enforcing GPU assignment and your own entry are two sources for one value — remove one of them.',
  errorRuntimeSpecApplicationNotServerAgent: 'Runtime specs require a server_agent application',
  errorApplicationResponsesLiveTimingsUnsupported:
    'Live timings are not available for this application type; only llama.cpp can report them. The message names the type that was sent.',
  errorApplicationResponsesLiveTimingsConflict:
    'This application has a type that cannot report live timings. Change the type first, or leave the setting off.',
  errorRuntimeSpecResponsesLiveTimingsUnsupported:
    'Live timings are not available for this runtime kind; only llama.cpp can report them. The message names the detected kind.',
  errorApplicationDecisionsPassthroughUnsupported:
    'Passing OpenAI Decisions through is not available for llama.cpp, because it does not answer the endpoint natively. Choose Automatic or Translate.',
  errorApplicationDecisionsPassthroughConflict:
    'This application has the llama.cpp type, which cannot pass OpenAI Decisions through. Change the type first, or choose Automatic or Translate.',
  errorRuntimeSpecDecisionsPassthroughUnsupported:
    'Passing OpenAI Decisions through is not available for this server kind (llama.cpp). Choose Automatic or Translate.',
  errorApplicationDecisionEmulationUnsupported:
    'Emulate is not available for this application type. Choose another mode; for a server_agent application the mode is set on the runtime spec.',
  errorApplicationDecisionEmulationConflict:
    "This application's type cannot emulate decisions. Change the type first, or choose another mode.",
  errorRuntimeSpecDecisionEmulationUnsupported:
    'Emulate is not available for this server kind. Choose another mode.',
  errorApplicationSystemOneTranslateUnsupported:
    'Translating System One is not available for llama.cpp and vllm-sr. Choose Automatic or Pass-through.',
  errorApplicationSystemOneTranslateConflict:
    'This application has a type (llama.cpp or vllm-sr) that cannot translate System One. Change the type first, or choose Automatic or Pass-through.',
  errorRuntimeSpecSystemOneTranslateUnsupported:
    'Translating System One is not available for this server kind (llama.cpp or vllm-sr). Choose Automatic or Pass-through.',
  errorRuntimeCoresidencyPairInvalid: 'Invalid co-residency pair',
  errorRuntimeCoresidencyModeInvalid: 'Invalid co-residency mode',
  errorServerGpuBudgetInvalid: 'Invalid GPU budget',
  errorServerRuntimeLimitInvalid: 'Invalid process limit',
  errorApplicationManagedRuntimeOnly: 'This server only accepts agent-managed applications',
  errorApplicationServerAgentExists: 'This server already has a server_agent application',
  errorBenchmarkAlreadyRunning: 'A benchmark is already running on this server.',
  errorBenchmarkServerInUse: 'The server is in use; try again when idle.',
  errorBenchmarkNoModels: 'No models to benchmark.',
  errorBenchmarkRequestFailed:
    'The run could not be started: an internal error occurred while reading the stored configuration. Please try again.',
  errorBenchmarkImagesOnly:
    'This model only generates images: its API flavors name openai_images but neither openai nor anthropic. Determining the context size and the speed, capacity and vision runs send a chat prompt, which an image model does not answer, so they are not started. "Load" is only possible when the server agent launches the model. An application or server run is refused this way when every model in it only generates images.',
  errorBenchmarkDecisionsOnly:
    'This model only serves decisions: its API flavors name decisions but neither openai nor anthropic. Speed, capacity, both, vision and determining the context size send a chat prompt, which a decisions-only model does not answer, so they are not started. "Load" is only possible when the server agent launches the model.',
  errorBenchmarkAudioOnly:
    'This model only serves audio: its API flavors name openai_audio but neither openai nor anthropic. Speed, capacity and both measure its audio performance. Determining the context size and the vision run, however, send a chat prompt, which an audio-only model does not answer, so they are not started. "Load" is only possible when the server agent launches the model. A vision run over an application or server is refused this way when every model in it only serves audio.',
  // 409 benchmark.speech_unavailable: answered when nothing in the scope can be
  // measured as audio (a speech run with no model that synthesizes, or a speed,
  // capacity or both run whose audio-only models have no speech or transcription
  // verdict yet or clone without a preset voice). It refuses a run, so no disabled
  // Load action shows it.
  errorBenchmarkSpeechUnavailable:
    'Nothing in this run can be measured as audio. The speech run needs a model that synthesizes speech; a voice-clone model that lists no preset voice needs a reference voice and is not measured. Speed, capacity and both measure an audio-only model only once it has a speech or transcription verdict and, as a voice-clone model, lists a preset voice. An application or server run is refused this way when none of its models can be measured, even when the others only generate images.',
  errorBenchmarkAgentEnsureUnsupported:
    "This model only generates images, or only serves audio, so it can only be loaded by the agent starting it without a chat prompt. Only an agent with the runtime_ensure capability can do that (agent 0.8.0 or newer). This server's agent does not report it: it is older, or the agent has not reported since the gateway restarted. Update the agent, or try again once it has reported.",
  errorBenchmarkSpecForceStopped:
    'This model\'s launch spec has the admin override "Force stop" (force_stopped), and a Load never lifts an override. Clear it first ("Clear override" on the application\'s "Live status" tab), then load the model again.',
  // The VRAM benchmark's own refusals (benchmark.vram_*). Each names a
  // condition under which the isolation the run promises cannot be achieved
  // by any gateway-side write, which is why it refuses rather than degrading.
  // Its benchmark.agent_ensure_unsupported refusal is not one of them: that
  // code uses the shared errorBenchmarkAgentEnsureUnsupported label above.
  errorBenchmarkVramNotAgentManaged:
    'This model is not an agent-managed process, so it cannot be isolated for a VRAM measurement.',
  errorBenchmarkVramIsolationUnavailable:
    "This server's agent applies no runtime configuration from the gateway (file mode, or the capability is not declared), so an isolation would stop nothing.",
  errorBenchmarkVramNoGpuSamples: 'This server reports no GPU, so there is no VRAM to measure.',
  errorBenchmarkVramIsolationBlocked:
    'A launch spec blocks the isolation (an existing admin override, or a pinned neighbouring model). The message names the spec.',
  errorBenchmarkVramDeclaredGpuMissing:
    "The launch spec declares a GPU this server does not report. A card the run cannot see never holds still, so the run could reach no result. The message names the index; correct the spec's GPU rows.",
  errorRuntimeSpecServerBenchmarking:
    'A benchmark run is in flight on this server. Changing a launch spec now — an admin override above all — or starting or stopping a model would contaminate its measurement. Wait for the run to finish, or cancel it.',
  errorRuntimeSpecConfigFilesInvalid:
    'Invalid config files: every name must be a single, unique file name (no path separators, "." or "..", colon, control characters), at most 16 files of 64 KiB each, and the content must not contain ${API_TOKEN} or ${AGENT_ENV:…}.',
  errorRuntimeSpecLogFilesInvalid:
    'Invalid log files: at most 4 entries; every name 1 to 32 characters of A–Z, a–z, 0–9, ".", "_" or "-", unique regardless of case, and not "process"; every path non-empty, at most 1024 bytes, absolute or starting with ${CONFIG_DIR} and a path separator, without control characters and without ${API_TOKEN} or ${AGENT_ENV:…}.',
  errorRuntimeSpecInstancesInvalid:
    'Invalid instance settings: the minimum and maximum must be whole numbers from 0 to 64, the minimum must not exceed a set maximum, and the parallel requests per instance must be a whole number from 1 to 1024.',
  errorRuntimeSpecInstancesNeedEphemeralPort:
    'Multiple instances need listen port 0: every instance listens on its own port, picked by the agent.',
  // The live-status Start's and Stop's refusals: the gateway's own codes and
  // the agent's, passed through.
  errorRuntimeAdminStopped:
    'The model is pinned as stopped (the "Force stop" override). Clear the override first, then start it.',
  errorRuntimeMaxInstancesReached:
    'Every instance this launch spec allows is already in use (running, starting or still shutting down). Wait until one has shut down, or raise its maximum instances.',
  errorRuntimeAgentFeatureMissing:
    "This server's agent lacks a feature this action needs. Update the agent.",
  errorRuntimeAgentFeatureMissingNamed: (feature: string) =>
    `This server's agent lacks the feature "${feature}" this action needs. Update the agent.`,
  errorRuntimeAgentUnavailable:
    "This server's agent cannot be reached, or has not reported since the gateway started.",
  errorRuntimeAgentTimeout: 'The agent did not answer in time. Try again later.',
  errorRuntimeAgentError: 'The agent refused the request with an unexpected error.',
  errorRuntimeInstanceInvalid: 'Invalid instance: the index must be a whole number from 0 to 63.',
  errorRuntimeActionFailed:
    'The gateway could not pick an instance to start (a read failed). Try again.',
  errorRuntimeInstanceNoCapacity:
    'The server has no room for another instance of this model (VRAM, RAM or the process limit).',
  errorRuntimeInstanceDemandUnknown:
    "A running instance's demand is not measured yet. Try again in a few seconds.",
  errorRuntimeInstanceProtected:
    'This instance keeps the launch spec up (minimum instances, "Pinned" or "Force start"); the agent would start it again at once.',
  errorRuntimeInstanceNotHighest:
    'A higher instance of this model is running or still draining. Instances stop highest first.',
  errorRuntimeModelNotManaged:
    'The agent does not manage this model or instance (any more). The status rows show where it stands.',
  errorRuntimeAdmissionBlocked:
    'The agent cannot admit this model right now (an override, or no room).',
  errorRuntimeStartTimeout: 'The model did not become ready within its startup timeout.',
  errorRuntimeStartFailed: "The model failed to start. The row's logs show why.",
  errorRuntimeNotPermitted: 'The agent did not permit this model to start.',
  errorRuntimeUpstreamGone: 'The agent could not complete the request.',
  errorClusterMemberModeInvalid: 'The member mode must be "automatic" or "manual".',
  errorClusterNetworkInvalid:
    'The cluster network must be "mesh" or "lan" (or empty for the default).',
  errorClusterTransportInvalid:
    'The RPC transport must be "direct" or "relay" (or empty for the default).',
  errorClusterTypeInvalid: 'A cluster head must be a llama.cpp runtime spec.',
  errorClusterRpcPlaceholderMissing:
    'A cluster head needs ${RPC_SERVERS} as the value of --rpc in args or of LLAMA_ARG_RPC in env.',
  errorClusterRpcTwice:
    'Set the RPC servers exactly once: ${RPC_SERVERS} once, through either --rpc or LLAMA_ARG_RPC, never both.',
  errorClusterRpcPlaceholderWithoutCluster: '${RPC_SERVERS} and ${RPC_DEVICES} need cluster mode.',
  errorClusterDeviceListMissingRpc:
    "A cluster head's device list must name the RPC devices with ${DEVICES} or ${RPC_DEVICES}, otherwise the members are never used.",
  errorClusterDeviceOrder:
    'The device list is parsed before the RPC servers exist: put --device after --rpc in args, or set the RPC servers through LLAMA_ARG_RPC.',
  errorClusterMembersRequired: 'A cluster head needs at least one member.',
  errorClusterHeadReplicable:
    'A cluster head cannot be replicable: each member serves exactly one head.',
  errorClusterStartupTimeoutRequired:
    'A cluster head needs an explicitly set "Startup timeout (s)".',
  errorClusterMemberServerTwice:
    'A server can be a member of a head only once; combine its GPUs into one member.',
  errorClusterMemberOnHeadServer: 'A member must run on a different server than its head.',
  errorClusterMemberSpecTaken: 'The member spec already serves another cluster head.',
  errorClusterMemberSpecDisabled: 'The member spec is disabled.',
  errorClusterMemberRpcDisabled:
    'The server does not offer RPC membership in its runtime settings.',
  errorClusterMemberNoMatchingBinary:
    "The member server has no ggml-rpc-server of the head binary's RPC protocol or version.",
  errorClusterVersionMismatch:
    "The member binary's RPC protocol or version differs from the head binary's.",
  errorClusterMeshUnavailable:
    'A mesh cluster needs NetBird with a tracking group and a known mesh IP on the head and every member.',
  errorClusterLanAddressRequired:
    'A LAN cluster needs a LAN address on every server: the "LAN address" field in the server form; on servers without NetBird the domain is enough.',
  errorClusterDirectUnavailable:
    'Direct transport in a mesh cluster needs NetBird policy management with deny-by-default on and enforced, and the Default policy seen disabled; use relay instead.',
  errorClusterMemberBudgetRequired: 'A member on an Apple GPU needs a GPU budget on its server.',
  errorClusterTensorSplitRequired:
    'A head with a member on a GPU whose VRAM the agent cannot measure needs --tensor-split.',
  errorClusterHeadBinaryVersionUnknown:
    "The head binary's version and RPC protocol are unknown. Set this binary's version in the Binaries tab.",
  errorClusterPortExhausted:
    'The member server has no free port left in the RPC range 26000-26999.',
  errorClusterFlagEqualsForm:
    'Cluster flags in args must be separate tokens (--rpc ${RPC_SERVERS}), not the --rpc=… form.',
  errorRuntimeSpecPortConflictsRpcMember:
    'The fixed port lies in the RPC range 26000-26999 and collides with an RPC member on this server.',
  runtimeSpecExecutionMode: 'Execution',
  runtimeSpecExecutionModeNative: 'Native',
  runtimeSpecExecutionModeWSL: 'WSL (Linux on Windows)',
  runtimeSpecWSLDistro: 'WSL distro',
  runtimeSpecWSLHint:
    'The binary path and working directory are Linux paths inside the WSL distro. The agent must allow the binary as a wsl://<distro>/<path> entry in runtime_allowed_binaries (working directories optionally in runtime_allowed_dirs). On Windows, set networkingMode=mirrored under [wsl2] in .wslconfig (then wsl --shutdown): the agent reaches the model at 127.0.0.1 from Windows, and in testing the default NAT mode did not forward that port, leaving the spec at "Starting…" until its startup timeout.',
  runtimeSpecWSLAgentUnsupported:
    'This agent does not support WSL (runtime_exec_wsl is missing). The spec is saved but not pushed to the agent.',
  runtimeSpecBinaryLinux: 'Binary path (Linux path in WSL)',
  runtimeSpecWorkDirLinux: 'Working directory (Linux path in WSL)',
  runtimeExecutionWSL: 'WSL2',
  runtimeStatusVRAMFromVM: 'VRAM attributed from the WSL VM',
  errorRuntimeSpecExecutionModeInvalid: 'The execution mode must be native or WSL.',
  runtimeSpecProcessTree: 'Process tree',
  runtimeSpecProcessTreeDirect: 'Direct (single process)',
  runtimeSpecProcessTreeJob: 'Windows job (whole process tree)',
  runtimeSpecProcessTreeHint:
    'Windows only: in job mode the agent starts the program inside a Windows job object and stops the whole process tree (e.g. strata.cmd and its children); RAM and VRAM are attributed to the whole tree. Has no effect on Linux and macOS. Requires agent 0.21.0 or newer.',
  runtimeSpecAgentNoGpuMainLast:
    'The connected agent does not report "runtime_gpu_main_last": it does not expand ${HOST_GPU_IDS_MAIN_LAST}, so the placeholder stays literal.',
  runtimeProcessTreeAgentUnsupportedWarning:
    'At least one spec uses the Windows job process tree, but this server\'s agent does not support it (it is not running on Windows or does not report the "runtime_process_tree_job" capability). It starts the spec directly, so child processes of the engine can outlive a stop. Update the agent or set the process tree to "direct".',
  runtimeProcessTreeAgentUnknownWarning:
    "At least one spec uses the Windows job process tree, but no capabilities are known yet for this server's agent (it has not reported). Whether it supports job mode can only be checked after its first report.",
  errorRuntimeSpecProcessTreeInvalid: 'The process tree mode must be "direct" or "job".',
  errorRuntimeSpecProcessTreeUnsupported:
    'This spec\'s agent does not support the job process tree: the agent is not running on Windows, its version is older than 0.21.0, or it does not report the "runtime_process_tree_job" capability. A spec already stored as job can still be saved; only the switch into job mode is refused.',
  errorRuntimeSpecWSLDistroInvalid: 'The WSL distro name is invalid.',
  errorRuntimeSpecWSLPathNotLinux:
    'In WSL mode the binary path and working directory must be absolute Linux paths.',
  errorRuntimeSpecWSLClusterUnsupported: 'Cluster specs cannot run in WSL.',
  errorRuntimeSpecDeviceBackendInvalid:
    'The device backend must be one of auto, cuda, rocm, vulkan, metal, sycl.',
  errorRuntimeSpecMemberFlagReserved:
    '-H/--host, -p/--port, -d/--device and -c/--cache are set by the agent and cannot be used in member args.',
  errorRuntimeSpecMemberVramEstimateRequired:
    'A VRAM estimate is required for every GPU whose VRAM the agent cannot measure (non-NVIDIA, except AMD on Linux with the ROCm or auto backend).',
  errorRpcMemberSpecNotFound: 'RPC member spec not found.',
  errorRpcMemberSpecRequestFailed: 'The RPC member spec request failed.',
  errorBinaryPathInvalid: 'The path must be an absolute path of at most 4096 characters.',
  errorBinaryKindInvalid: 'The kind must be one of "llama-server", "ggml-rpc-server" or "Other".',
  errorBinaryVersionInvalid: 'Version, build and commit must be at most 256 characters.',
  errorBinaryNotFound: 'Binary not found on this server.',
  errorBinaryAgentOwned: 'The agent reports this binary; only its version override can be changed.',
  errorBinaryRequestFailed: 'The binary request failed.',
  errorSettingsNetbirdDirectClusterExists:
    'A direct mesh RPC cluster exists. Switch it to relay or remove it before turning off policy management, deny-by-default or its enforcement.',
  errorServerLanAddressInvalid: 'The LAN address must be empty or an IPv4 address.',
  errorServerLanSourceInvalid: 'The LAN address source is invalid.',
  errorServerLanInterfaceRequired: 'This source needs an interface to be chosen.',
  errorClusterLanInterfaceMissing: "A member's chosen LAN interface is not reported by its agent.",
  errorClusterLanAckRequired:
    'Direct transport in a LAN cluster exposes each member\'s RPC port unauthenticated; confirm the exposure in the head\'s "RPC cluster" section.',
  errorClusterMemberInUse: 'The member is used by a cluster head.',
  rpcTab: 'RPC',
  rpcTabIntro:
    'This server as an RPC member of a llama.cpp cluster: the offer, manual member specs and the live state of the members.',
  rpcServerSettingsTitle: 'Server RPC settings',
  rpcMemberEnabledLabel: 'Offer as an automatic RPC member',
  rpcAllowedHeadGroups: 'Allowed head groups',
  rpcAllowedHeadGroupsDefault: "No selection: applies to this server's own admin groups.",
  rpcAllowedHeadGroupUnlisted: (id: string) => `Group ${id} (not visible)`,
  rpcSettingsSave: 'Save RPC settings',
  rpcSettingsSaved: 'RPC settings saved.',
  rpcSettingsNoChanges: 'No changes to save.',
  rpcManualMembersTitle: 'Manual member specs',
  rpcManualMembersEmpty: 'No manual member specs.',
  rpcMemberAdd: 'Add member spec',
  rpcMemberEditTitle: 'Edit member spec',
  rpcMemberNewTitle: 'New member spec',
  rpcMemberCpu: 'CPU member',
  rpcMemberEnabled: 'Enabled',
  rpcMemberBinary: 'Path to ggml-rpc-server (absolute)',
  rpcMemberCache: 'Enable RPC cache',
  rpcMemberBackend: 'Device backend',
  rpcMemberGpuRow: (n: number) => `GPU row ${n}`,
  rpcMemberGpuVram: 'VRAM estimate (MB)',
  rpcMemberGpuHint:
    'Without GPU rows the member runs on the CPU. The row order is the device order.',
  rpcMemberArgsHint: 'One argument per line. -H, -p, -d and -c are set by the agent.',
  rpcMemberUsedBy: 'Used by head',
  rpcMemberDeleteTitle: 'Delete member spec',
  rpcMemberDeleteBody: 'Really delete this member spec?',
  rpcMemberSaved: 'Member spec saved.',
  rpcMemberDeleted: 'Member spec deleted.',
  rpcStatusTitle: 'Running members',
  rpcStatusEmpty: 'No RPC members active.',
  rpcStatusNotHeld: 'free',
  rpcStatusHeldElsewhere: 'held',
  rpcStatusProtocol: 'Protocol',
  rpcStatusVram: 'VRAM (effective)',
  rpcStatusRam: 'RAM (effective)',
  rpcStatusBindMismatch: 'Bind mismatch',
  rpcStatusBreaches: 'Breaches',
  rpcStatusOccupancy: 'Occupancy',
  rpcStatusId: 'ID',
  rpcStatusHeadServer: 'Head server',
  rpcStatusHeadModel: 'Model name',
  agentClockOffset: 'Agent clock offset',
  agentClockOffsetUnknown: 'unknown',
  agentClockOffsetWarnLabel: 'Clock offset above 2 s',
  agentClockOffsetHelp:
    "A diagnostic: the time stamp on the agent's latest telemetry minus the gateway's receive time, transit included; positive means the agent's clock runs ahead. Energy attribution reads each host's samples by its own time stamps, so a large offset shifts the window its share is computed over. Unknown until the agent reports after a gateway start.",
  agentClockOffsetWarn:
    "Above 2 s: synchronize this host's clock (NTP), or its energy share can fall back to the estimate.",
  serverNetbirdIpLabel: 'NetBird IP (mesh)',
  serverLanAddressLabel: 'LAN address',
  serverLanAddressHelp:
    'Optional IPv4 address of this server on the LAN; the basis for LAN clusters.',
  serverLanBindOnlyLabel: 'Listen RPC members only on this address',
  serverLanBindOnlyHelp: 'Without this, LAN members listen on all addresses (0.0.0.0).',
  serverLanSourceLabel: 'LAN address source',
  serverLanSourceHelp:
    'Which address of this server LAN clusters use: automatic, an interface the agent reports, or a fixed IPv4 address.',
  serverLanSourceAuto: (address: string, iface: string) =>
    iface ? `Automatic – ${address} (${iface})` : `Automatic – ${address}`,
  serverLanSourceAutoDomain: (domain: string) => `Automatic – host name ${domain}`,
  serverLanSourceAutoNone: 'Automatic – not resolvable',
  serverLanSourceManual: 'Fixed address (manual)',
  serverLanInterfaceVirtual: 'virtual',
  serverLanInterfaceMissing: 'missing',
  serverLanFallbackWarning: (missing: string, address: string) =>
    `The chosen interface ${missing} is not reported by the agent. ${address || 'No address'} is used instead.`,
  serverLanFallbackWarningUnnamed: (target: string) =>
    `The chosen interface is not reported by the agent. ${target || 'No address'} is used instead.`,
  serverLanAgentKeyHint:
    'Interfaces are identified by name only. With an agent_key in the agent configuration the choice survives a rename.',
  serverLanNotReportedHint:
    'The agent has not reported interfaces (no agent, not yet connected, or too old). Only "Automatic" and the manual address are available.',
  serverLanAddressChangesTitle: 'Recent address changes',
  serverLanAddressChangeEntry: (
    from: string,
    to: string,
    at: string,
    cluster: string,
    relaunched: boolean,
  ) =>
    `${at}: ${from || '—'} → ${to || '—'} (${cluster}, ${relaunched ? 'cluster relaunched' : 'cluster not relaunched'})`,
  serverLanAddressChangeUnnamedCluster: 'a cluster',
  errorClusterStartFailed:
    "The cluster failed to start. The members' and the head's logs show why.",
  errorClusterUnavailable:
    'The cluster is not available right now (a member is unreachable or not ready).',
  errorClusterMemberUnused: 'A cluster member is not used by the head.',
  errorClusterAgentTooOld:
    'The agent on the head or a member is too old for RPC clusters. Update the agent.',
  errorClusterAddressUnknown: "A member's address is unknown.",
  errorClusterMemberConsentWithdrawn: "A member's consent was withdrawn.",
  errorClusterMemberDisabled: 'A member is disabled.',
  errorClusterMemberMissing: 'A member no longer exists.',
  errorClusterMemberSpecInvalid: 'The member spec is invalid.',
  errorClusterMemberUnmanaged: 'A member has no managed agent.',
  errorClusterPortUnknown: "A member's port is not known yet.",
  errorRuntimeConfigAgentFeaturesPending: 'The agent has not reported its features yet.',
  clusterTotalLabel: 'Cluster',
  clusterOwnValue: 'Own value',
  clusterBreakdown: 'Breakdown',
  clusterBreakdownFor: (axis: string, model: string) => `${axis} breakdown: ${model}`,
  clusterBreakdownHead: 'Head',
  clusterBreakdownCpu: 'CPU',
  clusterBreakdownStale: 'stale',
  clusterIncompleteTooltip: 'Lower bound: a value is missing for these members',
  clusterIncompleteHidden: 'Lower bound: a value is missing for a member you cannot see',
  clusterIncompleteHead: "Lower bound: the head's own value is missing",
  clusterIncompleteNeutral: 'Lower bound: at least this total',
  binariesTab: 'Binaries',
  binariesIntro:
    'The runtime binaries on this server (llama-server, ggml-rpc-server, vLLM and others), native or in WSL: those the agent reports (only the version can be overridden) and ones added by hand.',
  binariesEmpty: 'No binaries known.',
  binariesAdd: 'Add binary',
  binariesNewTitle: 'New binary',
  binariesEditTitle: 'Edit binary',
  binariesOverrideTitle: 'Override version',
  binariesPath: 'Path',
  binariesKind: 'Kind',
  binariesKindLlamaServer: 'llama-server',
  binariesKindRpcServer: 'ggml-rpc-server',
  binariesKindVllm: 'vLLM',
  binariesKindOther: 'Other',
  binariesColExecution: 'Execution',
  binariesVersion: 'Version',
  binariesBuild: 'Build',
  binariesCommit: 'Commit',
  binariesSource: 'Source',
  binariesSourceAgent: 'Agent',
  binariesSourceManual: 'Manual',
  binariesOverride: 'Version override (empty = use detection)',
  binariesOverrideAction: 'Override version',
  binariesOverridden: 'overridden',
  binariesEdit: 'Edit binary',
  binariesDelete: 'Remove binary',
  binariesDeleteTitle: 'Remove binary?',
  binariesDeleteConfirm: 'Remove',
  binariesVersionUnknown: 'Version unknown',
  binariesRpcProtocol: 'RPC protocol',
  binariesNotAllowed: 'Not allowed by the agent',
  binariesSaved: 'Binary saved.',
  binariesDeleted: 'Binary removed.',
  binariesLoadFailed: 'The binaries could not be loaded.',
  binaryPickerHint: "Pick from the server's inventory or type a path.",
  clusterMembersMatchingBinary: (version: string) =>
    `Members use the matching ggml-rpc-server (head binary: ${version}).`,
  clusterWithheldTitle: 'This cluster head is not sent to its agent',
  clusterStatusTitle: 'Cluster status',
  clusterStateCold: 'Not started',
  clusterStateForming: 'Cluster starting',
  clusterStateFormed: 'Cluster formed',
  clusterStateCoolingDown: 'Cluster paused after a failure',
  clusterStateInvalid: 'Cluster invalid',
  clusterPhaseMembersStarting: 'Members starting',
  clusterPhaseMembersReady: 'Members ready',
  clusterPhaseHeadStarting: 'Head starting',
  clusterPhaseFormed: 'Cluster formed',
  clusterMemberStatePending: 'pending',
  clusterMemberStateStarting: 'starting',
  clusterMemberStateReady: 'ready',
  clusterMemberStateHeld: 'held',
  clusterMemberStateFailed: 'failed',
  clusterStatusMemberHidden: (n: number) => `Member ${n} (not visible)`,
  clusterStatusHead: 'Head',
  clusterStartRequested: 'Start requested…',
  clusterCooldownUntil: (time: string) => `Next start possible from ${time}`,
  clusterLastFailure: (code: string, where: string) => `Last failure (${where}): ${code}`,
  clusterBreachesTitle: 'Member policy breaches',
  clusterBreachPeer: (member: string, peer: string, at: string) => {
    const details = (at ? [peer, at] : [peer]).join(', ');
    return `${member}: a peer it does not allow connected (${details})`;
  },
  clusterBreachForeignHold: (member: string, at: string) => {
    const since = at ? ` (since ${at})` : '';
    return `${member}: held by another head${since}`;
  },
  clusterBreachHidden: (member: string) => `${member}: a breach was reported`,
  clusterBreachOther: (member: string, kind: string) => `${member}: breach (${kind})`,
  clusterAddressChangesTitle: 'Address changes',
  clusterAddressChangeMember: (
    server: string,
    from: string,
    to: string,
    at: string,
    relaunched: boolean,
  ) =>
    `${server}: LAN address ${from || '—'} → ${to || '—'} (${at}${relaunched ? ', relaunched' : ', not relaunched'})`,
  clusterAddressChangeHead: (
    server: string,
    from: string,
    to: string,
    at: string,
    relaunched: boolean,
  ) =>
    `Head ${server}: LAN address ${from || '—'} → ${to || '—'} (${at}${relaunched ? ', relaunched' : ', not relaunched'})`,
  clusterBreachesCount: (n: number) => `Breaches: ${n}`,
  clusterPeaksTitle: 'Stored peaks above budget',
  clusterPeaksHint:
    "These members' next start is refused until the budget is raised, the split changed or the stored usage reset.",
  clusterPeakVram: (member: string, gpu: number, storedMb: number, ceilingMb: number) =>
    `${member}, GPU ${gpu}: ${storedMb} MB VRAM stored, limit ${ceilingMb} MB (the GPU budget, or the card's memory without one)`,
  clusterPeakRam: (member: string, storedMb: number, ceilingMb: number) =>
    `${member}: ${storedMb} MB RAM stored, host memory ${ceilingMb} MB`,
  clusterPeakHidden: (member: string) => `${member}: a stored peak is above its budget`,
  clusterPeaksCount: (n: number) => `Above budget: ${n}`,
  runtimeStopClusterTitle: (name: string) => `Stop ${name}?`,
  runtimeStopClusterBody:
    'The head is stopped. Without the option below, the members keep running for a short while.',
  runtimeStopMembersToo: 'Stop the members too',
  errorClusterConfigUnacknowledged:
    'The agent did not acknowledge the cluster configuration. Check the agent and the gateway.',
  errorClusterHeadDisabled: 'The cluster head is disabled.',
  errorClusterStartCancelled: 'The cluster start was cancelled.',
  errorClusterStopping:
    'The cluster is being stopped. It can be started again once the stop finished.',
  clusterBreakdownHiddenCount: (n: number) =>
    n === 1
      ? '1 member you cannot see is in the totals only'
      : `${n} members you cannot see are in the totals only`,
  errorClusterHeadUnsupported:
    'This model is a llama.cpp RPC cluster head, which loads and benchmarks do not support yet. It starts with its members when a request needs it.',
  errorClusterMemberLost:
    'The cluster lost a member and was stopped; it starts again after the cooldown.',
  errorClusterHeadCrashed:
    'The cluster head ended unexpectedly; it starts again after the cooldown.',
  errorClusterMemberNotFound: 'This server is no member of this cluster head.',
  errorBenchmarkVramClusterMemberHeld:
    'A llama.cpp RPC cluster uses a member on this server. Stop that cluster (head first) and run the measurement again.',
  errorRuntimeDeviceBackendMismatch: "The chosen device backend does not match this server's GPUs.",
  errorRuntimeGPUVendorBackendMismatch:
    "The chosen device backend does not match this server's GPU vendors.",
  errorRuntimeVulkanMappingUnavailable:
    'The chosen GPUs cannot be mapped to Vulkan devices on this server.',
  errorRuntimeVulkanVisibleDevicesRequired:
    'Vulkan on a server with several GPU vendors needs the GGML_VK_VISIBLE_DEVICES environment variable.',
  errorGPUVendorBackendMismatch:
    'The chosen device backend does not match the vendors of the selected GPUs.',
  errorVulkanVisibleDevicesRequired:
    'Vulkan on a server with several GPU vendors needs GGML_VK_VISIBLE_DEVICES to be set.',
  errorGPUVendorInvalid: 'The GPU vendor is invalid (allowed: nvidia, amd, apple).',
  errorGPUVendorUnsupported: 'This server does not support GPU vendors in the configuration yet.',
  errorClusterMemberAmbiguous:
    'The cluster member is ambiguous; the member position must be given.',
  runtimeBackendResolvesTo: (backend: string) => `auto → ${backend}`,
  runtimeBackendMismatchHint:
    'This backend does not fit the vendors of the selected GPUs and is refused at start.',
  hardwareGpuVendor: 'Vendor',
  hardwareVulkanOrdinal: 'Vulkan device',
  hardwareVramMeasurable: 'VRAM measurable via',
  gpuLegacyMappedNote: (vendor: string) =>
    `Existing GPU entries of this server were assigned to the vendor ${vendor}.`,
  gpuLegacyMappedDismiss: 'Got it',
  clusterMemberSameServerNote:
    "This member runs on the head's server and is therefore addressed over the loopback address (127.0.0.1).",
  errorRuntimeRpcDeviceCountMismatch:
    'The RPC server reports a different number of devices than configured.',
  errorRuntimeRpcUnsupportedBuild: 'This binary was built without RPC support.',
  errorRuntimeClusterVersionMismatch: "The head's and the member's versions do not match.",
  errorRuntimeClusterMemberUnreachable: 'A cluster member was unreachable before the head started.',
  errorRuntimeBindMismatch: 'The RPC server is not listening on the configured address.',
  errorRuntimeClusterNotReady:
    'The cluster head only starts through a cluster start; the members are not ready yet.',
  errorRuntimeInstanceBusy: 'The instance is busy and is not stopped right now.',
  errorRuntimeCachePurgeFailed: "The member's RPC cache could not be purged.",
  clusterWarnRpcDevicesNotFirst: 'The RPC devices are not first in the device list.',
  clusterWarnMmdevMissing:
    'No device is set for the multimodal projector (--mmproj-device is missing).',
  clusterWarnCpuMemberWithoutTensorSplit:
    'A CPU member without --tensor-split may get too much or nothing.',
  clusterWarnSharedHostWithoutEstimate:
    'A member shares its host with other models without a VRAM estimate.',
  clusterWarnBudgetBelowDevice: "A member's GPU budget is below the device's memory.",
  clusterWarnGpuOverlap:
    "A member's GPUs overlap with those of other members or models on the same server.",
  clusterWarnRelayMeshDenyOff:
    'Relay in the mesh without deny-by-default on does not protect members from other peers.',
  clusterWarnMemberVersionUnknown:
    "A member binary's version is unknown; the match with the head is unchecked.",
  // The cluster head editor of a llama.cpp launch spec.
  clusterTitle: 'RPC cluster',
  clusterIntro:
    'As a cluster head this llama.cpp spec offloads part of the model to ggml-rpc-server members on other servers.',
  clusterEnabledLabel: 'Run as a cluster head',
  clusterRpcHint:
    'A cluster head needs ${RPC_SERVERS} exactly once: as the two lines "--rpc" and "${RPC_SERVERS}" in args, or as LLAMA_ARG_RPC=${RPC_SERVERS} in env.',
  clusterDeviceBackend: 'Device backend',
  clusterDeviceBackendHint:
    'Decides which device names ${DEVICES} and ${FIRST_LOCAL_DEVICE} resolve to (for example CUDA0 or Vulkan0).',
  clusterMemberMode: 'Member mode',
  clusterMemberModeAutomatic: 'Automatic: pick servers and GPUs here',
  clusterMemberModeManual: 'Manual: a member spec on the server',
  clusterModeSwitchTitle: 'Switch member mode',
  clusterModeSwitchBody:
    'Switching replaces the member list: every current member is removed. A running cluster is stopped on save.',
  clusterModeSwitchConfirm: 'Switch mode',
  clusterNetwork: 'Network',
  clusterDefaultOption: (value: string) => `Default (${value})`,
  clusterDefaultOptionUnknown: 'Default (decided on save)',
  clusterNetworkMesh: 'Mesh (NetBird)',
  clusterNetworkLan: 'LAN (no NetBird)',
  clusterNetworkReasonMesh:
    'The default is mesh: the head and every member have NetBird with a tracking group and a known mesh IP.',
  clusterNetworkReasonLan:
    'The default is LAN: not every server involved has NetBird with a tracking group and a known mesh IP.',
  clusterNetworkReasonUnknown:
    'The default is decided on save: mesh when the head and every member have NetBird with a known mesh IP, else LAN.',
  clusterLanAddressHint:
    'On a LAN the head dials each member at its LAN address: the "LAN address" field in the server form (Servers → Edit), else the server\'s domain. Servers with NetBird always need the LAN address.',
  clusterLanAddressHeadMissing:
    'This server has NetBird but no LAN address: enter one under "LAN address" in the server form, or a LAN cluster is refused.',
  clusterTransport: 'Transport',
  clusterTransportDirect: 'Direct',
  clusterTransportRelay: 'Relay',
  clusterTransportReasonMeshDirect:
    'The default is direct: the NetBird policies the gateway manages let only the head reach the members.',
  clusterTransportReasonMeshRelay:
    'The default is relay: direct transport in the mesh needs NetBird policy management with deny-by-default enforced and the Default policy disabled.',
  clusterTransportReasonLan: 'On a LAN, direct is the default.',
  clusterTransportReasonUnknown: 'The default is decided on save from the network.',
  clusterTransportExplain:
    "Direct: the head connects straight to the member's RPC port, the fastest path. Relay: the member's agent accepts the connection and lets only this head through; one more hop, but limited to exactly one head.",
  clusterLanAckTitle: 'Expose RPC ports on the LAN',
  clusterLanAckBody:
    "With direct transport on a LAN, each member's RPC port is reachable unauthenticated on all of the member's interfaces (or on its bind address). Anyone who reaches it can allocate memory and run graphs on the member's devices. Relay or a bind address narrows this.",
  clusterLanAckConfirm: 'Confirm exposure',
  clusterLanAckGiven: 'The exposure of the RPC ports on the LAN is confirmed.',
  clusterLanAckMissing: 'Direct transport on a LAN needs the exposure confirmed.',
  clusterLanAckReview: 'Review exposure …',
  clusterLanAckWithdraw: 'Withdraw confirmation',
  clusterMembers: 'Members',
  clusterMembersHint:
    'The order is the --rpc order: it decides the device names RPC0, RPC1, … and the --tensor-split positions.',
  clusterMembersEmpty: 'No members yet.',
  clusterMemberHidden: 'A member on a server you cannot see',
  clusterMembersLocked:
    "A member runs on a server you do not manage: the members, mode, network, transport and the head's binary can only be changed by someone who manages every member server. Your rights on the head are enough to turn the cluster off, and the head's other fields stay editable too.",
  errorClusterHeadBinaryLocked:
    "The head's binary cannot change while a member runs on a server you do not manage: a switch checks every member's version again.",
  clusterMemberHardwareFailed: "This server's hardware details could not be loaded.",
  clusterMemberHardwareUnavailable: 'This server has no hardware report yet.',
  clusterMemberAdd: 'Add member',
  clusterMemberServer: 'Server',
  clusterMemberSpec: 'Member spec',
  clusterMemberSpecPick: 'This server has several free member specs; pick one.',
  clusterMemberAddConfirm: 'Add',
  clusterCandidatesEmptyAutomatic:
    'No server is available. It needs RPC membership in its runtime settings ("RPC" tab) and a ggml-rpc-server of the head binary\'s RPC protocol or version, one of which must be known.',
  clusterCandidatesEmptyManual:
    'No server is available. It needs a free, enabled member spec ("RPC" tab) that admits this head.',
  clusterCandidatesFailed: 'The possible member servers could not be loaded.',
  clusterCandidateRejected: 'not selectable',
  clusterRejectProtocolMismatch: (member: string, head: string) =>
    `protocol ${member} vs head ${head}`,
  clusterRejectBuildMismatch:
    'The ggml-rpc-server build differs from the head binary (no protocol known).',
  clusterRejectVersionUnknown:
    'The versions cannot be compared (no protocol, no comparable build).',
  clusterRejectNoRpcBinary: 'No usable native ggml-rpc-server.',
  clusterMemberNoMatchingRpcBinary:
    "This server has no ggml-rpc-server of the head binary's RPC protocol or version; the head cannot be saved like this.",
  clusterMemberNotOffered:
    'This server does not offer RPC membership to this head (the server\'s "RPC" tab); the head cannot be saved like this.',
  clusterMemberVersionMismatch:
    "This member spec's binary speaks another RPC protocol or is another version than the head binary; the head cannot be saved like this.",
  clusterMemberSpecNotOffered:
    'This member spec is no longer available to the head (disabled, its consent withdrawn, or taken by another head); the head cannot be saved like this.',
  clusterMemberRemove: 'Remove member',
  clusterMemberGpus: 'GPUs (order = device order in the member)',
  clusterMemberGpuAdd: 'Add GPU',
  clusterMemberGpuRemove: 'Remove GPU',
  clusterMemberNoGpusReported: 'This server reports no GPUs.',
  clusterMemberThreads: 'Threads (-t, 0 = default)',
  clusterMemberRamEstimate: 'RAM estimate (MB)',
  clusterMemberMeasured: 'measured',
  clusterMemberPort: 'Port',
  clusterWarnings: 'Cluster notes',
  clusterTotals: 'Cluster total',
  clusterTotalsLowerBound: 'at least, not every part is known',
  clusterMemberResetUsage: 'Reset stored usage',
  clusterMemberResetUsageTitle: (name: string) => `Reset the stored usage of ${name}?`,
  clusterMemberResetUsageBody:
    "This member's measured VRAM and RAM are discarded; its estimates apply until the next measurement. A stored peak above its budget then no longer refuses its next start.",
  clusterMemberResetUsageConfirm: 'Reset',
  clusterColdStart: (seconds: number) =>
    `A cold start starts every member first, then the head; it can take as long as the head's startup timeout (${seconds} s) plus the slowest member's. The head's startup timeout must be set.`,
  clusterDeviceOrderHint:
    'The RPC devices belong first in the device list (--device ${DEVICES} orders them so): the output layer lands on the last device and --fit fills from the back, so both stay local.',
  clusterMmdevHint:
    'The device list starts with RPC devices: for a vision model set -mmdev ${FIRST_LOCAL_DEVICE}, or the projector lands on RPC0.',
  clusterNoDeviceListHint: 'Without a device list llama.cpp puts the RPC devices first itself.',
  // Portal chat image generation (task 8): the chat run lifecycle's own
  // codes, the mapping capability-form refusal, and the four images.* codes
  // now reachable from a chat run. See format.ts's errorLabelByCode for the
  // exact wire codes each key answers.
  // NOT "download the image": on both paths that raise this code nothing was
  // stored, and the run withholds the image parts from its terminal event
  // when the commit failed (finishRunWithParts), so there is nothing on
  // screen to save either.
  errorChatTooLarge:
    'The chat is too large to save, so this turn was not stored. Start a new chat and try again.',
  // The 404 every chat endpoint answers for a chat that is gone. Reachable
  // from every writer (save, send, rename, delete), typically from a tab
  // that still has the chat open after it was deleted elsewhere — hence the
  // reload hint.
  errorChatNotFound:
    'This chat no longer exists. It was probably deleted elsewhere. Please reload.',
  // The run itself succeeded and the turn IS on the server, but this tab
  // could not fetch the authoritative copy back. It therefore stops saving
  // this chat (a PUT full-replaces the stored document) until it is reloaded.
  errorChatTranscriptStale:
    "This chat's saved history could not be loaded. Your response is on the server, but this tab will not save the chat again until you reload.",
  errorChatRunActive: 'A response is already running for this chat. Please wait until it finishes.',
  errorChatRunLimit: 'Too many responses are running at once. Please wait for one to finish.',
  errorMappingReasoningUnsupportedKind:
    'Reasoning levels apply only to llama.cpp, vLLM, llama-swap and Strata mappings.',
  errorMappingCapabilityReserved:
    '"live_progress" cannot be set to "no", and "speculation_observed" accepts no manual verdict at all — an empty verdict resets either.',
  errorMappingMetricInvalid:
    'A metric value is invalid: no metric may be negative, no whole-number metric may exceed 2147483647, and the real-time concurrency is a whole number that is saved only together with its limit (Performance, Resources or Cap reached).',
  errorChatRunTimeout: 'This response took too long and was stopped. Please try again.',
  // The request never left the gateway (marshalling, request construction,
  // or the loopback call itself). The Go error names the internal address
  // and stays in the log; this says what the user can do about it.
  errorChatRunImageDispatchFailed:
    'Image generation could not be started. Please try again, or contact an administrator if this continues.',
  errorChatRunNoImage: 'No image was generated. Please try again.',
  errorChatRunImageFormatUnknown:
    "The generated image's format could not be determined. Please try again.",
  errorChatRunImageResponseUnreadable:
    'The image generation response could not be read. Please try again.',
  errorChatRunCommitFailed: 'The response could not be saved. Please try again.',
  // The store write did not return in time (chatRunCommitTimeout, 30 s): the store is
  // slow or wedged and the turn may or may not have landed. So this says neither "please
  // try again" (an immediate retry likely meets the same wall) nor "was not saved" (the
  // run cannot know), but to check what actually was saved.
  errorChatRunCommitTimeout:
    'Saving took too long, so this turn may not have been stored. Reload the page to check what was saved.',
  errorImagesPromptRequired: 'Image generation needs a text prompt. Please enter a description.',
  errorImagesStreamUnsupported: 'Image generation does not support streaming.',
  errorImagesResponseFormatUnsupported: 'Unsupported response format for image generation.',
  errorImagesUpstreamError: 'The image generation server reported an error. Please try again.',
  // Image editing (ADR-043 R1): the two refusals of /v1/images/edits a portal run
  // can reach, and the run code for a source image that cannot be read. The
  // server's text stays English; this says what the user can do.
  errorImagesImageRequired: 'An image edit needs a source image. Please attach an image.',
  errorImagesEditUnavailable:
    'This server cannot edit images right now: its agent does not support image editing yet, or it has not reported in since the gateway restarted. Please try again shortly, or contact an administrator.',
  errorChatRunImageSourceUnreadable:
    'The attached image or mask could not be read. Please attach it again.',
  errorChatRunImageSourceUnsupported:
    'Only PNG and JPEG images can be edited. Set the image format to PNG or JPEG and regenerate the image first.',
  // The two refusals of /v1/images/edits only a mask can cause: a mask that does
  // not fit the image (another size, past the maximum, no transparent area) and a
  // format that cannot be read (a mask that is not a PNG; with a mask the source
  // image must be a PNG or JPEG too).
  errorImagesMaskInvalid:
    'The mask does not fit the image: it must be exactly the same size as the source image (at most 16 megapixels) and have at least one transparent area that marks the region to edit.',
  errorImagesEditUnsupportedFormat:
    'This format is not supported for image edits: a mask must be a PNG whose transparent area marks the region to edit, and with a mask the source image must be a PNG or JPEG.',
  // Chat binary payload store: images live outside the transcript, and a run
  // is refused before it starts when an uploaded or edited image cannot be
  // stored or read. Wire codes: see format.ts (errorLabelByCode).
  errorImagesBlobTypeUnsupported:
    'This image is in an unsupported format. Allowed formats are PNG, JPEG, WebP and GIF.',
  errorImagesBlobTooLarge:
    'This image is too large. Please use a smaller image or reduce its resolution.',
  errorImagesBlobNotOwned:
    'An image in the history does not belong to this chat. Please reload the page and try again.',
  errorChatRunHistoryTooLarge:
    'The images in this conversation are too large to send to the model. Remove some older images from the conversation and try again.',
  // Speech in the chat (#248): the run codes of a speech run (chat_runs_audio.go)
  // and the speech.* codes of /v1/audio/speech a run can reach -- the namesakes of
  // the image codes above, worded about speech. Wire codes: see format.ts
  // (errorLabelByCode).
  // The request never left the gateway; the Go error names the internal address
  // and stays in the log.
  errorChatRunSpeechDispatchFailed:
    'Speech synthesis could not be started. Please try again, or contact an administrator if this continues.',
  errorChatRunNoAudio: 'No audio was generated. Please try again.',
  // Three causes, so worded neutrally: the response body could not be read to its end, it
  // was not labelled as WAV (an HTML error page, another audio format), or a streamed
  // synthesis ended before its completion (a cut stream is never stored as a finished reply).
  errorChatRunSpeechResponseUnreadable:
    'The speech synthesis response could not be read to its end. Please try again.',
  // The run stops BEFORE sending anything when the advanced fields name a field it
  // owns (case-insensitive). The text names the control by its label
  // (chatSpeechAdvanced).
  errorChatRunSpeechReservedField:
    'The advanced fields of this chat contain a reserved field (model, input, stream, stream_format or response_format). The request was not sent. Remove the field under "Advanced" and try again.',
  // The synthesized audio exceeds the total a turn may store; nothing was committed (a clip
  // with its tail cut off would pass for the whole reply). The same text meets the same cap
  // on a retry, so this says what to change (a shorter text), not a bare "please try again".
  errorChatRunAudioTooLarge:
    'This audio answer is too long to store, so this turn was not saved. Use a shorter text.',
  errorSpeechInputRequired:
    'Speech synthesis needs text to speak. Please enter the text to be spoken.',
  errorSpeechResponseFormatUnsupported:
    'Unsupported response format for speech synthesis. Only WAV is supported.',
  // Hardly reachable from the portal any more: the run sets stream and stream_format itself
  // (both are reserved and refused earlier). Kept as the fallback should the endpoint refuse
  // the streaming request after all.
  errorSpeechStreamUnsupported:
    'The speech synthesis endpoint refused the streaming request. Turn streaming off for this chat and try again.',
  errorSpeechUpstreamError: 'The speech synthesis server reported an error. Please try again.',
  // Transcription in the chat (#249): the run codes of a transcription run
  // (chat_runs_transcription.go) and the transcription.* codes of
  // /v1/audio/transcriptions a run can reach -- the counterparts of the speech codes
  // above, worded for the opposite direction: audio goes in, a transcript comes out.
  // Wire codes: see format.ts (errorLabelByCode).
  // The request never left the gateway; the Go error names the internal address
  // and stays in the log.
  errorChatRunTranscriptionDispatchFailed:
    'The transcription could not be started. Please try again, or contact an administrator if this continues.',
  // The run sends NOTHING when the attached audio cannot be read as an audio file (it
  // never transcribes a different clip than the one attached).
  errorChatRunTranscriptionSourceUnreadable:
    'The attached audio could not be read. Please attach it again or record it again.',
  // Either the response body could not be read to its end, or it was not the expected
  // JSON holding the transcript (an HTML error page, a proxy's own reply).
  errorChatRunTranscriptionResponseUnreadable:
    'The transcription response could not be read. Please try again.',
  // A valid reply with no text: silence, noise, or a model that heard no speech. An
  // error rather than an empty reply, so the message does not look like a defect.
  errorChatRunNoTranscript:
    'No speech was detected in the audio, so there is no text. Check the audio and try again with a different or a new recording.',
  // The run stops BEFORE sending anything when the advanced fields name a field it
  // owns (case-insensitive). The text names the control by its label
  // (chatTranscriptionAdvanced).
  errorChatRunTranscriptionReservedField:
    'The advanced fields of this chat contain a reserved field (model, file, response_format or stream). The request was not sent. Remove the field under "Advanced" and try again.',
  errorTranscriptionFileRequired:
    'Transcription needs an audio file. Please attach audio or record some.',
  errorTranscriptionResponseFormatUnsupported:
    'Unsupported response format for transcription. Only JSON is supported.',
  // The code now covers only a stream that is not a boolean and any stream_format;
  // stream=true itself is valid for a streaming model. Reachable from the portal only
  // through a stream_format field in the advanced fields (stream itself is reserved and
  // refused earlier).
  errorTranscriptionStreamUnsupported:
    "Invalid streaming option for transcription: stream must be a boolean, and stream_format is not supported (a streamed transcript is relayed in the model's own event format). If present, remove the stream_format field from the advanced fields.",
  // The target is an agent that has not declared multipart_proxy (older than 0.9.0, or
  // not reported since the gateway restarted).
  errorTranscriptionUnavailable:
    'This server cannot transcribe audio right now: its agent does not support transcription yet, or it has not reported in since the gateway restarted. Please try again shortly, or contact an administrator.',
  errorTranscriptionUpstreamError: 'The transcription server reported an error. Please try again.',
  // Fix round, finding 1: the nine codes completionErrorResponse /
  // completionErrorCode can now surface from a chat run's own text path
  // (see format.ts's own comment on this block for why).
  errorRoutingNoHealthyHost:
    'No server is currently available for this model. Try again in a moment, or contact an administrator if this continues.',
  errorRoutingNoModelRoute:
    'This model has no server configured to handle it. Please contact an administrator.',
  errorRoutingModelNotCapable:
    'This model does not support what was requested. Try a different model.',
  errorRoutingAdmissionQueueFull: 'The server is overloaded right now. Please try again shortly.',
  errorRoutingAdmissionQueueTimeout:
    'The request waited too long for free capacity and was stopped. Please try again.',
  errorProviderUnavailable: 'The model server is unavailable right now. Please try again shortly.',
  errorProviderTimeout: 'The model server took too long to respond. Please try again.',
  errorProviderInvalidResponse:
    'The model server returned a response the gateway could not understand.',
  errorModelNotAllowed:
    'This token is not allowed to use the selected model. Choose a different model, or ask an administrator for access.',
  agentToken: 'Server-Reporting-Agent',
  agentTokenIntro:
    "Gateway-owned token the reporting agent uses to report this server's telemetry.",
  agentTokenNone: 'No token generated yet.',
  agentTokenGenerate: 'Generate token',
  agentTokenRotate: 'Rotate token',
  agentTokenRevoke: 'Revoke token',
  agentTokenRevokeConfirm: 'Revoke the reporting token?',
  agentTokenPrefix: 'Prefix',
  agentTokenLastUsed: 'Last seen',
  agentTokenReveal: 'Secret shown once — copy it now:',
  agentTokenCopy: 'Copy secret',
  agentTokenEndpointHint: 'Telemetry endpoint:',
  agentTokenNever: 'never',
  agentDownloadHeading: 'Download agent',
  agentDownloadEmpty: 'No agent binaries available. Deploy with BUILD_AGENTS=true.',
  agentDownloadButton: 'Download',
  agentDownloadVersion: 'Version',
  agentDownloadChecksum: 'Checksum',
  agentDownloadSelectSystem: 'Select system',
  agentDownloadCopyCurl: 'Copy curl command',
  agentDownloadMeshNote: 'URL uses the NetBird DNS name (reachable only over the mesh).',
  agentDownloadConfig: 'Download server-agent.json',
  macGatekeeperHint: (file: string) =>
    `macOS blocks unsigned programs downloaded in the browser (Gatekeeper). Use the terminal command above instead – curl sets no quarantine attribute. If you downloaded the file in the browser anyway: the browser does not save it as executable, so run \`chmod +x ${file}\` in a terminal in the download folder, then run \`xattr -d com.apple.quarantine ${file}\` or, after the first launch attempt, choose "Open Anyway" under System Settings → Privacy & Security.`,
  connectHeading: 'Connect applications',
  connectIntro:
    'gateway-connect connects Claude Desktop, Claude Code and Codex to this gateway. The terminal command downloads the program and gateway-connect.json and starts it; alternatively download both in the browser.',
  connectEmpty: 'Not built yet. Deploy with BUILD_AGENTS=true.',
  connectDownloadProgram: 'Download program',
  connectDownloadConfig: 'Download configuration',
  connectNoGatewayUrl:
    'The gateway URL is not configured, so the configuration file cannot be downloaded.',
  connectTerminalLabel:
    'Terminal command: asks for your own API token without showing it; it stays out of the shell history and the process list.',
  connectWindowsHint: 'Windows SmartScreen may block the program: choose "More info → Run anyway".',
  connectQuitHint: 'Quit the respective application completely before setup.',
  serverAgentPresenceTimeoutLabel: 'Agent presence timeout',
  serverAgentPresenceTimeoutDefault: 'Default (system setting)',
  serverAgentPresenceTimeoutCustom: 'Custom',
  serverAgentPresenceTimeoutSecondsLabel: 'Timeout (seconds)',
  serverAgentPresenceTimeoutNote:
    'Uses the value from the system settings (follows changes there automatically).',
  serverAgentPresenceTimeoutCurrent: 'Current',
  serverAgentPresenceTimeoutSaved: 'Agent presence timeout saved.',
  errorAgentTokenConflict: 'Agent token conflict',
  errorAgentTokenRequestFailed: 'Agent token request failed',
  system: 'System',
  systemIntro: 'System-wide settings (system admin only).',
  systemAppearanceTitle: 'Appearance & language',
  systemAppearanceIntro: 'Portal appearance and default language.',
  systemCaptureTitle: 'Communication capture',
  systemCaptureIntro: 'Whether and how long request and response contents are stored.',
  systemThemeLabel: 'Portal theme',
  systemThemeNote:
    'The selected theme applies portal-wide and takes effect immediately (other users on next load).',
  systemLanguageLabel: 'Default language',
  systemLanguageNote: 'Applies to the login screen and as the default.',
  captureRetentionLabel: 'Payload capture retention (days)',
  captureRetentionNote: 'Encrypted captures older than this are deleted automatically (1–365).',
  captureRetentionError: 'Enter a whole number between 1 and 365.',
  captureEnabledLabel: 'Capture communications (global)',
  captureEnabledNote:
    'Turns off new payload captures system-wide; existing captures stay viewable and deletable. The per-token opt-in is still required on top of this.',
  captureOverrideLabel: 'Force capture (override opt-in)',
  captureOverrideNote:
    "Stores the communication of every request even without the token's «Log communication» flag. The global «Capture communication» switch stays authoritative.",
  systemHealthTitle: 'Server health',
  healthIntervalLabel: 'Health check interval (s)',
  healthIntervalNote: 'Interval of the per-application reachability probe (5–3600 seconds).',
  healthIntervalError: 'Enter a whole number between 5 and 3600.',
  settingsAgentPresenceTimeoutLabel: 'Agent presence timeout (s)',
  settingsAgentPresenceTimeoutNote:
    'Time window within which a reporting agent counts as active (3–3600 seconds). Overridable per server.',
  settingsAgentPresenceTimeoutError: 'Enter a whole number between 3 and 3600.',
  totpModeLabel: 'Two-factor mode',
  totpModeNote: 'Controls whether users can or must use TOTP.',
  totpModeOff: 'Off',
  totpModeOptional: 'Optional',
  totpModeRequired: 'Required',
  settingsRouteAffinityTitle: 'Session routing',
  settingsRouteAffinityModeLabel: 'Affinity by session',
  settingsRouteAffinityModeNote:
    'Whether the detected session id keeps requests on the same AI server (sticky session). The Activity display is always on regardless.',
  settingsRouteAffinityModeClient: 'Session-based (new)',
  settingsRouteAffinityModeLegacy: 'Explicit header only (legacy)',
  settingsVisionSectionTitle: 'Vision',
  settingsVisionProbeMode: 'Vision detection',
  settingsVisionProbeModeAccept: 'Acceptance (image accepted)',
  settingsVisionProbeModeVerify: 'Verify content',
  settingsEnergyTitle: 'Energy',
  settingsEnergyPricePerKwh: 'Default price (per kWh)',
  settingsEnergyPue: 'Default PUE',
  settingsEnergyWhPerToken: 'Default Wh/token',
  errorSystemPriceOverridesInvalid:
    'Invalid model price list: each model needs non-negative input and output prices',
  errorPriceListInvalid: 'The price list contains no usable models',
  errorPriceListTooLarge: 'The price list exceeds the 20 MB limit',
  errorPriceListFetchFailed: 'The price list could not be loaded from the source URL',
  errorPriceListUnavailable: 'This deployment cannot store a price list',
  errorPriceListFailed: 'The price list operation failed',
  errorPriceListOverridesUnreadable:
    'The stored model price overrides cannot be read. Clear them to start over.',
  errorSystemPricingSourceUrlInvalid: 'The price list URL must be an absolute http or https URL',
  settingsModelPricesModel: 'Model',
  settingsModelPricesInput: 'Input',
  settingsModelPricesOutput: 'Output',
  settingsModelPricesCacheRead: 'Cache read',
  settingsModelPricesCacheWrite: 'Cache write',
  settingsPriceBrowserOpen: 'Models & prices',
  settingsPriceBrowserOverrideCount: (count: number) =>
    count === 1 ? '1 override active' : `${count} overrides active`,
  settingsPriceBrowserTitle: 'Models & prices (USD per 1M tokens)',
  settingsPriceBrowserSearch: 'Search models',
  settingsPriceBrowserOverridesOnly: 'Overrides only',
  settingsPriceBrowserAbove200k: '>200k in/out',
  settingsPriceBrowserState: 'State',
  settingsPriceBrowserOverrideChip: 'Override',
  settingsPriceBrowserList: (text: string) => `List: ${text}`,
  settingsPriceBrowserNoPrice: 'no price',
  settingsPriceBrowserCacheFallback: 'as input',
  settingsPriceBrowserBareHint: (name: string) =>
    `Requests without the prefix use the row '${name}'`,
  settingsPriceBrowserDatedHint: (ids: string) =>
    `Does not apply to requests for the listed versions (${ids}); override those rows instead`,
  settingsPriceBrowserFieldFor: (label: string, model: string) => `${label} for ${model}`,
  settingsPriceBrowserActions: 'Actions',
  settingsPriceBrowserStagedSummary: (changed: number, removed: number, added: number) =>
    [
      changed > 0 ? `${changed} changed` : '',
      removed > 0 ? `${removed} removed` : '',
      added > 0 ? `${added} added` : '',
    ]
      .filter(Boolean)
      .join(', '),
  settingsPriceBrowserClearOverrides: 'Clear stored overrides',
  settingsPriceBrowserClearOverridesTitle: 'Clear stored overrides?',
  settingsPriceBrowserClearOverridesBody:
    'All stored model price overrides are removed. This cannot be undone; you can copy the stored value from the system settings first. The price list stays unchanged.',
  settingsPriceBrowserCleared: 'Stored overrides cleared',
  settingsPriceBrowserEdit: 'Edit',
  settingsPriceBrowserApply: 'Apply',
  settingsPriceBrowserEditCancel: 'Discard input',
  settingsPriceBrowserRemoveOverride: 'Remove override',
  settingsPriceBrowserAddModel: 'Add model',
  settingsPriceBrowserEmpty: 'No models',
  settingsPriceBrowserClose: 'Close',
  settingsPriceBrowserSaved: 'Overrides saved',
  settingsPriceBrowserNoLongTier: 'no long-context tier',
  settingsPriceBrowserDiscardTitle: 'Discard unsaved changes?',
  settingsPriceBrowserDiscard: 'Discard',
  settingsPriceBrowserInvalid:
    'Each row needs a unique model name plus a non-negative input and output price.',
  settingsPriceListTitle: 'Price list',
  settingsPriceListIntro:
    'The price list for vendor models. Without a list of your own the built-in LiteLLM snapshot applies; a loaded list replaces it, and your own model prices (overrides), which you maintain under “Models & prices”, still take precedence.',
  settingsPriceListSourceBuiltin: (ref: string, date: string) =>
    `Built-in: LiteLLM ${ref}, as of ${date}`,
  settingsPriceListSourceUrl: (ref: string, date: string) => `Loaded from ${ref} on ${date}`,
  settingsPriceListSourceUpload: (ref: string, date: string) =>
    ref ? `Uploaded: ${ref} on ${date}` : `Uploaded on ${date}`,
  settingsPriceListModelCount: (count: number) => `${count} models`,
  settingsPriceListSourceUrlLabel: 'Source URL',
  settingsPriceListSourceUrlHelp:
    'Fetched only when you click, never automatically. Empty = LiteLLM (GitHub).',
  settingsPriceListLoad: 'Load now',
  settingsPriceListUpload: 'Upload file',
  settingsPriceListReset: 'Reset to built-in',
  systemCurrencyFactor: 'USD per EUR',
  systemCurrencyFactorHelp: 'Conversion factor: how many USD per 1 EUR (0 = hide USD options).',
  smtpTitle: 'Email / SMTP',
  smtpIntro: 'SMTP access for emailing activation links.',
  smtpEnabledLabel: 'Enable email delivery',
  smtpEnabledNote:
    'When enabled, the activation link is emailed on user create and re-invite. Host, port and from-address are then required.',
  smtpHostLabel: 'Host',
  smtpPortLabel: 'Port',
  smtpPortError: 'Enter a port between 1 and 65535.',
  smtpUsernameLabel: 'Username (optional)',
  smtpPasswordLabel: 'Password',
  smtpPasswordSetPlaceholder: 'set',
  smtpPasswordNote: 'Leave blank to keep the stored password. It is never returned.',
  smtpPasswordClear: 'Clear password',
  smtpFromLabel: 'From address',
  smtpFromNameLabel: 'From name (optional)',
  smtpTlsModeLabel: 'TLS mode',
  smtpTlsStartTls: 'STARTTLS',
  smtpTlsSsl: 'SSL/TLS (implicit)',
  smtpTlsNone: 'No encryption',
  smtpTestButton: 'Send test email',
  smtpTestToLabel: 'Test recipient (optional)',
  smtpTestSuccess: 'Test email sent.',
  smtpTestError: (err: string) => (err ? `Test email failed: ${err}` : 'Test email failed.'),
  settingsNetbirdTitle: 'NetBird',
  settingsNetbirdIntro: 'Optional NetBird network module: connect AI servers as NetBird peers.',
  settingsNetbirdEnable: 'Enable NetBird module',
  settingsNetbirdUrl: 'NetBird admin URL',
  settingsNetbirdGroups: 'Group names (optional)',
  settingsNetbirdToken: 'API token',
  settingsNetbirdTokenSet: 'set',
  settingsNetbirdTokenClear: 'Clear token',
  settingsNetbirdTokenNote: 'The token is stored encrypted and never shown again.',
  settingsNetbirdTest: 'Test connection',
  settingsNetbirdTestOk: 'NetBird connection succeeded.',
  settingsNetbirdTestFailed: (err: string) =>
    err ? `NetBird connection failed: ${err}` : 'NetBird connection failed.',
  settingsNetbirdOnly: 'NetBird-only transport',
  settingsNetbirdOnlyHelp:
    'When on, gateway↔AI-server traffic only ever traverses the NetBird overlay: off-mesh servers are no longer dialed and the public listener rejects agent reports (when an agent listener is configured).',
  settingsNetbirdAgentDownloadOnly: 'Restrict agent download to NetBird',
  settingsNetbirdAgentDownloadOnlyHint:
    'The agent-token curl download is then reachable only over the NetBird network (portal download stays available).',
  settingsNetbirdGatewayPeer: 'Gateway peer',
  settingsNetbirdGatewayPeerRestartHelp:
    "The NetBird peer that represents the gateway. The selection is applied automatically (empty or stale is replaced) and the agent listener's bind address updates live — no gateway restart required.",
  settingsNetbirdGatewayPeerName: 'Gateway peer name',
  settingsNetbirdGatewayPeerNameHelp:
    'Applied to the gateway peer automatically before/after enroll (rename via NetBird).',
  settingsNetbirdOnlyNoListenerWarning:
    'NetBird-only transport is on, but no agent listener is configured. Inbound isolation is NOT active until OP_AI_GATEWAY_AGENT_ADDR is set or a valid gateway peer is selected — the public agent path stays open.',
  settingsNetbirdStatusTitle: 'Transport status',
  settingsNetbirdListenerActive: (addr: string) =>
    addr ? `Agent listener active on ${addr}` : 'Agent listener active',
  settingsNetbirdListenerInactive: 'No agent listener configured',
  settingsNetbirdGatewayPeerConnected: 'Gateway peer connected',
  settingsNetbirdGatewayPeerDisconnected: 'Gateway peer not connected',
  settingsNetbirdGatewayKeyCreate: 'Create gateway setup key',
  settingsNetbirdGatewayKeyTitle: 'Gateway setup key',
  settingsNetbirdGatewayKeyHelp: "Shown once — put it in the NetBird sidecar's NB_SETUP_KEY.",
  settingsNetbirdSidecarEnroll: 'Enroll sidecar',
  settingsNetbirdSidecarEnrolled:
    'Setup key written to the shared volume — the sidecar enrolls itself.',
  settingsNetbirdSidecarNoKeyFile: 'OP_AI_GATEWAY_NETBIRD_KEY_FILE is not set — see the runbook.',
  settingsNetbirdManagePolicies: 'Manage policies automatically',
  settingsNetbirdManagePoliciesHelp:
    "The gateway maintains least-privilege NetBird access policies: gateway → server, on active applications' ports only.",
  settingsNetbirdPolicyScope: 'Policy scope',
  settingsNetbirdPolicyScopeAuto: 'Automatic',
  settingsNetbirdPolicyScopeAll: 'All',
  settingsNetbirdPolicyScopeSelected: 'Selected only',
  settingsNetbirdPolicyScopeEffective: (scope: string) => `currently: ${scope}`,
  settingsNetbirdDenyByDefault: 'Deny by default',
  settingsNetbirdDenyByDefaultHelp:
    'Affects the account-wide NetBird "Default" policy (all peers) — new peers are denied access unless explicitly selected.',
  settingsNetbirdDenyByDefaultWarn:
    'Warning: deny-by-default affects ALL peers in the NetBird account, not just gateway-managed ones.',
  settingsNetbirdPolicyCouplingWarn:
    'Deny-by-default without automatic policy management can lock the gateway out of its own servers.',
  settingsNetbirdDenyEnforce: 'Enforce automatically on drift',
  settingsNetbirdDenyEnforceHelp:
    'Actively corrects a manually changed "Default" policy back to deny-by-default (instead of only setting the default for new policies).',
  settingsNetbirdPeerInterval: 'Peer-sync interval (seconds)',
  settingsNetbirdPeerIntervalHelp:
    'How often the gateway reconciles NetBird peers (minimum 10 seconds).',
  settingsNetbirdReconcileInterval: 'Reconcile interval (seconds)',
  settingsNetbirdReconcileIntervalHelp:
    'How often the gateway reconciles access policies (minimum 10 seconds, must be >= the peer-sync interval).',
  settingsNetbirdIntervalError:
    'Both intervals must be at least 10 seconds, and the peer-sync interval must not exceed the reconcile interval.',
  settingsNetbirdIntervalOrder:
    'The peer-sync interval must be less than or equal to the reconcile interval (both at least 10 seconds).',
  settingsNetbirdReenrollConfirmTitle: 'Re-enroll?',
  settingsNetbirdReenrollConfirmBody:
    'A gateway peer already exists. This action can change the current configuration. Continue?',
  settingsNetbirdReenrollConfirmAction: 'Continue',
  settingsNetbirdGatewayPeerChangeConfirmTitle: 'Change gateway peer?',
  settingsNetbirdGatewayPeerChangeConfirmBody:
    'Changing the gateway peer (selection or name) can cause the ServerAgents to lose their connection to the gateway. Their agent config (e.g. gateway_url pointing at the NetBird IP) may then need to be adjusted. Continue?',
  settingsNetbirdGatewayPeerChangeConfirmAction: 'Continue',
  settingsNetbirdAllowPingGateway: 'Gateway pingable over NetBird',
  settingsNetbirdAllowPingGatewayHelp:
    'Lets all NetBird servers ping the gateway peer over ICMP (policy op-gw-ping-gateway).',
  settingsNetbirdAllowPingAllServers: 'All servers pingable',
  settingsNetbirdAllowPingAllServersHelp:
    'Lets the gateway ping every NetBird server over ICMP (policy op-gw-ping-servers). When off, only servers with "Allow ping" are included.',
  settingsNetbirdTokenValid: (date, days) => `Token valid until ${date} (${days} days remaining)`,
  settingsNetbirdTokenValidUnknown: 'Token expiry unknown',
  settingsNetbirdTokenRotateBefore: 'Auto-rotation: days before expiry',
  settingsNetbirdTokenRotateBeforeHelp: '0 = off',
  settingsNetbirdRotate: 'Rotate token',
  settingsNetbirdRotateConfirmTitle: 'Rotate token?',
  settingsNetbirdRotateConfirmBody:
    'A new NetBird API token will be created, verified, and switched to; the previous token will then be best-effort deleted. Continue?',
  settingsNetbirdRotateConfirmAction: 'Rotate',
  settingsNetbirdRotateOk: (date, days) =>
    `New token created, valid until ${date} (${days} days remaining).`,
  settingsNetbirdRotateOldDeleted: 'The old token was deleted.',
  settingsNetbirdRotateOldUnknown:
    'The old token was not unambiguous — please remove it manually in the NetBird dashboard.',
  settingsNetbirdRotateFailed:
    'Rotation failed — the previous token is still active (rolled back).',
  settingsNetbirdSectionAdmin: 'Admin connection',
  settingsNetbirdSectionNetwork: 'Network',
  settingsNetbirdSectionPeer: 'Peer settings',
  settingsNetbirdSectionPolicies: 'Policy settings',
  settingsNetbirdSectionNetworkIntro: 'Global NetBird account settings (affect all peers).',
  settingsNetbirdDnsDomain: 'DNS domain',
  settingsNetbirdNetworkRange: 'Network range (IPv4 CIDR)',
  settingsNetbirdNetworkRangeV6: 'IPv6 network range (CIDR)',
  settingsNetbirdIPv6Groups: 'IPv6 enable groups',
  settingsNetbirdIPv6GroupsHelp: 'Only peers in these groups receive an IPv6 address.',
  settingsNetbirdNetworkSaved: 'NetBird network settings saved.',
  settingsNetbirdNetworkRangeInvalid: 'Network range must be a valid CIDR.',
  settingsNetbirdNetworkSaveConfirmTitle: 'Save global network settings?',
  settingsNetbirdNetworkSaveConfirmBody:
    'These are global NetBird account settings and affect ALL peers in the network. Really save?',
  settingsNetbirdNetworkSaveConfirmAction: 'Save',
  settingsNetbirdTestSaveConfirmTitle: 'Test succeeded',
  settingsNetbirdTestSaveConfirmBody: 'The connection works. Save the changed admin settings now?',
  settingsNetbirdTestSaveConfirmAction: 'Save',
  settingsNetbirdAdminRequired: 'Set up and save a working admin connection first.',
  confirm: 'Confirm',
  certificates: 'Certificates',
  settingsCertificatesTitle: 'Certificates',
  settingsCertificatesIntro: 'ACME or self-signed certificates for the NetBird-internal names.',
  certificatesSettingsTitle: 'Settings',
  certificatesMeshTitle: 'Gateway mesh endpoint',
  certificatesMeshTLSActive: 'TLS active',
  certificatesMeshTLSInactive: 'TLS not active',
  certificatesMeshAddress: 'Address',
  certificatesMeshFingerprint: 'Active fingerprint',
  certificatesMeshExpires: 'Expires',
  certificatesMeshCARotationPendingTitle: 'CA rotation is waiting for ServerAgents',
  certificatesMeshCARotationPending: 'New root not yet durably loaded by',
  certificatesMeshRequireTLS: 'Refuse plaintext on the mesh listener',
  certificatesMeshRequireTLSHint:
    'Once enabled, every unencrypted agent connection is refused until this option is turned off again.',
  certificatesMeshRequireTLSNotObserved:
    'Only available once a ServerAgent has connected over TLS recently.',
  certificatesMeshRequireTLSConfirmTitle: 'Refuse plaintext on the mesh listener?',
  certificatesMeshRequireTLSConfirmBody:
    'The gate is strict: agents still speaking plaintext lose their connection (no telemetry, the server drops out of routing). The only way back is turning this off here or the emergency environment variable.',
  certificatesMeshRequireTLSPending: 'Not yet seen over TLS — would be locked out',
  certificatesMeshTLSPortMode: 'Encrypted agent port',
  certificatesMeshTLSPortModeFollowEnv: 'follows default (ENV)',
  certificatesMeshTLSPortModeCombined: 'Combined (one port for TLS and plaintext)',
  certificatesMeshTLSPortModeSeparate: 'Separate TLS port',
  certificatesMeshTLSPort: 'TLS port',
  certificatesMeshTLSPortSeparateActive: 'Separate TLS port active',
  certificatesMeshTLSPortSeparateInactive: 'Separate TLS port not active',
  certificatesMeshTLSPortModeConfirmTitle: 'Change the encrypted agent port?',
  certificatesMeshTLSPortModeConfirmBody:
    "This immediately rebinds the gateway's mesh listener (adding/removing the dedicated TLS port, or flipping the primary port between plaintext-sniffing and raw TLS). Every currently-connected ServerAgent briefly disconnects and reconnects.",
  certificatesHTTPSSwitchTitle: 'HTTPS auto-switch',
  certificatesHTTPSSwitchMode: 'Switch mode',
  certificatesHTTPSSwitchModeManual: 'Manual (never auto-switches)',
  certificatesHTTPSSwitchModeAuto: 'Auto (every eligible server, unless excluded)',
  certificatesHTTPSSwitchModeSelected: 'Selected (only included servers)',
  certificatesHTTPSSwitchModeConfirmTitle: 'Switch to automatic mode?',
  certificatesHTTPSSwitchModeConfirmBody:
    "In auto mode the gateway will automatically switch eligible servers' applications from http to https going forward (unless individual servers are excluded). This may briefly interrupt existing connections.",
  certificatesHTTPSSwitchUnreachableTitle:
    'Applications unreachable (TLS down, no automatic fallback)',
  certificatesHTTPSSwitchUnreachableBody:
    'The agent reports its TLS listener as not active for these applications. The gateway does NOT switch them back to unencrypted http — they stay on https and are unreachable until this is fixed:',
  certificatesProxyListenPortBase: 'Proxy listen port (base)',
  settingsCertEnabled: 'Certificate management active',
  settingsAcmeEmail: 'ACME email',
  settingsAcmeDirectory: 'ACME directory',
  settingsAcmeDirectoryProduction: "Let's Encrypt (production)",
  settingsAcmeDirectoryStaging: "Let's Encrypt (staging, for testing)",
  settingsAcmeDirectoryCustom: 'Custom URL',
  settingsAcmeOwnSettings: 'Use own ACME settings',
  settingsAcmeWeeklyLimit: 'Weekly limit (certificates)',
  settingsAcmeWeeklyLimitUnlimited: 'unlimited',
  settingsCertBaseDomain: 'Base domain (empty = from NetBird)',
  settingsCertGatewayDomain: 'Gateway FQDN (empty = from the gateway peer)',
  settingsCertServerScope: 'Server scope',
  settingsCertScopeAll: 'All NetBird servers (except opted-out)',
  settingsCertScopeSelected: 'Only selected servers',
  settingsCertManagePublicDomain: 'Also manage the public domain',
  settingsCertPublicDomains: 'Public domains (comma-separated)',
  settingsCertPublicTitle: 'Public domains',
  settingsCertPublicIssuerMode: 'Issuer (public domains)',
  settingsCertPublicIssuerModeFollowGlobal: 'same as internal (global)',
  certificatesPublicButtonDownloadBundle: 'Download bundle',
  certificatesPublicButtonDownloadKey: 'Download key',
  settingsCertRenewBeforeDays: 'Renew when days remaining',
  settingsCertIssuerMode: 'Issuer',
  settingsCertIssuerAcme: 'ACME (publicly trusted)',
  settingsCertIssuerSelfSigned: 'Own internal CA (self-signed)',
  settingsCertSelfSignedValidity: 'Certificate lifetime (days)',
  settingsCertCaRenewBeforeDays: 'Rotate CA when days remaining',
  certificatesCaTitle: 'Internal CA',
  certificatesCaSubject: 'Subject',
  certificatesCaNone: 'No CA generated yet.',
  certificatesCaDownloadRoot: 'Download root certificate',
  certificatesCaDownloadBundle: 'Download bundle (current + previous)',
  certificatesCaPrevious: 'Previous root (in the bundle until)',
  certificatesCaRotate: 'Rotate CA',
  certificatesCaRotateConfirmTitle: 'Rotate the CA?',
  certificatesCaRotateConfirmBody:
    'A new root is generated. The previous one stays in the bundle until it expires; afterwards every certificate is re-issued under the new root. Clients that imported the root need the new bundle.',
  certificatesCaHint:
    'Clients must import this root once — the gateway and the ServerAgent receive it automatically.',
  certificatesCaStillNeeded:
    'The issuer is ACME, but this root is still needed by existing certificates.',
  certificatesReissueAll: 'Re-issue all certificates now',
  certificatesReissueAllConfirmTitle: 'Re-issue all certificates?',
  certificatesReissueAllConfirmBody:
    'Existing certificates stay valid until their replacement arrives. Only trigger this once the clients trust the new issuer (for the internal CA: root imported / bundle distributed).',
  certificatesSwitchHint:
    'Switching the issuer takes effect gradually: existing certificates stay valid and are replaced at their normal renewal.',
  certificatesColDomain: 'Domain',
  certificatesColKind: 'Type',
  certificatesColStatus: 'Status',
  certificatesColIssued: 'Issued',
  certificatesColExpires: 'Expires',
  certificatesColRemaining: 'Days remaining',
  certificatesColInstalled: 'Installed',
  certificatesInstalledStale: 'The agent reports a different certificate',
  certificatesInstalledNever: 'Never reported by an agent',
  certificatesColTransport: 'Transport',
  certificatesTransportTLS: 'TLS',
  certificatesTransportPlain: 'Plaintext',
  certificatesTransportNever: 'Never observed on the mesh listener',
  certificatesColError: 'Last error',
  certificatesKindGateway: 'Gateway',
  certificatesKindServer: 'Server',
  certificatesKindPublic: 'Public',
  certificatesStatusActive: 'active',
  certificatesStatusPending: 'pending',
  certificatesStatusError: 'error',
  certificatesStatusSkipped: 'skipped',
  certificatesRenewNow: 'Renew now',
  certificatesEmpty: 'No certificates yet.',
  certificatesLastErrorTitle: 'Certificate management halted',
  certificatesScopeFlipConfirmTitle: 'Switch server scope to "Only selected"?',
  certificatesScopeFlipConfirmBody:
    'Certificates for servers where the "Manage a certificate for this server" checkbox (in the AI-server edit form) is NOT checked will be deleted on the next reconcile pass — including their private keys. Re-issuing them later counts against the weekly Let\'s Encrypt limit of 5 duplicate certificates per week.',
  certificatesColAttempts: 'Attempts',
  certificatesColNextAttempt: 'Next attempt',
  certificatesColFingerprint: 'Fingerprint',
  certificatesKindEdge: 'Gateway nginx',
  certificatesEdgeIntro: "TLS between the upstream reverse proxy and this gateway's own nginx.",
  settingsCertEdgeEnabled: 'Edge certificate active',
  settingsCertEdgeIssuerMode: 'Issuer (edge certificate)',
  settingsCertEdgeNames: 'Names (comma-separated — DNS names or IP addresses)',
  certificatesEdgeNone: 'No edge certificate issued yet.',
  certificatesEdgeNameConflict: (name) =>
    `The configured name "${name}" collides with a name the gateway already manages as an internal certificate for (a gateway, server, or public domain) — so no edge certificate row is created for it. Choose a different name, or change that name's internal use.`,
  certificatesEdgeDeliveryLocalWritten: (path, when) =>
    `The gateway delivers this certificate to its own nginx itself, at "${path}" (last written: ${when}).`,
  certificatesEdgeDeliveryLocalPending: (path) =>
    `The gateway will deliver this certificate to its own nginx itself, at "${path}" — not written yet, that happens at the next reconcile pass.`,
  certificatesEdgeDeliveryLocalNotWanted: (path) =>
    `The gateway would deliver this certificate to its own nginx itself, at "${path}" — but nothing is written there right now: that needs the switch above to be on AND at least one name configured.`,
  certificatesEdgeDeliveryDownloadNote:
    'The gateway cannot deliver this certificate to its own nginx itself (no output directory configured) — the certificate chain and private key must be downloaded and placed on the upstream proxy by hand.',
  certificatesEdgeDeliveryFailedNote: (path, err) =>
    `The last delivery to "${path}" failed (${err}) — until that is fixed, the certificate chain and private key must be downloaded and placed on the upstream proxy by hand.`,
  certificatesEdgeButtonDownloadBundle: 'Download certificate chain',
  certificatesEdgeButtonDownloadKey: 'Download private key',
  certificatesEdgeButtonShowProxyConfig: 'Show nginx configuration',
  certificatesEdgeProxyConfigDialogTitle: 'Generated nginx configuration',
  certificatesEdgeProxyConfigSnapshotNote:
    'This configuration is a point-in-time snapshot of the currently stored settings: when the gateway\'s own mesh name cannot be resolved right now it shows up as the config\'s own "# unbekannt - bitte eintragen" marker; regenerating it later can produce a different result.',
  certificatesEdgeProxyConfigCopy: 'Copy',
  certificatesEdgeProxyConfigClose: 'Close',
  certificatesEdgeButtonReissue: 'Re-issue now',
  certificatesEdgeReissueConfirmTitle: 'Re-issue the edge certificate now?',
  certificatesEdgeReissueConfirmBody:
    "The currently valid certificate stays in service until its replacement arrives. The next issuance uses this certificate's currently configured issuer mode.",
  certificatesEdgeGateTitle: 'Plaintext gate',
  certificatesEdgeGateIntro:
    'Refuses unencrypted portal/API requests once encrypted traffic has actually been observed. Not a substitute for a real network boundary.',
  settingsCertEdgeRequireHttps: 'Refuse unencrypted requests',
  certificatesEdgeGateDisabledHint:
    'This switch can only be used (turned ON or OFF) while an encrypted request is currently being observed.',
  certificatesEdgeGateArmedNotEnforcingHint:
    'The gate is switched on but is currently refusing NOTHING: without a recent encrypted observation it extinguishes itself. Plaintext works again right now — it re-engages as soon as encrypted traffic is observed again.',
  certificatesEdgeGateLastEncrypted: (when) => `Last encrypted: ${when}`,
  certificatesEdgeGateLastEncryptedNever: 'Never observed',
  certificatesEdgeGateLastPlain: (when) => `Last plaintext: ${when}`,
  certificatesEdgeGateLastPlainNever: 'Never observed',
  certificatesEdgeGateProbeButton: 'Check TLS now',
  certificatesEdgeGateArmConfirmTitle: 'Really refuse unencrypted requests?',
  certificatesEdgeGateArmConfirmBody:
    'Once enabled, this gateway refuses every unencrypted portal/API request — with four exceptions that stay reachable ALWAYS: the ACME challenge route (/.well-known/acme-challenge/), the healthcheck (/healthz), the agent route on the public mux (/api/agent/v1/), and internal calls the gateway makes to itself over loopback (e.g. background chat runs). This does NOT mean "zero plaintext" — anyone with direct network access to the backend port can bypass this gate by forging the hop header.',
  errorCertificateEdgeHttpsNotObserved:
    'No encrypted request has reached this gateway recently. Verify that the reverse proxy terminates TLS before requiring https.',
  errorCertificateEdgeArmRequiresHttps:
    'This request itself reached the gateway unencrypted. Arm the gate over https so the route you use cannot lock you out.',
  certificatesEdgeProbeOk: (name) =>
    name
      ? `The edge listener presents a valid, trusted certificate for "${name}".`
      : 'The edge listener presents a valid, trusted certificate.',
  certificatesEdgeProbeUnreachable: (target) =>
    `Not reachable at "${target}" — the TCP connection or TLS handshake failed.`,
  certificatesEdgeProbeBootstrap:
    'nginx is still presenting the throwaway bootstrap certificate — the gateway has not delivered a real one yet.',
  certificatesEdgeProbeNameMismatch: (name, found) =>
    `The presented certificate does not cover "${name}" (found: ${found}).`,
  certificatesEdgeProbeChainUntrusted: 'The certificate chain does not verify.',
  certificatesEdgeProbeExpired: 'The presented certificate is expired (or not yet valid).',
  certificatesEdgeProbeNotConfigured:
    'The self-test is not configured (OP_AI_GATEWAY_CERT_EDGE_PROBE_TARGET is empty) — the gateway cannot reach its own nginx by itself.',
  serverCertificateInclude: 'Manage a certificate for this server',
  serverCertificateExclude: 'Do NOT manage a certificate for this server',
  serverHTTPSSwitchInclude: 'Include this server in HTTPS auto-switch',
  serverHTTPSSwitchExclude: 'Exclude this server from HTTPS auto-switch',
  settingsPingTitle: 'Server ping',
  settingsPingServerLabel: 'Server',
  settingsPingButton: 'Run ping',
  settingsPingOk: (ms) => `Reachable · ${ms} ms`,
  settingsPingFailed: (err) => (err ? `Ping failed: ${err}` : 'Ping failed.'),
  profileLanguageTitle: 'Language',
  profileLanguageLabel: 'Default language',
  systemSaved: 'Saved.',
  roleSystemAdmin: 'System admin',
  save: 'Save',
  colorMode: 'Color mode',
  colorModeAuto: 'Automatic',
  colorModeLight: 'Light',
  colorModeDark: 'Dark',
  language: 'Language',
  openNavigation: 'Open navigation',
  collapseNavigation: 'Collapse navigation',
  tokenModelOverrideEnable: 'Enable model override',
  tokenModelLabel: 'Model',
  tokenOverrideMapTitle: 'Model override',
  tokenOverrideMapNote:
    'Map requested models each to one gateway model. A requested model with no entry uses the catch-all row; without a catch-all it is left unchanged.',
  tokenOverrideFromLabel: 'Requested model',
  tokenOverrideFromPlaceholder: 'e.g. gpt-4o',
  tokenOverrideToLabel: 'Gateway model',
  tokenOverrideAddRow: 'Add mapping',
  tokenOverrideRemoveRow: 'Remove mapping',
  tokenOverrideCatchAllLabel: 'Rest (catch-all)',
  tokenOverrideCatchAllNote:
    'Overrides every requested model without its own mapping. Empty = no override for the remaining models.',
  tokenOverrideCatchAllShort: 'Rest',
  tokenOverrideOffer: 'Offer as a model name',
  tokenOverrideOfferHint:
    "Offers the requested model itself as a name in the model list (inherits the target model's API flavors).",
  tokenOverrideHideTarget: 'Hide target model',
  tokenOverrideHideTargetHint:
    "Removes the target model's own name from the model list. When several mappings point to the same target, one checked row is enough to hide it.",
  tokenOverrideTargetUnavailable: '(unavailable)',
  serverOverrideLabel: 'Server override',
  serverOverrideNote:
    'Forces every request onto one specific server you manage. Empty = no override.',
  serverOverrideNone: '(No override)',
  serverOverrideForceLabel: 'Force even when the server is unreachable',
  serverOverrideForceHelp:
    'When off, a request fails as soon as the server is disabled or unreachable instead of falling back elsewhere.',
  serverOverrideFilteredHint: 'The model dropdown now shows only models this server offers.',
  serverOverrideLockedHint: 'Set by the run-as token',
  errorServerOverrideForbidden: 'Server override is not authorized for this account.',
  errorServerOverrideServerUnavailable: 'The server-override target is disabled or unreachable.',
  errorServerOverrideModelUnavailable:
    'The server-override target does not offer the requested model.',
  tokenUnknownRedirect: 'Redirect on unknown model',
  tokenUnknownRedirectHint:
    'Redirects a request for a model name that does not exist to the last-used model or the fallback, instead of failing. A model that does exist but this token may not call is still refused — that is what the option below is for.',
  tokenUnknownRedirectBlocked: 'Also redirect blocked models',
  tokenUnknownRedirectBlockedHint:
    "Without this, the redirect only applies to a name that doesn't exist at all. Enabled, it also applies when the model exists but this token isn't allowed to call it.",
  tokenUnknownFallback: 'Fallback model',
  tokenLastUsedModel: 'Last used model',
  tokenLastUsedModelNone: 'Not used yet',
  tokenClaudeAliases: 'Claude Desktop model aliases',
  tokenClaudeAliasesHint:
    'In addition to every model this token may use, offers a neutral alias (anthropic-local-…) so Claude Desktop and Claude Code can select local models whose names they would otherwise filter out. Display names stay honest, and the original models remain available unchanged.',
  tokenDecisionsConfidenceNormalize: 'Normalize decision confidence',
  tokenDecisionsConfidenceNormalizeHint:
    'Reports the confidence of decisions (/v1/decisions and /v1/systemone) on a 0 to 1 scale whatever scale the model uses itself.',
  tokenDecisionsEmulation: 'Answer decisions by emulation',
  tokenDecisionsEmulationHint:
    "Lets this token's decision requests be answered by emulation on an account whose owner allows it. The answers are marked as emulated.",
  vendorAccountDecisionEmulationTitle: 'Decision emulation',
  vendorAccountDecisionEmulationLabel: 'Emulate decisions with the chat model',
  vendorAccountDecisionEmulationHelp:
    "Decision requests are answered by asking the account's chat model to estimate probabilities. The values are uncalibrated and this is not a native decision model. Every answer is marked as emulated, and each token must opt in as well. Classification traffic through a consumer subscription adds to the subscription's Terms caveats.",
  vendorAccountDecisionEmulationSaved: 'Setting saved.',
  usageDecisionEmulated: 'Emulated',
  tokenClaudeCodeUsageDisplay: 'Claude Code token format',
  tokenClaudeCodeUsageDisplayHint:
    'Gives the secret the shape Claude Code needs before it reads usage limits when this token is used as ANTHROPIC_AUTH_TOKEN. The limits themselves are sent only with "Send usage limits". On an existing token, changing it creates a new secret.',
  tokenClaudeCodeUsageRotateWarning:
    'Saving rotates the token: the current secret stops working and the new one is shown once.',
  tokenClaudeCodeBadge: 'Claude Code',
  tokenSendUsageLimits: 'Send usage limits',
  tokenSendUsageLimitsHint:
    'Clients (Claude Code, Codex CLI) then show the remaining usage. Claude Code also needs the Claude Code token format. Takes effect immediately; the secret stays unchanged.',
  tokenSendUsageLimitsServiceHint:
    'Clients (Claude Code, Codex CLI) then show the remaining usage. Takes effect immediately; the secret stays unchanged.',
  tokenCodexModelSwitchPrompt: 'Codex: offer switching to gpt-5.4-mini',
  tokenCodexModelSwitchPromptHint:
    'Only takes effect together with "Send usage limits". Codex then offers the switch to gpt-5.4-mini at 90 % of its main window, also when the gateway\'s own limit is the one shown.',
  tokenUsageLimitsBadge: 'Usage limits',
  tokenLogCommunicationLabel: 'Save communication',
  tokenSecretLabel: 'Secret',
  chatSessionName: 'Chat session (no token)',
  chatSessionHint: 'Settings for token-less chat',
  chatSessionVendorAccessNote:
    'Choose which providers the token-less chat session may use. Unchanged, it uses all your own providers, including groups.',
  chatSessionVendorAccessUnavailable:
    'The provider access could not be read right now and cannot be edited. You can still save the two options above.',
  tokenModelOverrideColumn: 'Model override',
  errorPortalTokenModelOverrideInvalid: 'Selected model is not available',
  tokenProjectLabel: 'Project',
  tokenProjectNote: 'Attributes this token to a project you belong to (optional).',
  tokenProjectNone: '(No project)',
  tokenProjectColumn: 'Project',
  errorTokenProjectNotMember: 'You are not a member of that project.',
  tokenVendorAccessLabel: 'Provider access',
  tokenVendorAccessNote: 'Choose which providers this token may use.',
  // "All" covers only the token owner's own accounts; a shared account (ADR-050)
  // always needs its own entry, also next to "All".
  tokenVendorAccessAll: 'All own providers (incl. future)',
  tokenVendorAccessAllHint:
    'Uses every own account under its own prefix. Providers shared with you are not part of it: you pick them one by one below.',
  tokenVendorAccessAccountsLabel: 'Own providers',
  tokenVendorAccessGroupsLabel: 'Groups',
  tokenVendorAccessIncludeGroups: 'incl. groups',
  tokenVendorAccessSharedLabel: 'Providers shared with me',
  tokenVendorAccessSharedHint:
    'Only usable providers you reach through a resource group are shown. Select them individually; "All own providers" does not enable them automatically.',
  tokenVendorAccessPrefixToggle: 'Override prefix',
  tokenVendorAccessPrefixLabel: 'Prefix',
  tokenVendorAccessPrefixEmptyHint: 'Empty = models under their original names, no prefix.',
  tokenVendorAccessNone: 'No providers connected.',
  // Service token: a service owns no accounts; the provider access is chosen at create
  // and edit, and a rotation keeps it.
  serviceTokenVendorAccessNote:
    'A service owns no provider accounts of its own. Only accounts shared with this service (the service belongs to a resource group that contains the account) can be used, each chosen individually. The selection can be changed with "Edit"; a rotation keeps it.',
  serviceTokenVendorAccessAccountsLabel: 'Shared providers',
  serviceTokenVendorAccessNone: 'No shared providers are available.',
  serviceTokenRotateKeepsVendorAccess:
    'The provider access of this token stays unchanged by the rotation.',
  errorTokenVendorAccessInvalid:
    'Provider access is invalid: a selected account is not reachable for this token, or a prefix is invalid.',
  errorTokenVendorAccessConflict:
    'Two providers serve the same model name — give one a distinct prefix.',
  errorPortalPrincipalForbidden:
    'You are not allowed to make this change. Some settings can only be changed from a portal session or with an admin token.',
  activityEmpty: 'No requests yet',
  activityStatsLabel: 'Statistics',
  activityTilesButton: 'Tiles',
  activityTilesTitle: 'Customize tiles',
  activityTotalRequests: 'Requests',
  activityErrorCount: 'Errors',
  activityCachedTokens: 'Cached',
  activityCacheWriteTokens: 'Cache-Write',
  activityInputTokens: 'Processed',
  activityOutputTokens: 'Generated',
  activityEnergyTile: 'Energy',
  activityCostTile: 'Cost',
  activityPromptSpeed: 'Prompt processing',
  activityTokenSpeed: 'Token generation',
  activityNoData: 'No data',
  activityCount: 'Count',
  activityPromptSpeedUnit: 'prompt tokens/sec',
  activityTokenSpeedUnit: 'tokens/sec',
  activitySearchLabel: 'Search (id, model, server, token)',
  activityFilterModel: 'Model',
  activityFilterServer: 'Server',
  activityFilterStatus: 'Status',
  activityFilterStatusAll: 'All',
  activityRangeLabel: 'Time range',
  activityRange24h: 'Last 24 hours',
  activityRange7d: 'Last 7 days',
  activityRange30d: 'Last 30 days',
  activityRangeAll: 'All time',
  activityRangeCustom: 'Custom',
  activityRangeFrom: 'From',
  activityRangeTo: 'To',
  activityScopeLabel: 'Scope',
  activityScopeOwn: 'My activity',
  activityScopeAll: 'All users',
  activityScopeSpecificUser: 'Specific user',
  activityUserFilterLabel: 'User',
  activityTokenFilterLabel: 'API token',
  activityFilterAll: 'All',
  activityColumns: 'Columns',
  activityRefresh: 'Refresh',
  activityColTime: 'Time',
  activityColInput: 'Prompt',
  activityColOutput: 'Generated',
  activityColPromptSpeed: 'Prompt (t/s)',
  activityColTokenSpeed: 'Output (t/s)',
  activityColLiveTokenSpeed: 'Tokens/s (live)',
  activityColLiveOutputTokens: 'Generated (live)',
  activityColTTFT: 'TTFT',
  activityLiveTpsUpstream: 'Reported by the inference server',
  activityLiveTpsGateway: 'Computed by the gateway from {n} tokens the server reported',
  activityLiveTpsNone:
    'Not measured — the inference server reported no rate, and none could be derived yet; both depend on the upstream, on what the client requested, and on the Responses live timings switch',
  activityColPath: 'Path',
  activityColContentType: 'Content type',
  activityColCached: 'Cached',
  activityColCacheWrite: 'Cache-Write',
  activityColStream: 'Stream',
  tableRequestedModel: 'Requested',
  activityColProviderModel: 'Provider model',
  activityColProviderPath: 'Provider path',
  activityColSession: 'Session',
  activityColAgent: 'Agent',
  activityColService: 'Service',
  activityColEnergyWh: 'Energy (Wh)',
  activityColEnergyMarginalWh: 'Marginal energy (Wh)',
  activityColEnergySource: 'Energy source',
  activityColCostEur: 'Cost',
  activityColCompareCost: 'Would have cost',
  activityColCompareCostModel: (id: string) => `Would have cost (${id})`,
  compareModelLabel: 'Compare with API model',
  compareModelOff: 'Off',
  compareCostInput: 'Input',
  compareCostOutput: 'Output',
  compareCostCacheRead: 'Cache read',
  compareCostCacheWrite: 'Cache write',
  compareCostPriceNote: 'Prices per 1M tokens from the price table',
  compareCostEstimatedNote: 'Cache split estimated from the session',
  activityColBillingUnit: 'Billing unit',
  activityColBillingQuantity: 'Billing quantity',
  activityColNonTokenRequests: 'Non-token requests',
  activityNotTokenMetered: 'Not token-metered',
  activityEnergyPartsTitle: 'Energy per host',
  activityEnergyPartHead: 'Head',
  activityEnergyPartMember: (n: number) => `Member ${n}`,
  activityEnergyPartsLabel: (wh: string) => `Energy ${wh} Wh, broken down per host`,
  activityEnergyMarginalPartsTitle: 'Marginal energy per host',
  activityEnergyMarginalPartsLabel: (wh: string) =>
    `Marginal energy ${wh} Wh, broken down per host`,
  activityMixedUnitsHint: (n: number) => `Sum excludes ${n} request(s) that are not token-metered.`,
  energySourceHelpMeasured:
    'Measured: real power telemetry from the server covers this request’s window without gaps.',
  energySourceHelpEstimated:
    'Estimated: the server’s configured wattage (estimated_watts), integrated over the request window and shared with concurrent requests.',
  energySourceHelpModeled: 'Modeled: a Wh-per-output-token coefficient was applied.',
  energySourceHelpUnpriceable:
    'No basis: this request is not token-metered, and the server has neither telemetry nor a configured wattage. Set estimated_watts on this server to price it.',
  energySourceHelpPending: 'Not yet priced: the energy reconciler has not processed this row.',
  energySourceHelpMemberUnpriced:
    "Incomplete: a cluster member's energy share could not be priced (neither telemetry nor a configured wattage); the total is a lower bound.",
  billingUnitHelpImage: 'This request is billed per image, not in tokens.',
  billingUnitHelpAudioSecond: 'This request is billed per second of audio, not in tokens.',
  activityCostUnit: 'Cost unit',
  vendorCostApiEquiv: (usd: string) => `API-equivalent: ${usd}`,
  vendorCostUnpriced: (model: string) =>
    `No price for model ${model} — add an override in the system settings`,
  vendorUnpricedNote: (n: number) => `${n} requests without a price not included`,
  vendorCostFactor: (factor: string) => `Factor ${factor}`,
  vendorCostFactorLearned: (factor: string, usd: string) =>
    `Factor ${factor} (learned from $${usd} of use)`,
  vendorPriceTitle: 'Subscription price',
  vendorPriceSave: 'Save price',
  vendorPriceMonthly: 'Price per month',
  vendorPriceCurrency: 'Currency',
  vendorPriceFactor: 'Fixed factor (optional)',
  vendorPriceFactorHelp: 'Window-% per $1 API-equivalent, used until a factor has been learned',
  vendorPriceFactorHelpCredits:
    'Credits per $1 API-equivalent, used until a factor has been learned',
  vendorPriceAuto: 'Fetch usage automatically',
  vendorPriceAutoHelp:
    'Asks the provider for usage while this account is in use, at most every 10 minutes',
  vendorPriceAutoFirstNote: 'Saving the first price turns this on.',
  vendorPriceNoRateNote: "Without an exchange rate this account's costs are shown in $.",
  vendorCostsTitle: 'Costs',
  vendorCostsPeriodLabel: 'Period',
  vendorCostsPeriodDay: 'Day',
  vendorCostsPeriodWeek: 'Week',
  vendorCostsPeriodMonth: 'Month',
  vendorCostsBreakdownLabel: 'Breakdown',
  vendorCostsByModel: 'by model',
  vendorCostsByUser: 'by user',
  vendorCostsColPeriod: 'Period',
  vendorCostsColRequests: 'Requests',
  vendorCostsColApiEquiv: 'API-equivalent',
  vendorCostsColCost: 'Cost',
  vendorCostsColModel: 'Model',
  vendorCostsColUser: 'User',
  vendorCostsEmpty: 'No requests in this period.',
  vendorCostsSubscriptionLine: (month: string, usd: string, price: string, ratio: string) =>
    `Subscription value ${month}: API-equivalent $${usd} at ${price} price → ${ratio}×`,
  vendorCostsSubscriptionLineNoRatio: (month: string, usd: string, price: string) =>
    `Subscription value ${month}: API-equivalent $${usd} at ${price} price`,
  vendorCostsWindowLine: (date: string, pct: string, observed: string, gateway: string) =>
    `Window until ${date}: ${pct}% used ≈ ${observed}, via gateway ≈ ${gateway}`,
  vendorCostsCreditsLine: (date: string, used: string, limit: string, cost: string) =>
    `Credits until ${date}: ${used}/${limit} ≈ ${cost}`,
  vendorCostsEstimateNote: "≈ estimated from the provider's usage window",
  vendorCostsDeletedUser: (id: string) => `Deleted user (${id})`,
  vendorCostsDeletedService: (id: string) => `Deleted service (${id})`,
  vendorCostsNoUser: 'No user',
  vendorCostMonthLine: (month: string, cost: string, usd: string) =>
    `${month}: ${cost} · API-equivalent $${usd}`,
  errorVendorPriceInvalid:
    'Invalid price: the price and the factor must be positive, the currency EUR or USD',
  errorVendorCostInvalidQuery: 'Invalid cost report query',
  vendorCostMethodApiPrice: 'Price list',
  vendorCostMethodLearned: 'Estimated (learned from quota)',
  vendorCostMethodFallbackLearned: 'Estimated (fallback learned value)',
  vendorCostMethodManual: 'Set manually',
  activityCostBreakdown: (energy: string, vendor: string) =>
    `Energy ${energy} · Providers ${vendor}`,
  activityGroupBy: 'Group by',
  activityGroupAddLevel: '+ Level',
  activityGroupRemoveLevel: 'Remove level',
  activityGroupClear: 'Clear',
  activityGroupNone: 'None',
  activityGroupSession: 'Session',
  activityGroupServer: 'Server',
  activityGroupUser: 'User',
  activityGroupToken: 'Token',
  activityGroupModel: 'Model',
  activityGroupService: 'Service',
  activityGroupProject: 'Project',
  activityGroupCount: 'Count',
  activityGroupSpan: 'Time span',
  activityGroupTokenNone: '(Session)',
  activityGroupServiceNone: '(No service)',
  activityGroupProjectNone: '(No project)',
  currencyUnitEur: 'Euro (€)',
  currencyUnitEurCent: 'Euro cent (ct)',
  currencyUnitUsd: 'US dollar ($)',
  currencyUnitUsdCent: 'US cent (US-ct)',
  activityColDuration: 'Duration',
  activityColOwner: 'User',
  activityOwnerDisplayLabel: 'User display',
  activityOwnerName: 'Name',
  activityOwnerId: 'ID',
  activityTimeDisplayLabel: 'Time display',
  activityTimeAbsolute: 'Date & time',
  activityTimeRelative: 'Relative',
  activityRowsPerPage: 'Rows per page',
  activityOf: 'of',
  activityNextPage: 'Next page',
  activityPrevPage: 'Previous page',
  activityColView: 'View',
  activityActiveTitle: 'Running connections',
  activityActiveEmpty: 'No running connections',
  activityActiveElapsed: 'Elapsed',
  activityActiveSession: 'Session (no token)',
  activityTsWindowLabel: 'Window',
  activityTsBucketLabel: 'Resolution',
  activityChartsTitle: 'Time series',
  activityChartsToggle: 'Toggle charts',
  tsUnitMin: 'min',
  tsUnitHour: 'hr',
  tsUnitDay: 'day',
  tsUnitDays: 'days',
  tsUnitWeek: 'week',
  tsUnitWeeks: 'weeks',
  tsUnitMonth: 'month',
  tsUnitMonths: 'months',
  tsUnitYear: 'year',
  tsUnitYears: 'years',
  activityTsConnections: 'Connections',
  activityTsConnectionsThroughput: 'Requests/bucket',
  activityTsConcurrency: 'Concurrent',
  activityTsPromptThroughput: 'Prompt tokens/s',
  activityTsCompletionThroughput: 'Completion tokens/s',
  activityTsTokenThroughput: 'Tokens/s',
  activityTsUnitReqPerSec: '',
  activityTsUnitTokPerSec: 'tok/s',
  activityEnergyChart: 'Energy use',
  serverPerformance: 'Performance',
  serverPerfWindowLabel: 'Window',
  serverPerfLive: 'Live',
  serverPerfPaused: 'Paused',
  serverPerfPauseToggle: 'Live/Pause',
  serverPerfNoAgent: 'No agent is reporting data for this server.',
  serverPerfStale: (secondsAgo: number) => `Last report ${secondsAgo}s ago`,
  serverPerfGpuUtil: 'GPU utilization',
  serverPerfGpuVram: 'GPU VRAM',
  serverPerfGpuVramMb: 'VRAM (MB)',
  serverPerfGpuTemp: 'GPU temperature',
  serverPerfGpuPower: 'GPU power',
  serverPerfCpu: 'CPU utilization',
  serverPerfCpuCores: 'CPU per core',
  serverPerfCpuPower: 'CPU power',
  serverPerfCpuTemp: 'CPU temperature',
  serverPerfSystemPower: 'System power',
  serverPerfMem: 'Memory',
  serverPerfLoad: 'Load average',
  serverPerfNet: 'Network',
  serverPerfMemUsed: 'RAM',
  serverPerfSwapUsed: 'Swap',
  serverPerfLoad1: '1 min',
  serverPerfLoad5: '5 min',
  serverPerfLoad15: '15 min',
  serverPerfNetRx: 'Received',
  serverPerfNetTx: 'Sent',
  serverPerfTokThroughput: 'Token throughput',
  serverPerfUnitPct: '%',
  serverPerfUnitCelsius: '°C',
  serverPerfUnitWatt: 'W',
  serverPerfUnitMb: 'MB',
  serverPerfUnitBytesPerSec: 'B/s',
  serverPerfDisks: 'Storage',
  serverPerfDiskFree: (free: string, total: string) => `${free} free of ${total}`,
  serverPerfDiskIo: (volume: string) => `Disk I/O ${volume}`,
  serverPerfDiskRead: 'Read',
  serverPerfDiskWrite: 'Write',
  serverPerfDiskUnresolved: 'Volume not resolved',
  serverPerfDiskKindStorageBinaries: 'Binaries (storage)',
  serverPerfDiskKindStorageModels: 'Models (storage)',
  serverPerfDiskKindInstallBinaries: 'Binaries (installation)',
  serverPerfDiskKindInstallModels: 'Models (installation)',
  serverAvailability: 'Availability',
  availabilityHealthTimeline: 'Server availability',
  availabilityAgentTimeline: 'ServerAgent reporting',
  availabilityUptimeChart: 'Uptime',
  availabilityAgentChart: 'Agent report rate',
  availabilityNoData: 'No availability data for this server yet.',
  availabilityStateHealthy: 'Available',
  availabilityStateDegraded: 'Degraded',
  availabilityStateUnhealthy: 'Unavailable',
  availabilityStateUnknown: 'Unknown',
  availabilityStatePresent: 'Agent reporting',
  availabilityStateAbsent: 'Agent off',
  availabilityUptimeSummary: (pct: string) => `Uptime: ${pct}`,
  availabilityAgentSummary: (pct: string) => `Agent: ${pct}`,
  availabilityNetbirdTimeline: 'NetBird connectivity',
  availabilityNetbirdChart: 'NetBird uptime',
  availabilityNetbirdSummary: (pct: string) => `NetBird: ${pct}`,
  availabilityStateConnected: 'Connected',
  availabilityStateDisconnected: 'Disconnected',
  serverHardware: 'Hardware',
  serverResourceGroupsAction: 'Resource groups',
  serverResourceGroupsTitle: 'Resource groups (owner)',
  serverResourceGroupsColGroup: 'Resource group',
  serverResourceGroupsColMember: 'Member',
  serverResourceGroupsEmpty: 'No eligible resource groups.',
  serverResourceGroupsJoinError: 'Could not add the server.',
  serverResourceGroupsLeaveError: 'Could not remove the server.',
  hardwareNoReport: 'No hardware report yet — agent not connected.',
  hardwareCollectedAt: 'Collected at',
  hardwareSystem: 'System',
  hardwareCpu: 'Processor',
  hardwareMemory: 'Memory',
  hardwareMainboard: 'Mainboard',
  hardwareBios: 'BIOS',
  hardwareGpus: 'GPUs',
  hardwareOs: 'Operating system',
  hardwareKernel: 'Kernel',
  hardwareArch: 'Architecture',
  hardwareHostname: 'Hostname',
  hardwareAgentVersion: 'Agent version',
  hardwareCpuModel: 'Model',
  hardwareCpuVendor: 'Vendor',
  hardwareCpuCores: 'Cores',
  hardwareCpuThreads: 'Threads',
  hardwareBaseClock: 'Base clock',
  hardwareRamTotal: 'Total',
  hardwareNoModules: 'No per-module detail available (total size only).',
  hardwareDimmLocator: 'Slot',
  hardwareDimmSize: 'Size',
  hardwareDimmType: 'Type',
  hardwareDimmSpeed: 'Speed',
  hardwareVendor: 'Vendor',
  hardwareProduct: 'Product',
  hardwareVersion: 'Version',
  hardwareGpuIndex: 'Index',
  hardwareGpuName: 'Name',
  hardwareGpuVram: 'VRAM',
  hardwareGpuDriver: 'Driver',
  hardwareGpuUuid: 'UUID',
  captureDialogTitle: 'Communication',
  captureReqHeaders: 'Request headers',
  captureReqBody: 'Request body',
  captureRespHeaders: 'Response headers',
  captureRespBody: 'Response body',
  captureTranslatedReqTitle: 'Translated upstream request',
  captureTranslatedRespTitle: 'Translated upstream response',
  captureTranslatedNote:
    'Present only when the built-in translation was used (the communication sent to / received from the upstream).',
  capturePretty: 'Pretty',
  captureRaw: 'Raw',
  captureChat: 'Chat',
  captureCopy: 'Copy',
  captureTruncated: 'Truncated',
  captureHeaderValue: 'Value',
  captureHttpStatus: 'HTTP status',
  captureCreatedAt: 'Timestamp',
  captureClose: 'Close',
  captureSecurityNote:
    'Stored encrypted; sensitive headers are removed. Access is limited to the owner and admins.',
  captureDelete: 'Delete',
  captureDeleteConfirm:
    'Delete this communication? The request stays in the list, but without its content.',
  captureLocked: 'Secret communication (owner-only)',
  captureMarkSecret: 'Mark secret',
  captureMarkVisible: 'Make visible',
  captureThinking: 'Reasoning',
  captureOutput: 'Output',
  logsNav: 'Logs',
  logsTitle: 'Gateway logs',
  logsLevelLabel: 'Log level',
  logsLevelTrace: 'Trace',
  logsLevelDebug: 'Debug',
  logsLevelInfo: 'Info',
  logsLevelWarn: 'Warning',
  logsLevelError: 'Error',
  logsPause: 'Paused',
  logsLive: 'Live',
  logsClear: 'Clear',
  logsEmpty: 'No logs yet.',
  logsColTime: 'Time',
  logsColLevel: 'Level',
  logsColMsg: 'Message',
  logsTracingLabel: 'Tracing',
  logsTracingHelp:
    "Shows every method call as a span here when Tracing is ON and the level is 'trace'.",
  services: 'Services',
  servicesIntro: 'Create and manage services (service accounts) for autonomous processes.',
  serviceListTitle: 'Service list',
  serviceCreate: 'Create service',
  serviceColTokenCount: 'Tokens',
  serviceColDelegates: 'Delegates',
  serviceNameLabel: 'Name',
  serviceDescriptionLabel: 'Description',
  serviceStatusLabel: 'Status',
  serviceAllowedModelsLabel: 'Model allowlist',
  serviceAllowedModelsHelp: 'Empty = every model allowed.',
  serviceDelegatesLabel: 'Delegates',
  serviceDelegatesFullGroup: 'Full delegates',
  serviceDelegatesFullHelp:
    'May change every service setting (allowlist, delegates, status, delete).',
  serviceDelegatesTokenGroup: 'Token delegates',
  serviceDelegatesTokenHelp: 'May manage service tokens only, not settings.',
  serviceDelegatesAddLabel: 'Add delegate',
  serviceDelegatesAdd: 'Add',
  serviceDelegatesEmpty: 'No delegates',
  serviceDelegatesRemove: 'Remove',
  serviceSettingsTitle: 'Settings',
  serviceSettingsReadOnlyNote: 'Only full delegates and admins can edit these settings.',
  serviceActionDelete: 'Delete',
  serviceDeleteConfirm: 'Delete this service?',
  serviceTokensTitle: 'Service tokens',
  serviceTokensIntro: 'Create, rotate, and delete tokens for this service.',
  serviceTokenCreate: 'Create token',
  serviceTokenColPrefix: 'Prefix',
  serviceTokenColExpires: 'Expires',
  serviceTokenColLastUsed: 'Last used',
  serviceTokenCurlLabel: 'Example request',
  serviceAdminGroupLabel: 'Admin group(s)',
  serviceAdminGroupAuto: (name: string) => `Admin group: ${name}`,
  serviceAdminGroupSystemGroupLabel: 'System group',
  serviceAdminGroupSystemGroupAuto: (name: string) => `System group: ${name}`,
  serviceNoAdminGroupHint:
    'You do not manage an admin group with service management — ask an owner/co-manager to add you.',
  serviceAdminGroupsSectionTitle: 'Admin groups',
  serviceAdminGroupsSave: 'Save admin groups',
  serviceAdminGroupsSaved: 'Admin groups saved.',
  // Service-side resource-group self-service (#183 Phase 0): the service-manager
  // analogue of the serverResourceGroups* keys.
  serviceResourceGroupsTitle: 'Resource groups',
  serviceResourceGroupsColGroup: 'Resource group',
  serviceResourceGroupsColMember: 'Member',
  serviceResourceGroupsEmpty: 'No eligible resource groups.',
  serviceResourceGroupsJoinError: 'Could not add the service.',
  serviceResourceGroupsLeaveError: 'Could not remove the service.',
  resourceGroups: 'Resources',
  resourceGroupsIntro: 'Resource groups bundle servers under an admin-group linkage.',
  resourceGroupListTitle: 'Resource group list',
  resourceGroupCreate: 'Create resource group',
  resourceGroupNameLabel: 'Name',
  resourceGroupStatusLabel: 'Status',
  resourceGroupColSystemGroup: 'System group',
  resourceGroupColAdminGroups: 'Admin groups',
  resourceGroupColServers: 'Servers',
  resourceGroupSettingsTitle: 'Settings',
  resourceGroupActionDelete: 'Delete',
  resourceGroupDeleteConfirm: 'Delete this resource group?',
  resourceGroupAdminGroupLabel: 'Admin group(s)',
  resourceGroupAdminGroupAuto: (name: string) => `Admin group: ${name}`,
  resourceGroupAdminGroupSystemGroupLabel: 'System group',
  resourceGroupAdminGroupSystemGroupAuto: (name: string) => `System group: ${name}`,
  resourceGroupNoAdminGroupHint:
    'You do not manage an admin group with resource management — ask an owner/co-manager to add you.',
  resourceGroupAdminGroupsSectionTitle: 'Admin groups',
  resourceGroupAdminGroupsSave: 'Save admin groups',
  resourceGroupAdminGroupsSaved: 'Admin groups saved.',
  resourceGroupServersSectionTitle: 'Servers',
  resourceGroupServersLabel: 'Servers in this resource group',
  resourceGroupServersSave: 'Save servers',
  resourceGroupServersSaved: 'Servers saved.',
  // The provider-account ("Anbieter") panel of the resource-group detail (#183).
  resourceGroupVendorAccountsSectionTitle: 'Provider accounts',
  resourceGroupVendorAccountsLabel: 'Provider accounts in this resource group',
  resourceGroupVendorAccountsSave: 'Save provider accounts',
  resourceGroupVendorAccountsSaved: 'Provider accounts saved.',
  resourceGroupProvisionsSectionTitle: 'Provisioned for',
  resourceGroupProvisionsColKind: 'Kind',
  resourceGroupProvisionsColTarget: 'Target',
  resourceGroupProvisionsEmpty: 'No provisions.',
  resourceGroupProvisionsAddKindLabel: 'Kind',
  resourceGroupProvisionsAddTargetLabel: 'Target',
  resourceGroupProvisionsAddAction: 'Add',
  resourceGroupProvisionsRemoveAction: 'Remove',
  resourceGroupProvisionsSave: 'Save provisions',
  resourceGroupProvisionsSaved: 'Provisions saved.',
  resourceGroupProvisionsNoTargetsHint: 'No eligible targets for this kind.',
  resourceGroupProvisionKindUser: 'User',
  resourceGroupProvisionKindUserGroup: 'User group',
  resourceGroupProvisionKindAdminGroup: 'Admin group',
  resourceGroupProvisionKindService: 'Service',
  resourceGroupStorageProvisionsSectionTitle: 'Storage access',
  resourceGroupStorageProvisionsEmpty: 'No storage access granted.',
  resourceGroupStorageProvisionsAddKindLabel: 'Storage access: kind',
  resourceGroupStorageProvisionsAddTargetLabel: 'Storage access: target',
  resourceGroupStorageProvisionsAddAction: 'Add storage access',
  resourceGroupStorageProvisionsRemoveAction: 'Remove storage access',
  resourceGroupStorageProvisionsSave: 'Save storage access',
  resourceGroupStorageProvisionsSaved: 'Storage access saved.',
  errorResourceGroupProvisionTargetInvalid: 'The selected target is invalid or not visible.',
  // Vendor accounts ("Anbieter"): the user's own accounts at external AI
  // vendors. The error* labels each carry exactly one backend code
  // (portal_vendor_account_endpoints.go); they stay distinct on purpose.
  providers: 'Providers',
  providersIntro:
    'Manage your own accounts with external AI providers (e.g. OpenAI, Anthropic). Credentials are only stored and never shown again. An OpenAI account with an API key serves gpt-6-luna on both decisions endpoints.',
  vendorAccountListTitle: 'Provider accounts',
  vendorAccountListEmpty: 'No provider accounts yet.',
  vendorAccountCreate: 'Add provider account',
  vendorAccountNameLabel: 'Name',
  vendorAccountVendorLabel: 'Provider',
  vendorAccountAuthTypeLabel: 'Authentication',
  vendorAccountStatusLabel: 'Status',
  vendorAccountColVendor: 'Provider',
  vendorAccountColAuthType: 'Authentication',
  vendorAccountColCredential: 'Credentials',
  vendorAccountCredentialSet: 'Stored',
  vendorAccountCredentialMissing: 'Missing',
  vendorAccountStatusNeedsReconnect: 'Reconnect',
  vendorOpenAI: 'OpenAI',
  vendorAnthropic: 'Anthropic',
  vendorXAI: 'xAI (Grok)',
  vendorOpenRouter: 'OpenRouter',
  vendorKilo: 'Kilo Gateway',
  vendorGoogle: 'Google Gemini',
  vendorGoogleNative: 'Google Gemini (native)',
  vendorOpenAICompatible: 'Custom (OpenAI-compatible)',
  vendorAuthApiKey: 'API key',
  vendorAuthSubscription: 'Subscription',
  vendorAccountApiKeyLabel: 'API key',
  vendorAccountApiKeySetPlaceholder: '•••• set',
  vendorAccountApiKeyClear: 'Clear key',
  vendorAccountApiKeyNote:
    'The key is only stored and never shown again. Enter a new key to replace it.',
  vendorAccountSettingsTitle: 'Settings',
  vendorAccountActionDelete: 'Delete',
  vendorAccountDeleteConfirm: 'Delete this provider account?',
  // Sharing a provider account with the co-managers of its management groups
  // (#183): the share-level control, the management-group editor and the
  // read-only view of a member that only borrows the account through a resource
  // group. "Owner" is the account's owner, "co-manager" a co-manager of a
  // management group who holds the vendor-account permission there.
  vendorAccountSharedBy: 'Shared by',
  vendorAccountShareTitle: 'Sharing',
  vendorAccountShareIntro:
    'Sets how far this provider account is shared with the co-managers of its management groups.',
  vendorAccountShareLevelLabel: 'Sharing level',
  vendorAccountShareLevelNone: 'Not shared',
  vendorAccountShareLevelShared: 'Shared',
  vendorAccountShareLevelFull: 'Fully shared',
  vendorAccountShareLevelNoneNote: 'Only the owner can manage and use this account.',
  vendorAccountShareLevelSharedNote:
    'Co-managers of the management groups can view and operate the account. Credentials, management groups and deletion stay with the owner.',
  vendorAccountShareLevelFullNote:
    'Co-managers of the management groups may also manage credentials, management groups and deletion, and take the sharing back.',
  vendorAccountShareSubscriptionNote:
    'A subscription account can be shared at most as "Shared". The connection test and the model and usage refresh stay with the owner.',
  vendorAccountShareTargetLabel: 'New level',
  vendorAccountShareRaiseAction: (level: string) => `Raise to "${level}"`,
  vendorAccountShareLowerAction: (level: string) => `Lower to "${level}"`,
  vendorAccountShareStopAction: 'Stop sharing',
  vendorAccountShareStopConfirm:
    "Really stop sharing? The account's management groups and resource group links are removed.",
  vendorAccountShareKeepGroupsNote: 'The existing management groups are kept.',
  vendorAccountShareNoGroupsHint:
    'The account has no management group. Assign a management group below first.',
  vendorAccountShareReadOnlyNote: "This account's sharing is managed by its owner.",
  vendorAccountShareSaved: 'Sharing saved.',
  vendorAccountShareUsageLabel: 'Share usage figures (rate limits and spend) with members',
  vendorAccountShareUsageHelp:
    "Members then see the account's rate limits and spend in the portal (account page and dashboard), and its rate-limit windows in Claude Code and Codex.",
  vendorAccountShareUsageSaved: 'Setting saved.',
  // Shown in place of the sharing controls while sharing is switched off (the
  // vendor_account_sharing_enabled system setting): every account behaves as
  // personal, so nothing can be raised, lowered or reassigned.
  vendorAccountSharingOffNotice:
    'Sharing provider accounts is disabled. A system administrator can enable it in the system settings. Until then every account behaves as personal; stored sharing is kept and applies again once sharing is enabled.',
  vendorAccountSharingOffStoredLevel: (level: string) => `Stored sharing level: ${level}`,
  vendorAccountAdminGroupLabel: 'Admin group(s)',
  vendorAccountAdminGroupAuto: (name: string) => `Admin group: ${name}`,
  vendorAccountAdminGroupSystemGroupLabel: 'System group',
  vendorAccountAdminGroupSystemGroupAuto: (name: string) => `System group: ${name}`,
  vendorAccountNoAdminGroupHint:
    'You do not manage an admin group with provider-account management — ask an owner/co-manager to add you.',
  vendorAccountAdminGroupsSectionTitle: 'Admin groups',
  vendorAccountAdminGroupsSave: 'Save admin groups',
  vendorAccountAdminGroupsSaved: 'Admin groups saved.',
  // The owner's resource-group link of a shared provider account (#183): the
  // provider-account analogue of the serverResourceGroups* keys.
  vendorAccountResourceGroupsTitle: 'Resource groups',
  vendorAccountResourceGroupsColGroup: 'Resource group',
  vendorAccountResourceGroupsColMember: 'Member',
  vendorAccountResourceGroupsEmpty: 'No eligible resource groups.',
  vendorAccountResourceGroupsJoinError: 'Could not add the provider account.',
  vendorAccountResourceGroupsLeaveError: 'Could not remove the provider account.',
  vendorGroupsTitle: 'Groups',
  vendorGroupsIntro:
    'A group bundles several accounts at the same provider. Requests go to the first usable account in order; once it is exhausted the gateway switches to the next.',
  vendorGroupsEmpty: 'No groups yet.',
  vendorGroupCreate: 'Add group',
  vendorGroupCreateTitle: 'New group',
  vendorGroupEditTitle: 'Edit group',
  vendorGroupActionEdit: 'Edit',
  vendorGroupDeleteConfirm: 'Really delete this group? The accounts are kept.',
  vendorGroupThresholdFiveHour: '5-hour threshold (%)',
  vendorGroupThresholdWeekly: 'Weekly threshold (%)',
  vendorGroupThresholdCredits: 'Credits threshold (%)',
  vendorGroupThresholdHint:
    'Applies only where the account reports this category. From this usage on the group switches to the next account (1–100).',
  vendorGroupThresholdInvalid: 'Thresholds must be whole numbers from 1 to 100.',
  vendorGroupMembersTitle: 'Group accounts',
  vendorGroupMembersEmpty: 'No accounts in the group yet.',
  vendorGroupMemberPosition: (n: number) => `Position ${n}`,
  vendorGroupMemberMoveUp: (name: string) => `Move ${name} up`,
  vendorGroupMemberMoveDown: (name: string) => `Move ${name} down`,
  vendorGroupMemberRemove: (name: string) => `Remove ${name}`,
  vendorGroupMemberAddLabel: 'Add account',
  vendorGroupMemberAddNone: 'No further accounts of this provider available.',
  vendorGroupMemberFreeAt: (when: string) => `Free from ${when}`,
  vendorGroupStateActive: 'In use',
  vendorGroupStateAvailable: 'Ready',
  vendorGroupStateOverThreshold: 'Over threshold',
  vendorGroupStateCooldown: 'Paused (limit)',
  vendorGroupStateNotUsable: 'Not usable',
  vendorGroupReasonDisabled: 'Account disabled',
  vendorGroupReasonNeedsReconnect: 'Reconnect needed',
  vendorGroupReasonSubscriptionsDisabled: 'Subscriptions disabled',
  vendorGroupReasonNotReachable: 'Not reachable',
  vendorAccountMemberTitle: 'Shared account',
  vendorAccountMemberNote:
    'This account is provided through a resource group. Its models can be used, but the account itself cannot be managed.',
  vendorAccountSubscriptionCreateNote:
    'The account is created without credentials first. You can then connect it to your subscription from its detail page.',
  // Shown on every subscription account while the system admin has turned
  // vendor_subscriptions_enabled off: the account is kept but cannot be used.
  vendorAccountSubscriptionsDisabledNotice:
    'Subscription accounts are currently disabled. This account cannot be used until a system administrator allows them again.',
  // The create form's reason for the disabled "Subscription" authentication option.
  vendorAccountSubscriptionsUnavailableNote:
    'Subscription accounts are currently disabled by a system administrator, so only API key authentication is available.',
  // The optional model-id prefix of an account, plus the Models panel (the
  // account's current models and the "refresh models" action).
  vendorAccountModelPrefixLabel: 'Model prefix (optional)',
  vendorAccountModelPrefixNote:
    'Put in front of every model ID, e.g. "chatgpt/" → models appear as "chatgpt/gpt-6-luna". Allowed: letters, digits and . _ ~ : / @ + - (at most 64 characters, no "..").',
  // The base URL of a configurable-root account (create form; read-only on the
  // detail) and the note that such an account is api-key only.
  vendorAccountBaseUrlLabel: 'Base URL',
  vendorAccountBaseUrlNote:
    "Leave empty to use the provider's default address. https only, without credentials, query or fragment. Cannot be changed after the account is created.",
  vendorAccountBaseUrlCustomNote:
    'Required: the address of the OpenAI-compatible API without "/v1", e.g. "https://llm.example.com". https only, without credentials, query or fragment. Cannot be changed after the account is created.',
  vendorAccountApiKeyOnlyNote: 'This provider supports API key authentication only.',
  vendorModelsTitle: 'Models',
  vendorModelsIntro:
    'The models this account provides. The model ID is the ID clients request the model by at the gateway (including the prefix).',
  vendorModelsRefreshAction: 'Refresh models',
  vendorModelsListLabel: 'Account models',
  vendorModelsColName: 'Name',
  vendorModelsColId: 'Model ID',
  vendorModelsEmpty: 'No models are stored for this account yet.',
  vendorModelsRefreshed: (n: number) => (n === 1 ? '1 model refreshed' : `${n} models refreshed`),
  vendorModelsRefreshUnverifiable: 'Models could not be refreshed',
  vendorModelsRefreshUnchanged: 'The existing models are unchanged.',
  vendorModelsRefreshReconnect: (connectTitle: string) =>
    `The account has to be reconnected before its models can be refreshed: sign in again in the "${connectTitle}" section.`,
  vendorConnectTitle: 'Connect subscription',
  vendorConnectIntro:
    'Connect this account to a subscription (for example Claude Pro/Max or ChatGPT). Credentials are only stored and never shown again.',
  vendorConnectStatusLabel: 'Connection',
  vendorConnectStatusConnected: 'Connected',
  vendorConnectStatusNotConnected: 'Not connected',
  vendorConnectReconnectNote: 'Connecting again replaces the stored credentials.',
  vendorConnectNeedsReconnectNote:
    'The stored sign-in could not be renewed. The account needs to be connected again.',
  vendorConnectSuccess: 'Account connected',
  vendorConnectBrowserTitle: 'Browser sign-in',
  vendorConnectBrowserIntro: 'Sign in at the provider, then paste the code it shows afterwards.',
  vendorConnectBeginAction: 'Connect',
  vendorConnectBeginAgainAction: 'Start over',
  vendorConnectStepOpen: '1. Open the sign-in',
  vendorConnectStepOpenNote: 'The sign-in opens in a new tab. Come back to this tab afterwards.',
  vendorConnectOpenLogin: 'Open login',
  vendorConnectStepPaste: '2. Paste the code',
  vendorConnectCodeLabel: 'Code',
  vendorConnectCodeNote:
    'Paste the code the provider shows after the sign-in, or "code#state", or the full address you were redirected to (even if that page does not load).',
  vendorConnectCompleteAction: 'Complete',
  vendorConnectImportTitle: 'Token import',
  vendorConnectImportIntro:
    "Paste tokens you already hold, for example from a command-line client's credentials file. They are only stored and never shown again.",
  vendorConnectAccessTokenLabel: 'Access token',
  vendorConnectRefreshTokenLabel: 'Refresh token (optional)',
  vendorConnectExpiresAtLabel: 'Expires at (optional)',
  vendorConnectExpiresAtNote: 'If left empty, the expiry is treated as unknown.',
  vendorConnectImportAction: 'Import tokens',
  vendorConnectGuideTitle: 'Where do I find the token?',
  vendorConnectGuideClaudeTitle: 'Claude Code',
  vendorConnectGuideClaudeBody:
    'File ~/.claude/.credentials.json, field claudeAiOauth.accessToken. On macOS, alternatively the Keychain entry "Claude Code-credentials". The command claude setup-token creates a long-lived token.',
  vendorConnectGuideCodexTitle: 'Codex',
  vendorConnectGuideCodexBody: 'File ~/.codex/auth.json, field tokens.access_token.',
  vendorConnectFileAction: 'Upload auth.json / .credentials.json',
  vendorConnectFileNote:
    'The file is read in this browser only and never uploaded. Only the access token, refresh token and expiry are sent, and the import starts right away.',
  vendorConnectManualHint: 'Or paste the tokens by hand:',
  vendorConnectFileTooLarge:
    'The file is too large (1 MiB at most). A credential file is only a few KiB; was the right file chosen?',
  vendorConnectFileReadFailed: 'The file could not be read.',
  vendorConnectFileVendorMismatch: (fileVendor: string, accountVendor: string) =>
    `This file is for ${fileVendor}, but this account is an ${accountVendor} account. Choose a matching file.`,
  vendorConnectFileErrorNotJson:
    'The file is not valid JSON. Upload the credential file unchanged.',
  vendorConnectFileErrorNotObject:
    'The file must contain a JSON object, like the auth.json of Codex or the .credentials.json of Claude Code.',
  vendorConnectFileErrorUnrecognised:
    'The file is not a recognised credential file. Upload an auth.json from Codex or a .credentials.json from Claude Code.',
  vendorConnectFileErrorAmbiguous:
    'The file looks like both a Codex auth.json and a Claude Code .credentials.json. Rename it to auth.json or .credentials.json, or upload only one of them.',
  vendorConnectFileErrorClaudeNoAccessToken:
    'The Claude Code file has no claudeAiOauth.accessToken. Upload a .credentials.json that holds an access token.',
  vendorConnectFileErrorCodexIdTokenOnly:
    'This auth.json has an id_token but no tokens.access_token. The id_token is an identity token and cannot be imported. Upload a file that holds the access_token, or paste the access_token itself.',
  vendorConnectFileErrorCodexNoAccessToken:
    'This auth.json has no tokens.access_token. Sign in to Codex with ChatGPT so that auth.json holds an access_token; an API key alone cannot be imported.',
  vendorConnectDeviceTitle: 'Device code',
  vendorConnectDeviceIntro:
    'OpenAI only. Enter a short code on the provider page; the connection then completes here automatically. Works for a remote gateway too.',
  vendorConnectDeviceStartAction: 'Start device code',
  vendorConnectDeviceCodeLabel: 'Confirmation code',
  vendorConnectDeviceInstructions:
    'Open the provider page, enter this code there and confirm the sign-in. This page waits and completes the connection automatically.',
  vendorConnectDeviceOpenAction: 'Open page',
  vendorConnectDeviceWaiting: 'Waiting for approval at the provider …',
  vendorConnectDeviceRetrying: 'The provider cannot be reached right now. Still trying …',
  vendorConnectDeviceTimedOut:
    'Timed out: the code was not confirmed in time. Start the device code again.',
  vendorUsageTitle: 'Usage & limits',
  dashboardVendorUsageTitle: 'Providers — usage & limits',
  dashboardVendorGroupsTitle: 'Providers — groups',
  dashboardVendorGroupActiveMember: (name: string) => `Active: ${name}`,
  dashboardVendorGroupNoActiveMember: 'No account usable',
  dashboardVendorGroupLineActive: 'active',
  dashboardVendorGroupLineReady: 'ready',
  dashboardVendorGroupLineOverThreshold: (detail: string, freeAt: string) =>
    `over threshold: ${detail}, free from ${freeAt}`,
  dashboardVendorGroupLineOverThresholdBare: 'over threshold',
  dashboardVendorGroupLineCooldown: (until: string, model: string) =>
    `blocked until ${until} (${model})`,
  dashboardVendorGroupLineNotUsable: (reason: string) => `not usable: ${reason}`,
  dashboardVendorGroupWindowFiveHour: '5h',
  dashboardVendorGroupWindowWeekly: 'week',
  dashboardVendorGroupWindowCredits: 'credits',
  vendorUsageIntro:
    'Usage as a percentage of the provider limit; the provider does not publish absolute values. Only the limits the provider reports for this account are shown. The figures are refreshed with every request the gateway serves.',
  vendorUsageFiveHour: '5-hour limit',
  vendorUsageWeekly: 'Weekly limit',
  vendorUsagePercentUsed: (pct: number) => `${pct}% used`,
  vendorUsageResetsIn: (time: string) => `Resets in ${time}`,
  vendorUsageResetPassed: 'The window has since reset; the value updates with the next request.',
  vendorUsageEmpty: 'No limits from the provider are known for this account yet.',
  vendorUsageCreditBalance: 'Credit balance',
  vendorUsageIntroSpend:
    'Usage at the provider: the share of the limit and the credit allowance of the plan, as far as the provider reports it. The credit allowance is not updated with every request, but when this view is opened (at most every five minutes), with the refresh button, when the models are refreshed and when the account is reconnected.',
  vendorUsageSpendLabel: 'Credit allowance',
  vendorUsageCredits: 'Credits',
  vendorUsageSpendNumber: (n: number) =>
    n.toLocaleString('en-US', { maximumFractionDigits: 1, useGrouping: false }),
  vendorUsageSpendLine: (amount: string, pct: number) => `${amount} (${pct}%)`,
  vendorUsageSpendUsed: (used: string, unit: string) => `${used} ${unit} used`,
  vendorUsageSpendLimit: (limit: string, unit: string) => `Limit: ${limit} ${unit}`,
  vendorUsageUnlimited: 'Unlimited',
  vendorUsageNoCredits: 'No credits',
  vendorUsageUpdatedAt: (ago: string) => `Last updated: ${ago}`,
  vendorUsageRefreshAction: 'Refresh',
  vendorUsageRefreshed: 'Usage refreshed',
  vendorUsageRefreshUnverifiable: 'Usage could not be refreshed',
  vendorUsageRefreshUnchanged: 'The existing figures are unchanged.',
  vendorUsageRefreshUnsupported: 'The usage of this account cannot be queried from the provider.',
  vendorCheckTitle: 'Check credentials',
  vendorCheckIntro:
    'The test only asks the provider whether the stored credentials are accepted. It does not check whether a specific model is available: if a chat fails although the credentials are valid, the cause is the model, not the login.',
  vendorCheckAction: 'Test connection',
  vendorCheckValid: 'Credentials valid',
  vendorCheckInvalid: 'Credentials rejected',
  vendorCheckUnverifiable: 'Could not verify credentials',
  vendorCheckDetail: (detail: string) => `Technical detail: ${detail}`,
  errorVendorAccountNotFound: 'Provider account not found',
  errorVendorAccountNameRequired: 'Provider account name is required',
  errorVendorAccountVendorInvalid: 'Invalid provider',
  errorVendorAccountAuthTypeInvalid: 'Invalid authentication type',
  errorVendorAccountStatusInvalid: 'Invalid provider account status',
  errorVendorAccountForbidden: 'You are not allowed to do this on the provider account',
  errorVendorAccountApiKeyNotAllowed:
    'An API key can only be set on an account with API-key authentication',
  errorVendorAccountApiKeyInvalid:
    'The API key must not be blank; use the "Clear key" button to remove it',
  errorVendorAccountApiKeyKeyRequired:
    'An encryption key is required on the gateway to store an API key',
  errorVendorAccountsModuleDisabled:
    'Provider accounts are disabled. A system administrator can enable them in the system settings.',
  errorVendorSubscriptionsDisabled:
    'Subscription accounts are disabled. A system administrator can allow them in the system settings. API-key accounts are not affected.',
  // Sharing (#183): the two sharing switches, and the 400/409 refusals of the
  // share-level and management-group endpoints. Each carries exactly one code.
  errorVendorAccountsSharingDisabled:
    'Sharing provider accounts is disabled. A system administrator can enable it in the system settings.',
  errorVendorSubscriptionSharingDisabled:
    'Sharing subscription accounts is disabled. A system administrator can allow it in the system settings. API-key accounts are not affected.',
  errorVendorAccountShareLevelUnchanged:
    "The account's sharing level has changed in the meantime. Refresh the view and try again.",
  errorVendorAccountSubscriptionShareCapped:
    'A subscription account can be shared at most as "Shared", never fully.',
  errorVendorAccountAdminGroupRequired: 'At least one management group is required to share.',
  errorVendorAccountAdminGroupInvalid:
    'One of the selected management groups is invalid or may not be used.',
  errorVendorAccountAdminGroupParentMismatch:
    'The management groups must sit under the same system group.',
  errorVendorAccountRootMismatch:
    'The management groups must sit under the system group the account is already shared in.',
  errorVendorAccountNotShared:
    'This is only possible for a shared account. Raise the sharing level first.',
  errorResourceGroupVendorAccountSystemGroupMismatch:
    "The provider account must belong to the resource group's system group.",
  errorVendorAccountNotSubscription:
    'Only an account with subscription authentication can be connected to a subscription',
  errorVendorAccountConnectTokenRequired: 'An access token is required',
  errorVendorAccountConnectCodeRequired: 'Paste the code the provider showed after the sign-in',
  errorVendorAccountConnectState:
    'No sign-in is in progress for this account, it has expired, or the pasted state does not match. Start the sign-in again.',
  errorVendorAccountConnectRejected:
    'The provider rejected the code. Check it or start the sign-in again.',
  errorVendorAccountConnectUpstream:
    'The provider could not be reached or answered unexpectedly. Try again later.',
  errorVendorAccountConnectKeyRequired:
    'An encryption key on the gateway is required to store a subscription',
  errorVendorAccountConnectFailed: 'The account could not be connected',
  errorVendorAccountConnectInvalidCredentials:
    'The provider rejected the token. Check that it is current, copied completely, and an access token (not an id_token). Nothing was stored.',
  errorVendorAccountCheckFailed: 'The connection could not be tested',
  errorVendorAccountCredentialUnreadable:
    'The stored credentials could not be read. Reconnect the account (for an API key, set the key again).',
  errorVendorAccountDeviceNotSupported:
    'The device-code login is available for OpenAI accounts only',
  errorVendorAccountDeviceConnectState:
    'No device-code login is in progress for this account, or it has expired. Start the device code again.',
  errorVendorAccountModelPrefixInvalid:
    'Invalid model prefix: at most 64 characters of letters, digits and . _ ~ : / @ + -, without ".."',
  errorVendorAccountBaseUrlRequired:
    'A base URL is required for a custom OpenAI-compatible provider',
  errorVendorAccountBaseUrlInvalid:
    'Invalid base URL: only an https address without credentials, query or fragment is allowed',
  errorVendorAccountRefreshFailed: 'The models could not be refreshed',
  errorVendorAccountUsageRefreshFailed: 'The usage could not be refreshed',
  errorVendorAccountGroupNotFound: 'Group not found',
  errorVendorAccountGroupNameRequired: 'The group needs a name',
  errorVendorAccountGroupVendorInvalid: 'Unknown provider for the group',
  errorVendorAccountGroupModelPrefixInvalid:
    'Invalid model prefix: at most 64 characters of letters, digits and . _ ~ : / @ + -, without ".."',
  errorVendorAccountGroupStatusInvalid: 'Invalid group status',
  errorVendorAccountGroupThresholdInvalid: 'Thresholds must be whole numbers from 1 to 100',
  errorVendorAccountGroupMemberVendorMismatch:
    'An account belongs to a different provider than the group',
  errorVendorAccountGroupMemberUnreachable: 'An account is not reachable for you',
  errorVendorAccountGroupMemberDuplicate: 'An account is in the group more than once',
  errorVendorAccountGroupPrefixConflict: 'This prefix collides with another account or group',
  errorVendorAccountGroupForbidden: 'You are not allowed to do this on the group',
  errorSystemVendorOpenAICodexClientVersionInvalid:
    'Invalid Codex client version: start with a digit, at most 64 characters of letters, digits and . _ + -',
  // System settings: the vendor-accounts master flag and the routing precedence.
  systemVendorAccountsIntro:
    'Optional provider module: users can store their own accounts with external AI providers (e.g. OpenAI, Anthropic).',
  systemVendorAccountsEnabledLabel: 'Enable providers',
  systemVendorAccountsEnabledNote:
    'Off (default): the "Providers" menu item is hidden and all provider features are disabled. Existing accounts are kept.',
  systemVendorSubscriptionsEnabledLabel: 'Allow subscription accounts',
  systemVendorSubscriptionsEnabledNote:
    "Subscription accounts (OAuth sign-in with a ChatGPT or Claude subscription) are experimental and against the vendors' consumer terms. Off: subscription accounts can no longer be created, connected or used; existing ones are kept but cannot be used. API-key accounts are not affected.",
  systemVendorAccountSharingEnabledLabel: 'Allow sharing of provider accounts',
  systemVendorAccountSharingEnabledNote:
    'Off (default): every provider account behaves as personal. Stored sharing is kept but has no effect, and the sharing controls (sharing level, management groups, resource groups) are hidden in the portal. On: administrators can share their own accounts with management groups and offer them through resource groups. Only takes effect while providers are enabled.',
  systemVendorSubscriptionSharingEnabledLabel: 'Allow sharing of subscription accounts',
  systemVendorSubscriptionSharingEnabledNote:
    'Subscription accounts are experimental and against the vendors\' consumer terms; they can be shared at most as "Shared". Only takes effect while sharing of provider accounts is allowed (it cannot be changed while that is off). Off: subscription accounts cannot be shared. API-key accounts are not affected.',
  systemVendorAccountRoutingModeLabel: 'Provider routing precedence',
  systemVendorAccountRoutingModeNote:
    "Whether a user's own provider account takes precedence over self-hosted and shared servers. Only takes effect while providers are enabled.",
  vendorRoutingModeVendorFirst: 'Own provider account first',
  vendorRoutingModeFallbackOnly: 'Provider account as fallback only',
  systemVendorOpenAICodexClientVersionLabel: 'Codex client version (OpenAI)',
  systemVendorOpenAICodexClientVersionNote:
    'Version of the Codex app the model discovery for OpenAI subscriptions identifies as. Raise it when OpenAI ships a new release, otherwise new models are missing. Leave empty for the default.',
  settingsAnthropicPromptCaching: 'Anthropic prompt caching',
  settingsAnthropicPromptCachingHelp:
    'Caches repeated context for Anthropic models (saves cost; experimental).',
  settingsResourceProvisioningEnforceLabel: 'Enforce resource-group provisioning',
  settingsResourceProvisioningEnforceHelp:
    "Off: provisioned targets are an additional grant (opt-in). On: only provisioned users/groups/services may use the resource group's servers (deny-by-default).",
  limitsTitle: 'Limits',
  limitsSubtitle:
    'Optional rate limits, quotas, and cost budgets for this principal. Blank/0 = off.',
  limitRateTitle: 'Rate limit',
  limitRateRequestsLabel: 'Requests (window)',
  limitRateWindowLabel: 'Window (seconds)',
  limitRequestQuotaTitle: 'Request quota',
  limitRequestQuotaLabel: 'Requests (period)',
  limitTokenQuotaTitle: 'Token quota',
  limitTokenQuotaLabel: 'Tokens (period)',
  limitCostBudgetTitle: 'Cost budget',
  limitCostBudgetLabel: 'Amount',
  limitPeriodLabel: 'Period',
  limitPeriodOff: 'Off',
  limitPeriodHour: 'Hour',
  limitPeriodDay: 'Day',
  limitPeriodWeek: 'Week',
  limitPeriodMonth: 'Month',
  errorLimitValidationFailed: 'Limit configuration is invalid.',
  vendorLimitBudgetTitle: 'Vendor cost budget',
  vendorLimitBudgetHelp:
    'Budget for the cost at external vendors. Empty/0 = off. Once reached a tolerance band applies, after which requests are blocked.',
  vendorLimitAmountLabel: 'Vendor amount',
  vendorLimitCurrencyLabel: 'Currency',
  vendorLimitToleranceLabel: 'Tolerance (%)',
  vendorLimitToleranceHelp: 'Empty = default (10 %)',
  vendorLimitStatusOk: 'OK',
  vendorLimitStatusWarning: 'Warning',
  vendorLimitStatusBlocked: 'Blocked',
  vendorLimitStatusUnavailable: 'Status unavailable',
  vendorLimitFigures: (spend: string, amount: string, currency: string) =>
    `${spend} / ${amount} ${currency}`,
  vendorLimitResetLine: (date: string) => `Resets on ${date}`,
  vendorLimitConversionMissing: 'Conversion rate missing',
  vendorLimitKindPerUser: 'My share of the account',
  vendorLimitKindTotal: 'Account total',
  vendorLimitsTitle: 'Limits',
  vendorLimitsSubtitle:
    'Cost limits for this account, per period. Once reached a tolerance band applies, after which requests are blocked.',
  vendorLimitsPerUser: 'Per co-user',
  vendorLimitsTotal: 'Account total',
  vendorLimitsRemove: 'Remove',
  vendorLimitsSave: 'Save limits',
  vendorLimitsUsersTitle: 'Spend per co-user',
  vendorLimitsUserColumn: 'Co-user',
  vendorLimitsSpendColumn: 'Spend',
  vendorLimitsStatusColumn: 'Status',
  vendorLimitsNoUsers: 'No spend in this period yet.',
  vendorLimitsDeletedUser: 'Deleted co-user',
  vendorLimitsMineTitle: 'My limits',
  vendorLimitsDashboardWarning: 'Vendor limit reached (tolerance running)',
  vendorLimitsDashboardBlocked: 'Vendor limit exceeded – requests blocked',
  vendorLimitsDashboardUnavailable: 'Vendor limit status currently unavailable',
  errorVendorLimitInvalid:
    'Invalid limit: amount positive, currency EUR or USD, period day, week or month, tolerance 0 to 100',
  errorLimitUserNotFound: 'User not found.',
  userActionLimits: 'Limits',
  userLimitsDialogSubtitle: "Applies to this user's entire usage (API tokens and chat/session).",
  limitUsageRequestsLine: (used: number, threshold: number) =>
    `${used} / ${threshold} requests this period`,
  limitUsageTokensLine: (used: number, threshold: number) =>
    `${used} / ${threshold} tokens this period`,
  limitUsageCostLine: (used: number, threshold: number) =>
    `${used} / ${threshold} cost this period`,
  groups: 'Groups',
  groupsIntro: 'Organize users into groups and control who can see, manage, and invite whom.',
  groupsSystemTitle: 'System groups',
  groupsAdminTitle: 'Admin groups',
  groupsUserTitle: 'My groups',
  groupsInvitationsTitle: 'Invitations',
  groupsInvitationsEmpty: 'No pending invitations.',
  groupsInvitedByLabel: 'Invited by',
  groupsColParent: 'Parent group',
  groupsColOwner: 'Owner',
  groupsColMembers: 'Members',
  groupsColManagers: 'Managers',
  groupsColMyRole: 'My role',
  groupsOwnerSelf: 'Me',
  groupsRoleOwner: 'Owner',
  groupsRoleManager: 'Manager',
  groupsRoleMember: 'Member',
  groupsPermUsers: 'User management',
  groupsPermGroup: 'Group changes',
  groupsPermServers: 'Server management',
  groupsPermServices: 'Service management',
  groupsPermResources: 'Resource management',
  groupsPermVendorAccounts: 'Provider account management',
  groupsPermStorageServers: 'Manage storage servers',
  groupsActionRename: 'Rename',
  groupsActionMembers: 'Manage members',
  groupsActionDelete: 'Delete',
  groupsActionLeave: 'Leave',
  groupsActionAccept: 'Accept',
  groupsActionDecline: 'Decline',
  groupsActionAdd: 'Add',
  groupsActionInvite: 'Invite',
  groupsActionPromote: 'Promote to manager',
  groupsActionDemote: 'Remove as manager',
  groupsActionRemoveMember: 'Remove member',
  groupsActionTransfer: 'Transfer ownership',
  groupsCreateSystemTitle: 'Create system group',
  groupsCreateAdminTitle: 'Create admin group',
  groupsCreateUserTitle: 'Create user group',
  groupsEditTitle: 'Rename group',
  groupsMembersTitle: (name: string) => `Members – ${name}`,
  groupsParentLabel: 'Parent group',
  groupsParentAuto: (name: string) => `Parent group: ${name}`,
  groupsNoSystemGroupHint:
    'You are not a member of any system group — please contact a system admin.',
  groupsNoAdminGroupHint: 'You are not a member of any admin group — please contact an admin.',
  groupsOwnerLabel: 'Owner (admin)',
  groupsOwnerNoSystemGroupHint: 'This admin is in no system group — assign them to one first.',
  groupsAddMembersLabel: 'Candidates',
  groupsAddMembersHelp: 'Choose users to add or invite.',
  groupsRosterLabel: 'Current members',
  groupsRosterEmpty: 'No members.',
  groupsMemberStateInvited: 'Invited',
  groupsManageLabel: 'Management',
  groupsPromoteSelectLabel: 'Member',
  groupsDemoteSelectLabel: 'Manager',
  groupsTransferSelectLabel: 'New owner',
  groupsDeleteConfirmTitle: 'Delete group?',
  groupsDeleteConfirmBody:
    'The group and all subgroups will be removed. This action cannot be undone.',
  groupsDeleteCoupledHint: (names) =>
    `This group is linked to these coupled projects: ${names}. Deleting it will turn them into normal, empty, ownerless projects.`,
  groupsLeaveConfirmTitle: 'Leave group?',
  groupsLeaveConfirmBody: 'You will be removed from this group.',
  groupsTransferConfirmTitle: 'Transfer ownership?',
  groupsTransferConfirmBody:
    'The given manager becomes the new owner of this group. This action cannot be directly undone.',
  errorGroupNotFound: 'Group not found.',
  errorGroupNameConflict: 'A group with this name already exists.',
  errorGroupNameInvalid: 'The group name is invalid.',
  errorGroupParentInvalid: 'The parent group is invalid.',
  errorGroupTierInvalid: 'The group tier is invalid.',
  errorGroupMemberNotVisible: 'This user is not visible to you.',
  errorGroupNotParentMember: 'The user is not a member of the parent group.',
  errorGroupCandidateInvalid: 'This user is not eligible for this action.',
  errorGroupForbidden: 'This action is not allowed.',
  errorUserNoSystemGroup:
    'You are not a member of any system group — please contact a system admin.',
  errorUserSystemGroupRequired: 'You belong to multiple system groups — please pick one.',
  errorUserSystemGroupInvalid: 'That system group is not valid or does not belong to you.',
  projects: 'Projects',
  projectsIntro: 'Attribute API tokens to projects and share management with users and groups.',
  projectName: 'Name',
  projectDescription: 'Description',
  projectsColOwner: 'Owner',
  projectsColMyRole: 'My role',
  projectsColMembers: 'Members',
  projectsColGroups: 'Groups',
  projectsColTotalTokens: 'Total tokens',
  projectsOwnerSelf: 'Me',
  projectsRoleOwner: 'Owner',
  projectsRoleMember: 'Member',
  projectsRoleNone: 'None',
  projectsActionRename: 'Rename',
  projectsActionMembers: 'Manage members',
  projectsActionTokens: 'Manage tokens',
  projectsActionDelete: 'Delete',
  projectsActionTransfer: 'Transfer ownership',
  projectsActionAdd: 'Add',
  projectsActionRemoveMember: 'Remove member',
  projectsActionRemoveGroup: 'Remove group',
  projectsCreateTitle: 'Create project',
  projectsEditTitle: 'Edit project',
  projectsMembersTitle: (name: string) => `Members – ${name}`,
  projectsMembersLabel: 'Members',
  projectsMembersEmpty: 'No members.',
  projectsGroupsLabel: 'Groups',
  projectsGroupsEmpty: 'No groups assigned.',
  projectsAddMembersLabel: 'Candidates (users)',
  projectsAddGroupsLabel: 'Candidates (groups)',
  projectsTransferLabel: 'Transfer ownership',
  projectsTransferSelectLabel: 'New owner',
  projectsDeleteConfirmTitle: 'Delete project?',
  projectsDeleteConfirmBody:
    'The project and all its assignments will be removed. This action cannot be undone.',
  projectsTransferConfirmTitle: 'Transfer ownership?',
  projectsTransferConfirmBody:
    'The selected member becomes the new owner of this project. This action cannot be directly undone.',
  errorProjectNotFound: 'Project not found.',
  errorProjectNameConflict: 'A project with this name already exists.',
  errorProjectTransferNotMember: 'The new owner must be a current member of the project.',
  errorProjectMemberNotVisible: 'This user is not visible to you.',
  errorProjectGroupNotVisible: 'This group is not visible to you.',
  errorProjectForbidden: 'This action is not allowed.',
  projectsCoupleToggle: 'Couple to a group',
  projectsCoupleSelectLabel: 'Group',
  projectsCoupleNewName: 'New group name',
  projectsCoupleModeSelect: 'Select an existing group',
  projectsCoupleModeCreate: 'Create a new group',
  projectsCoupledChip: (name: string) => `coupled: ${name}`,
  projectsCoupledNote: 'This project is coupled to a group — membership is managed via the group.',
  errorProjectCoupled: 'This project is coupled to a group; membership is managed via the group.',
  errorProjectCoupleGroupInvalid: 'That group is not a user group you own.',
  errorProjectCoupleAmbiguous: 'Choose either an existing group OR create a new one, not both.',
  projectsTokensTitle: (name: string) => `Tokens – ${name}`,
  projectsTokensLabel: 'Assigned tokens',
  projectsTokensEmpty: 'No tokens assigned.',
  projectsTokenOwner: 'Owner',
  projectsTokenDetach: 'Detach',
  projectsTokenDetachConfirmTitle: 'Detach token',
  projectsTokenDetachConfirmBody:
    'This token will no longer be attributed to this project. The token itself remains active.',
  projectsTokenDetached: 'Token detached.',
  projectsTokensColRequests: 'Requests',
  projectsTokensColPrompt: 'Prompt',
  projectsTokensColGenerated: 'Generated',
  projectsTokensColTotal: 'Tokens',
  projectsTokensTotalLabel: 'Project total',
  projectsTokensTotalNote:
    'The project total covers all usage ever attributed to this project — including usage from tokens that are no longer attached. It can therefore exceed the sum of the rows shown above.',
  errorTokenNotFound: 'Token not found.',
  systemAdminModeEnter: 'Enter system-admin mode',
  systemAdminModeLeave: 'Leave system-admin mode',
  systemAdminModeActive: 'System-admin mode active',
  systemAdminModeDialogTitle: 'Enter system-admin mode',
  systemAdminModeDialogBody: 'Enter your password to confirm.',
  systemAdminModePasswordLabel: 'Password',
  settingsSystemAdminRequirePassword: 'Require password for system-admin mode',
  activityNewRequests: (n: number) =>
    n === 1 ? '1 new request — refresh' : `${n} new requests — refresh`,
  activityRelativeTime: (secondsAgo: number) => {
    const s = Math.max(0, Math.floor(secondsAgo));
    if (s < 10) return 'just now';
    if (s < 60) return `${s} seconds ago`;
    const m = Math.floor(s / 60);
    if (m < 60) return m === 1 ? '1 minute ago' : `${m} minutes ago`;
    const h = Math.floor(m / 60);
    if (h < 24) return h === 1 ? '1 hour ago' : `${h} hours ago`;
    const d = Math.floor(h / 24);
    if (d < 30) return d === 1 ? '1 day ago' : `${d} days ago`;
    const mo = Math.floor(d / 30);
    if (mo < 12) return mo === 1 ? '1 month ago' : `${mo} months ago`;
    const y = Math.floor(d / 365);
    return y === 1 ? '1 year ago' : `${y} years ago`;
  },
  // Storage package upload dialog (Task 13).
  storageUploadTitle: 'Upload package',
  storageUploadKind: 'Kind',
  storageUploadKindBinary: 'Binary',
  storageUploadKindModel: 'Model',
  storageUploadKindBinaryDisabled: 'This storage server has no binaries directory configured.',
  storageUploadKindModelDisabled: 'This storage server has no models directory configured.',
  storageUploadChooseArchive: 'Choose archive (.zip or .tar.gz)',
  storageUploadChooseFiles: 'Choose files (1 to 64)',
  storageUploadName: 'Name',
  storageUploadVersion: 'Version',
  storageUploadCategory: 'Category',
  storageUploadSha256: 'Expected SHA-256 (optional)',
  storageUploadErrArchive: 'The archive must end in .zip or .tar.gz.',
  storageUploadErrName:
    'The name may only contain A-Z, a-z, 0-9, dot, underscore and hyphen (at most 128 characters, no leading or trailing dot).',
  storageUploadErrVersion: 'A binary needs a version made of the same characters as the name.',
  storageUploadErrFileName: 'This file name is not allowed as a path',
  storageUploadErrFileCount: 'A model has 1 to 64 files.',
  storageUploadErrDuplicate: 'File names must not differ only in letter case.',
  storageUploadErrSha256: 'A SHA-256 is 64 hexadecimal digits.',
  storageUploadErrEmptyFile: 'Empty files (0 bytes) cannot be uploaded.',
  storageUploadCancelledNote: 'The upload was cancelled on the storage server; please start again.',
  storageUploadStart: 'Upload',
  storageUploadCancel: 'Cancel upload',
  storageUploadClose: 'Close',
  storageUploadDone: 'Upload complete. The storage server is unpacking and verifying the package.',
  storageCategoryChat: 'Chat',
  storageCategoryEmbedding: 'Embedding',
  storageCategoryReranker: 'Reranker',
  storageCategoryImage: 'Image',
  storageCategoryAsr: 'Speech recognition (ASR)',
  storageCategoryTts: 'Speech synthesis (TTS)',
  storageCategoryOther: 'Other',
  errorStorageUploadSessionFailed: 'The storage server aborted the upload',
  errorStorageUploadHashMismatch:
    'The SHA-256 of the uploaded file does not match the expected one',
  errorStorageUploadSizeExceeded: 'The file is larger than announced',
  errorStorageUploadNoSpace: 'The storage server has not enough free space',
  errorStorageUploadInvalidRequest: 'Invalid upload request',
  errorStorageUploadChunkTooLarge: 'The data chunk is too large',
  errorStorageLengthRequired: 'The data chunk has no length',
  errorStorageUploadOffsetMismatch: 'The upload offset does not match the storage server',
  errorStorageUploadPending: 'The storage server has not accepted the upload yet',
  errorStorageChunkIncomplete: 'The data chunk did not arrive completely',
  errorStorageAgentUnreachable: 'The storage server is unreachable',
  errorStorageAgentBadResponse: 'The storage server answered unintelligibly',
  errorStorageUploadIoFailed: 'The storage server could not write the data',
  errorStorageUploadUnauthorized: 'The storage server rejected the gateway',
  errorStorageUploadInvalid: 'Invalid upload details',
  errorStorageVersionNotAllowed: 'A model has no version',
  errorStorageDirNotConfigured: 'The storage server has no directory configured for this',
  errorStorageSpaceUnknown: 'The free space of the storage server is not known',
  errorStorageSpaceInsufficient: 'The storage server has not enough free space',
  errorStorageNoSecurePath:
    'The gateway has no secure path to the storage server (TLS, NetBird or loopback)',
  errorStoragePackageExists: 'A package with this name already exists',
  errorStoragePackageBusy: 'The package is being processed',
  errorStorageManageForbidden: 'You lack the right to manage this storage server',
  errorStorageUploadNotFound: 'The upload no longer exists',
  errorStorageJobFinished: 'The upload has already ended',
  errorStorageSecretKeyRequired: 'An encryption key is required for this store',
  storageCatalogTitle: 'Packages',
  storageCatalogRefresh: 'Refresh',
  storageCatalogNotConfigured: 'Not configured on the agent',
  storageMissingDeclared: 'The agent does not declare the “storage” role.',
  storageMissingBinariesDir: 'The binaries directory is not set.',
  storageMissingModelsDir: 'The models directory is not set.',
  storageCatalogBinaries: 'Binaries',
  storageCatalogModels: 'Models',
  storageCatalogEmpty: 'No packages',
  storageColName: 'Name',
  storageColVersion: 'Version',
  storageColFormat: 'Format',
  storageColPlatform: 'Platform',
  storagePlatformUnknown: 'Platform unknown',
  storageScriptBadge: 'Script',
  storageNetworkBadge: 'Network',
  storageNetworkHint:
    'The install script needs network access (declared by the package; nothing blocks it).',
  storageEntrypoints: 'Entry points',
  storageColSize: 'Size',
  storageColSource: 'Source',
  storageColState: 'State',
  storageColActions: 'Actions',
  storageSourceUpload: 'Upload',
  storageSourceHF: 'Hugging Face',
  storagePackageStateIngesting: 'Ingesting',
  storagePackageStateReady: 'Ready',
  storagePackageStateMissing: 'Missing',
  storagePackageStateFailed: 'Failed',
  storagePackageStateDeleting: 'Deleting',
  storagePackageMissingHint: 'Files on the storage server are missing or were modified',
  storageShowHashes: 'Show SHA-256',
  storageHideHashes: 'Hide SHA-256',
  storageUploadAction: 'Upload',
  storageImportHFAction: 'Import from Hugging Face',
  storageDeletePackage: 'Delete',
  storageDeleteConfirmTitle: 'Delete package?',
  storageDeleteConfirmBody:
    'The package is removed from the storage server. This cannot be undone.',
  storageDeleteCancel: 'Cancel',
  storageHFTokenYes: 'HF token configured: yes',
  storageHFTokenNo: 'HF token configured: no',
  hfImportTitle: 'Import from Hugging Face',
  hfRepo: 'Repository (owner/name)',
  hfRevision: 'Revision (branch, tag or commit)',
  hfListFiles: 'List files',
  hfListing: 'Loading the file list …',
  hfListingTimeout: 'The file list did not arrive in time.',
  hfRetry: 'Try again',
  hfBack: 'Back',
  hfNotImportable: 'File name not allowed as a package path',
  hfTruncated: 'The list is incomplete: the repository holds more files than are shown.',
  hfFilesHeading: 'Files',
  hfName: 'Package name',
  hfImportStart: 'Import',
  hfNoFileChosen: 'Choose at least one file.',
  hfImportDone: 'The import is running. The “Jobs” view shows its progress.',
  hfClose: 'Close',
  storageJobsActive: 'Active jobs',
  storageJobsHistory: 'History',
  storageJobsNoneActive: 'No active jobs',
  storageJobsNoHistory: 'No jobs yet',
  storageJobsLoadMore: 'Load more',
  storageJobsCancel: 'Cancel',
  storageJobColKind: 'Kind',
  storageJobColPackage: 'Package',
  storageJobColUser: 'User',
  storageJobColResult: 'Result',
  storageJobColError: 'Error',
  storageJobColStarted: 'Started',
  storageJobColFinished: 'Finished',
  storageJobEta: 'ETA',
  storageJobKindUpload: 'Upload',
  storageJobKindHFImport: 'Hugging Face import',
  storageJobKindStorageDelete: 'Delete package',
  storageJobKindCopy: 'Copy',
  storageJobKindInstalledDelete: 'Delete installation',
  storageJobStateQueued: 'Queued',
  storageJobStateRunning: 'Running',
  storageJobStateDone: 'Done',
  storageJobStateFailed: 'Failed',
  storageJobStateCancelled: 'Cancelled',
  storageJobPhaseQueued: 'Queued',
  storageJobPhaseTransferring: 'Transferring',
  storageJobPhaseVerifying: 'Verifying',
  storageJobPhaseExtracting: 'Extracting',
  storageJobPhaseInstalling: 'Installing',
  storageJobPhaseScripting: 'Running install script',
  storageJobShowScriptLog: 'Show script log',
  storageJobHideScriptLog: 'Hide script log',
  storageActionCatalog: 'Packages',
  storageActionJobs: 'Jobs',
  errorStorageHFListingExpired: 'The file list expired; please request it again',
  errorStorageHFListingNotReady: 'The file list is not ready yet',
  errorStorageHFInvalidRepo: 'Invalid repository name (expected owner/name)',
  errorStorageHFListingLimit: 'Too many file lists requested; please try again later',
  errorStorageHFImportInvalid: 'Invalid import request',
  errorHFInvalidRepo: 'Invalid repository name',
  errorHFInvalidRequest: 'Invalid request to Hugging Face',
  errorHFNotFound: 'Repository or revision not found on Hugging Face',
  errorHFUnauthorized:
    'Access denied: the repository is gated or the HF token is missing or invalid',
  errorHFRateLimited: 'Hugging Face is rate limiting; please try again later',
  errorHFUnavailable: 'Hugging Face is unavailable',
  errorHFBadResponse: 'Hugging Face sent an unintelligible answer',
  errorHFHashMismatch: 'The SHA-256 of a file does not match Hugging Face',
  errorHFSizeMismatch: 'The size of a file does not match Hugging Face',
  errorHFIoFailed: 'The storage server could not write the file',
  errorHFNoSpace: 'The storage server has not enough free space',
  errorHFResultMismatch: 'The storage server reported different files than requested',
  errorJobAgentSilent: 'The storage server stopped reporting',
  errorJobFailed: 'The job failed',
  errorJobSnapshotInvalid: 'The job holds no valid package details',
  errorJobCancelled: 'The job was cancelled',
  errorJobCancelledInstalled:
    'The job was cancelled, but the files were already installed; the package can be deleted',
  errorUploadExpired: 'The upload expired',
  errorUploadResultMismatch: 'The storage server reported different files than uploaded',
  errorUploadInvalidSession: 'The upload session is invalid',
  errorUploadSessionUnknown: 'The storage server does not know this upload session (any more)',
  errorPackageFilesMissing: 'Files of the package are missing on the storage server',
  errorCopyTargetNotConfigured: 'No install directory is configured on the AI server',
  errorCopyKindNotConfigured:
    'No install directory is configured on the AI server for this package kind',
  errorCopyNoNetworkPath:
    'There is no secure network path between the storage server and the AI server (NetBird or TLS)',
  errorCopySpaceUnknown: 'The free space on the AI server is not known',
  errorCopySpaceInsufficient: 'The AI server does not have enough free space',
  errorCopyAlreadyRunning: 'This package is already being copied to the AI server',
  errorStorageCopyFailed: 'The copy job could not be created',
  errorStoragePackageNotReady: 'The package is not ready to be copied',
  errorStorageCopyInvalid: 'The copy request is invalid',
  errorCopyPackageDeleted: 'The package was deleted',
  errorCopyGrantExpired: 'The download grant has expired',
  errorCopySecretUnavailable: 'The copy job secret cannot be read',
  errorCopyResultInvalid: 'The AI server reported an invalid result',
  errorJobServerDeleted: 'The server was deleted',
  errorCopyHashMismatch: 'A file does not match its expected SHA-256',
  errorCopySizeMismatch: 'A file does not have the expected size',
  errorCopySourceChanged: 'The package changed on the storage server',
  errorCopySourceUnreachable: 'The storage server cannot be reached from the AI server',
  errorCopyRefused: 'The storage server refused the transfer',
  errorCopyPlaintextRefused: 'The AI server does not transfer unencrypted over this network',
  errorCopyTlsVerifyFailed: 'The storage server TLS certificate could not be verified',
  errorCopySecretMissing: 'The AI server lacks the secret for the download',
  errorInstallTargetExists: 'The package is already installed on the AI server',
  errorInstallNoSpace: 'The AI server does not have enough free space',
  errorInstallSpaceUnknown: 'The free space on the AI server could not be determined',
  errorInstallRecordFailed: 'The installation could not be recorded on the AI server',
  errorArchiveListingMismatch: 'The archive holds different files than listed',
  errorArchiveCorrupt: 'The archive is corrupt',
  errorArchiveDuplicate: 'The archive contains a path twice',
  errorArchiveFormat: 'The archive format is not supported',
  errorArchiveSpecialFile: 'The archive contains a special file',
  errorArchiveSymlink: 'The archive contains a symbolic link',
  errorArchiveTooLarge: 'The unpacked archive would be too large',
  errorArchiveTooManyEntries: 'The archive contains too many entries',
  errorArchiveUnsafePath: 'The archive contains an unsafe path',
  errorArchiveZip: 'The ZIP archive could not be read',
  errorCopyBadResponse: 'The storage server gave an unexpected answer',
  errorCopyFileUnknown: 'The storage server does not know the requested file',
  errorCopyGrantUnknown: 'The storage server does not know the grant',
  errorCopyInvalidJob: 'The copy job is invalid',
  errorCopyIoFailed: 'A read or write error occurred while copying',
  errorCopyRangeInvalid: 'The requested file range is invalid',
  errorCopySourceRefused: 'The storage server does not accept requests from this AI server',
  errorCopyUnauthorized: 'The storage server rejected the copy job secret',
  errorCopyHelperUnavailable: 'The WSL install helper of this distro is not available',
  errorCopyPlatformMismatch: 'The package is built for another platform',
  errorCopyScriptsNotAllowed:
    'Install scripts are not allowed on this target (agent setting "install_allow_scripts")',
  errorCopyScriptsUnsupported:
    "This AI server's agent is too old for packages with an install script",
  errorInstallEntrypointMissing:
    'An entry point is not an executable file of the installed package',
  errorInstallPackageChanged:
    'The installed package holds entries it did not install; they were kept',
  errorInstallPlatformMismatch: 'The package is built for another platform',
  errorInstallScriptFailed: 'The install script failed',
  errorInstallScriptInterrupted: 'The install script was interrupted by an agent restart',
  errorInstallScriptRootRefused: 'Install scripts never run while the agent runs as root',
  errorInstallScriptTimeout: 'The install script timed out',
  errorInstallScriptsNotAllowed: 'Install scripts are not allowed on this AI server',
  errorInstallSnapshotTooLarge: 'The installed package has too many entries',
  errorInstallWslHelperUnavailable: 'The WSL install helper is not available',
  errorInstallWslTargetUnknown: 'The WSL install target is not configured on this AI server',
  errorHelperBadArgs: 'The WSL install helper arguments are not valid',
  errorHelperBadPath: 'A path for the WSL install helper is not valid',
  errorHelperCancelled: 'The WSL install helper command was cancelled',
  errorHelperProtocol: 'The WSL install helper input is malformed',
  errorHelperRootMissing: 'The WSL install root is not a directory',
  errorHelperRootRefused: 'The WSL install helper never runs as root',
  errorArchiveDescriptorInvalid: "The archive's op-package.json is not valid",
  storageCopyAction: 'Copy to AI server',
  errorCopyAlreadyPresent: 'The package is already present on the AI server',
  errorCopyCollision: 'The AI server holds a different package under the same name and version',
  errorInstallPackageInUse: 'The package is used by a runtime instance and was kept',
  errorInstallLedgerUnavailable:
    "The AI server's install ledger is not readable; nothing was deleted",
  errorStorageInstalledPackagesUnsupported:
    "This AI server's agent does not report installed packages",
  errorStorageInstalledPackageNotFound: 'The installed package no longer exists',
  errorStoragePackageNotFound: 'The package no longer exists',
  errorStorageUploadFailed: 'The upload could not be processed',
  errorStorageCatalogFailed: 'The package catalog could not be loaded',
  errorStorageHFFailed: 'The Hugging Face request could not be processed',
  errorStorageInstalledFailed: 'The installed packages could not be loaded',
  errorStorageJobFailed: 'The jobs could not be loaded',
  errorStorageInvalidLimit: 'The limit must be a non-negative integer',
  errorStorageDeleteFailed: 'The storage server could not delete the package',
  errorStoragePackagePathExists:
    "Something already exists at the package's path on the storage server",
  serverActionCopyJobs: 'Copies and installations',
  installedPackagesTitle: 'Installed packages',
  installedPackagesNone: 'No installed packages.',
  installedPackagesUnsupported:
    "This AI server's agent is too old and does not report installed packages. Please update the agent.",
  installedPackagesOptInBanner:
    'Installed binaries only run once the agent setting "runtime_allow_installed_binaries" is enabled.',
  installedPackagesColKind: 'Kind',
  installedPackagesColCategory: 'Category',
  installedPackagesColName: 'Name',
  installedPackagesColVersion: 'Version',
  installedPackagesColSize: 'Size',
  installedPackagesColInstalled: 'Installed at',
  installedPackagesColPath: 'Path',
  installedPackagesColTarget: 'Target',
  installedPackagesTargetNative: 'Native',
  installedPackagesStateChanged: 'State changed',
  installedPackagesStateDiffers: 'The state on disk differs from the install.',
  installedPackagesVerificationOk: (since: string) => `Verification ok since ${since}`,
  installedPackagesVerificationFailed: (cls: string, since: string) =>
    `Verification failed (${cls}) since ${since}`,
  installedPackagesVerifyClassFileMissing: 'file missing',
  installedPackagesVerifyClassFileChanged: 'file changed',
  installedPackagesVerifyClassUnexpectedFile: 'unexpected file',
  installedPackagesVerifyClassLinkChanged: 'link changed',
  installedPackagesVerifyClassVerificationError: 'verification error',
  installedPackagesWitnessHint: 'Display only: it never permits or blocks a start.',
  installedPackagesColStatus: 'Status',
  installedPackagesKindBinary: 'Binary',
  installedPackagesKindModel: 'Model',
  installedPackagesCopyPath: 'Copy path',
  installedPackagesCopied: 'Path copied',
  installedPackagesCopyFailed: 'The path could not be copied',
  installedPackagesDelete: 'Delete',
  installedPackagesDeleteConfirmTitle: 'Delete installation?',
  installedPackagesDeleteConfirmBody: (name: string) =>
    `${name} will be removed from the AI server. Only files the agent installed itself are deleted; foreign files are kept.`,
  installedPackagesDeleteCancel: 'Cancel',
  installedPackagesDeleting: 'Deleting',
  installedPackagesDeleted: 'Deleted, leaving the list',
  installedPackagesDeleteFailed: 'Delete failed',
  installedPackagesRefresh: 'Refresh',
  installedPackagesDisk: (free: string, total: string) => `Storage: ${free} free of ${total}`,
  copyDialogTitle: 'Copy to AI server',
  copyDialogIntro:
    'Choose the targets (an AI server natively or one of its WSL distros) the package is to be copied to.',
  copyDialogLoading: 'Loading targets …',
  copyDialogNoTargets: 'You manage no AI server the package can be copied to.',
  copyDialogFits: 'Fits',
  copyDialogDoesNotFit: 'Does not fit',
  copyDialogFree: 'Free',
  copyDialogRequired: 'Required',
  copyDialogStart: 'Copy',
  copyDialogCancel: 'Cancel',
  copyDialogClose: 'Close',
  copyDialogResults: 'Result per target',
  copyDialogPlatformWarning:
    'Platform not checked: the package or the AI server names no matching platform',
  copyDialogDistroStopped: 'Distro stopped — the copy starts it',
  copyDialogQueued: 'Copy job created',
  copyDialogProgressHint: 'The progress is shown by “Copy jobs” in the AI server list.',
  errorMirrorNotFound: 'The mirror object was not found',
  errorMirrorNameTaken: 'A mirror object with this name already exists',
  errorMirrorNameInvalid:
    'The name is invalid or reserved (lower-case letters, digits and hyphens, at most 32 characters; v1, r and files are reserved)',
  errorMirrorTypeUnknown: 'No server agent reports this source type',
  errorMirrorConfigInvalid: 'The mirror configuration is invalid',
  errorMirrorProfileConflict: 'A profile holds at most one source per variant group',
  errorMirrorCacheListUnsupported:
    "This server's agent cannot list its cache or delete single entries; update the agent.",
  errorMirrorCacheListLimit: 'Too many listings are pending. Try again shortly.',
  errorMirrorCacheListExpired: 'The listing has expired. Show again.',
  errorMirrorProfilePrimary: 'Exactly one source of the profile must be the primary source',
  errorMirrorProfileTargetInvalid: 'The profile target is invalid',
  errorMirrorSourceInUse: 'The source is still used by a profile or a storage server',
  errorMirrorProfileInUse: 'The profile is still assigned to a server',
  errorMirrorPrefillRunning: 'A prefill run of this profile is already active',
  errorMirrorNoResolver: "No storage server can resolve this profile's prefill",
  errorMirrorSecretKeyRequired:
    'An encryption key is required to keep mirror read keys on a disk-backed store',
  errorMirrorNotAiServer: 'The server does not have the AI role',
  errorMirrorNotStorageServer: 'The server does not have the storage role',
  errorMirrorRequestFailed: 'The mirror request failed',
  errorMirrorPrefillTooLarge:
    'The prefill run stored too many files (at most 20,000 paths and 512 KiB of artifacts)',
  errorMirrorPrefillStalled: 'The prefill run made no progress for six hours',
  errorMirrorPrefillSuperseded: 'A newer prefill run superseded this one',
  errorMirrorPrefillFailed: 'The prefill run failed',
  errorMirrorResolverLost: 'The resolving storage server went away',
  errorMirrorDeleteStalled: 'The cache delete made no progress for six hours',
  errorMirrorSourceUnknown: 'The server does not serve this source',
  errorMirrorUpstreamFailed: 'The upstream was unreachable or answered with an error',
  errorMirrorNoNetworkPath: 'No network path to a storage server serving this source',
  errorMirrorBadRequest: 'The request to the mirror is invalid',
  errorMirrorMethodNotAllowed: 'The mirror allows GET and HEAD only',
  errorMirrorHostNotAllowed: 'A redirect or file host is not allowed',
  errorMirrorIntegrityFailed: 'A file failed its hash check',
  errorMirrorIntegrityUnknown: 'No hash is published for the file',
  errorMirrorIoFailed: 'Reading or writing the mirror store failed',
  errorMirrorPrefillNoWheel: 'The package has no matching wheel (source distribution only)',
  errorMirrorPrefillResolveFailed: 'The dependencies could not be resolved',
  errorMirrorPrefillToolMissing: 'The prefill tool (uv) is not set up on the storage server',
  errorMirrorPrefillTypeUnsupported: 'The storage server cannot prefill this entry type',
  errorMirrorSourceForbidden: 'The key does not open this source',
  errorMirrorSpaceExhausted: 'The mirror store is full (retention: keep)',
  errorMirrorUnauthorized: 'Missing or invalid mirror read key',
  mirrorNav: 'Mirror',
  mirrorIntro:
    'Package sources the storage servers cache for the AI servers, and the profiles assigned to the AI servers.',
  mirrorLoading: 'Loading …',
  mirrorSave: 'Save',
  mirrorEdit: 'Edit',
  mirrorDelete: 'Delete',
  mirrorYes: 'Yes',
  mirrorNo: 'No',
  mirrorOn: 'On',
  mirrorOff: 'Off',
  mirrorNoLimit: 'no limit',
  mirrorNoTypes: 'No storage agent reports a source type yet (feature mirror_serve).',
  mirrorColName: 'Name',
  mirrorColType: 'Type',
  mirrorColUpstream: 'Upstream',
  mirrorColServedBy: 'Served by',
  mirrorColSync: 'Sync (phase 5, inactive)',
  mirrorColSources: 'Sources',
  mirrorColTarget: 'Target',
  mirrorColPrefill: 'Prefill list',
  mirrorColAssigned: 'Assigned to',
  mirrorColState: 'State',
  mirrorColDetail: 'Detail',
  mirrorColPriority: 'Priority',
  mirrorColCredentialEnv: 'Credential environment variable',
  mirrorColEntries: 'Entries',
  mirrorColBytes: 'Used',
  mirrorColPrefillBytes: 'Of which prefill',
  mirrorFieldNone: '(none)',
  mirrorFieldHostListHelp: 'Host names, separated by commas',
  mirrorFieldUrlHelp: 'Absolute https URL',
  mirrorFieldPatternHelp: (a: string) => `Pattern: ${a}`,
  mirrorNameHelp: 'Lower-case letters, digits and hyphens, at most 32 characters',
  mirrorSourcesTitle: 'Sources',
  mirrorSourcesIntro: 'Upstream package sources and the storage servers serving them.',
  mirrorSourcesEmpty: 'No sources yet.',
  mirrorSourceAdd: 'Add source',
  mirrorSourceAddFromPreset: 'Add from preset',
  mirrorSourceAddTitle: 'Add source',
  mirrorSourceEditTitle: 'Edit source',
  mirrorSourceRedirectHosts: 'Allowed redirect hosts',
  mirrorSourceVariantGroup: 'Variant group',
  mirrorSourceVariantGroupHelp:
    'A profile holds at most one source per group (for example pytorch)',
  mirrorSourceDeleteTitle: 'Delete source',
  mirrorSourceDeleteBody: (a: string) => `Delete source “${a}”?`,
  mirrorProfilesTitle: 'Profiles',
  mirrorProfilesIntro:
    'Ordered sources, target platform and prefill list assigned to an AI server.',
  mirrorProfilesEmpty: 'No profiles yet.',
  mirrorProfileAdd: 'Add profile',
  mirrorProfileAddTitle: 'Add profile',
  mirrorProfileEditTitle: 'Edit profile',
  mirrorProfileAddSource: 'Add source',
  mirrorProfileDeleteTitle: 'Delete profile',
  mirrorProfileDeleteBody: (a: string) => `Delete profile “${a}”?`,
  mirrorPrimary: 'Primary source',
  mirrorPrimaryFor: (a: string) => `Use ${a} as the primary source`,
  mirrorMoveUp: (a: string) => `Move ${a} up`,
  mirrorMoveDown: (a: string) => `Move ${a} down`,
  mirrorRemove: (a: string) => `Remove ${a}`,
  mirrorPrefillSpec: 'Spec',
  mirrorPrefillRepo: 'Repository',
  mirrorPrefillRepoType: 'Repository type',
  mirrorPrefillRevision: 'Revision',
  mirrorPrefillInclude: 'Include (patterns, comma-separated)',
  mirrorPrefillExclude: 'Exclude (patterns, comma-separated)',
  mirrorPrefillUrl: 'URL',
  mirrorPrefillSha256: 'SHA-256 (optional)',
  mirrorPrefillIncludeHint: '1 to 32 patterns, separated by commas',
  mirrorPrefillSha256Invalid: 'Expected exactly 64 hex digits',
  mirrorPrefillAptPackage: 'Package',
  mirrorPrefillAptPackageHelp:
    'Package name, optionally with =version (e.g. curl or libc6=2.39-0ubuntu8)',
  mirrorPrefillAptPackageInvalid:
    'Not a valid package name (lower-case letters, digits, + . -; optional =version)',
  mirrorPrefillOciImage: 'Image',
  mirrorPrefillOciImageHelp: 'Image reference [registry/]name[:tag|@sha256:digest]',
  mirrorPrefillOciImageInvalid: 'Not a valid image reference',
  mirrorPrefillOciPlatform: (a: string) => `Platform: ${a}`,
  mirrorProfilePortOffset: (a: number) => `port +${a} (relative to the OCI base port)`,
  mirrorPrefillUrlHttps: 'The URL must start with https://',
  mirrorRepoTypeModel: 'Model',
  mirrorRepoTypeDataset: 'Dataset',
  mirrorUnverifiedTypeNote:
    'This source type may store files that have no published hash. The mirror cannot check those against one; a SHA-256 in a prefill entry pins a file.',
  mirrorPrefillAddEntry: 'Add entry',
  mirrorPrefillRemoveEntry: (a: number) => `Remove entry ${a}`,
  mirrorPrefillPanelTitle: (a: string) => `Prefill: ${a}`,
  mirrorPrefillRun: 'Run prefill',
  mirrorPrefillNoEntries: "The profile's prefill list is empty.",
  mirrorPrefillNoRuns: 'No prefill run yet.',
  mirrorPrefillTriggerManual: 'started manually',
  mirrorPrefillTriggerListChanged: 'after a list change',
  mirrorPrefillTriggerTargetChanged: 'after a target change',
  mirrorPrefillTriggerSourcesChanged: 'after a source change',
  mirrorPrefillResolver: (a: string) => `resolved by ${a}`,
  mirrorServerHidden: 'Server not visible',
  mirrorPrefillFailedEntries: (a: number) => (a === 1 ? '1 entry failed' : `${a} entries failed`),
  mirrorPrefillEntries: 'Prefill entries',
  mirrorPrefillEntry: 'Entry',
  mirrorPrefillFills: 'Fills on other servers',
  mirrorPrefillFillServer: 'Server',
  mirrorPrefillFillSource: 'Source',
  mirrorPrefillFillProgress: 'Progress',
  mirrorPrefillFillCounts: (a: number, b: number, c: number) => `${a} of ${b} files, ${c} failed`,
  mirrorStateOk: 'OK',
  mirrorStateDegraded: 'Degraded',
  mirrorStateDown: 'Down',
  mirrorStateCurrent: 'Current',
  mirrorStateOutdated: 'Outdated',
  mirrorStateAbsent: 'Not set up',
  mirrorStateUnknown: 'Unknown',
  mirrorListLoadFailed: (reason: string) => `The list could not be loaded: ${reason}`,
  mirrorStateUserOwned: 'User config present',
  mirrorStateHelperOutdated: 'Install helper outdated',
  mirrorStatePending: 'Pending',
  mirrorStateWritten: 'Written',
  mirrorStateUnchanged: 'Unchanged',
  mirrorStateRemoved: 'Removed',
  mirrorStateQueued: 'Queued',
  mirrorStateResolving: 'Resolving',
  mirrorStateFilling: 'Filling',
  mirrorStateRunning: 'Running',
  mirrorStateDone: 'Done',
  mirrorStateFailed: 'Failed',
  mirrorServerAction: 'Mirror',
  mirrorStorageTitle: (a: string) => `Mirror on ${a}`,
  mirrorStorageEdit: 'Edit settings',
  mirrorStorageNotDeclared:
    "This server's agent does not declare mirror_serve (set mirror_dir in the agent config).",
  mirrorStorageNotListening:
    "This server's storage listener is not listening; AI servers cannot reach the mirror.",
  mirrorStorageInternet: 'Internet',
  mirrorStoragePortalOn: '(on in the portal)',
  mirrorStorageLocalSwitchOff: 'Local switch off',
  mirrorStorageRetention: 'Retention',
  mirrorRetentionKeep: 'Keep (no new fetches when full)',
  mirrorRetentionLru: 'LRU (evict the least recently used first)',
  mirrorStorageLimitGiB: 'Limit in GiB (0 = none)',
  mirrorStorageLocalLimit: (a: string) => `local limit ${a}`,
  mirrorStorageUsedOf: (used: string, cap: string) => `Used: ${used} of ${cap}`,
  mirrorStorageUsed: (used: string) => `Used: ${used} (no limit)`,
  mirrorStorageFull:
    'The mirror store is full (retention "keep"): new files fail with mirror.space_exhausted. Delete cache entries or raise the limit.',
  mirrorStorageServedSources: 'Served sources',
  mirrorStorageAddSource: 'Serve source',
  mirrorStorageNoSources: 'This server serves no source.',
  mirrorStorageNotServed: 'no longer served',
  mirrorCacheDelete: (a: string) => `Delete the cache of ${a}`,
  mirrorCacheDeleteBody:
    'The stored entries are deleted on this server; they are fetched again on demand while internet is on.',
  mirrorCacheDeletePrefix: 'Prefix (optional)',
  mirrorCacheDeletePrefixHelp:
    'Empty: the whole source. Keys start with files/<project>/ or simple/<project>/, e.g. files/vllm/',
  mirrorCacheDeleteStatus: (a: string, b: string, c: string) => {
    const below = b ? ` below ${b}` : '';
    return `Delete in ${a}${below}: ${c}`;
  },
  mirrorCacheDeleteEntryStatus: (key: string, source: string, state: string) =>
    `Delete of ${key} in ${source}: ${state}`,
  mirrorCacheTitle: 'Browse the cache',
  mirrorCachePrefix: 'Prefix filter',
  mirrorCacheShow: 'Show',
  mirrorCacheSource: 'Source',
  mirrorCacheColPath: 'Path',
  mirrorCacheColSize: 'Size',
  mirrorCacheColOrigin: 'Origin',
  mirrorCacheColFetched: 'First fetch',
  mirrorCacheColAccess: 'Last access',
  mirrorCacheUnverified: 'unverified',
  mirrorCacheNext: 'Next page',
  mirrorCacheBack: 'Back',
  mirrorCacheMatched: (a: number) => `${a} matches`,
  mirrorCacheEmpty: 'No entries.',
  mirrorCacheDeleteRow: (a: string) => `Delete entry ${a}`,
  mirrorCacheDeleteFilter: 'Delete all matches of the filter',
  mirrorCacheDeleteConfirm: (a: string) =>
    a
      ? `Every entry whose key starts with "${a}" is deleted.`
      : 'Every entry of this source is deleted.',
  mirrorCacheDeleteConfirmRow: (a: string) => `The entry "${a}" is deleted.`,
  mirrorCacheTimeout: 'The agent did not answer in time. Try again in a few minutes.',
  mirrorOriginOnDemand: 'On demand',
  mirrorOriginPrefill: 'Prefill',
  mirrorOriginSync: 'Sync',
  mirrorServerTitle: (a: string) => `Mirror for ${a}`,
  mirrorServerNotDeclared:
    "This server's agent does not declare mirror_client (turn on mirror_client in the agent config).",
  mirrorServerProfile: 'Profile',
  mirrorServerNoProfile: 'No profile',
  mirrorServerContainerAccess: 'Container access',
  mirrorServerContainerHelp:
    'With container access the forwarder also listens on the Docker bridge; every container on that bridge reaches it.',
  mirrorServerSaved: 'Mirror assignment saved',
  mirrorServerKeyHeld: 'Read key held by the agent',
  mirrorServerKeyIssued: (a: string) => `issued ${a}`,
  mirrorServerRotateKey: 'Rotate key',
  mirrorServerRotateKeyBody:
    'The server gets a new read key; the old one stops working once the storage servers receive their documents.',
  mirrorServerKeyRotated: 'Read key rotated',
  mirrorServerForwarder: (a: number) => `Forwarder on port ${a}:`,
  mirrorServerListening: 'listening',
  mirrorServerNotListening: 'not listening',
  mirrorServerSources: 'Forwarder sources',
  mirrorServerActiveServer: 'Active storage server',
  mirrorServerConfig: 'Client config',
  mirrorServerFiles: 'Files',
  mirrorServerSetup: 'System setup',
  mirrorServerSetupOptions: 'Recorded setup',
  mirrorServerSetupOutdated: 'Not set up as the profile requires: run the setup command again',
  mirrorServerSetupRecorded: (a: number, b: string) => {
    const rest = b ? `, ${b}` : '';
    return `port ${a}${rest}`;
  },
  mirrorServerSetupSystemTools: 'system tools',
  mirrorServerSetupContainers: 'containers',
  mirrorServerSetupCommands: 'Setup command',
  mirrorServerSetupCommandsHelp:
    'Run once per target as root; again when the setup is marked outdated.',
  mirrorServerNoSetupCommands:
    "No setup command: the agent's setup program supports nothing the profile needs (pypi, Hugging Face, apt or a usable OCI port), or the agent reports no setup program.",
  mirrorCopyCommand: (a: string) => `Copy the command for ${a}`,
  mirrorSetupExclusive: 'Mirror only (exclusive apt sources)',
  mirrorSetupExclusiveHelp:
    'Disables original apt entries whose URIs the mirror fully covers (restorable with --remove). Other entries stay enabled, with a warning.',
  mirrorSetupIgnoreValidUntil: 'Ignore Valid-Until',
  mirrorSetupIgnoreValidUntilWarning:
    "Signed package lists keep being accepted after their validity period while the mirror is offline. This weakens apt's protection against stale lists.",
  mirrorSetupDockerRestart:
    'If mirror-setup reports that daemon.json changed, restart Docker; this stops running containers.',
  mirrorServerPort: 'Port',
  errorMirrorPortUnavailable: 'Port unavailable',
  mirrorOciRoutesTitle: 'Pulling OCI images through the mirror',
  mirrorOciRouteRewrite: (a: string, b: number) => `Pull ${a}/<image> as 127.0.0.1:${b}/<image>`,
  mirrorOciRouteDockerHub: (a: number) =>
    `Docker Hub: pull images through 127.0.0.1:${a} or set the mirror in the Docker daemon`,
  mirrorOciRouteNoPort: 'No port available (the source is not served)',
  mirrorServerContainerEnv: 'Environment for containers',
  mirrorCopyContainerEnv: 'Copy the environment',
};

export const messages: Record<Locale, PortalMessages> = { de, en };
