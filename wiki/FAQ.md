---
nav_order: 1
faq: true
---

# FAQ – häufige Fragen

Kurze Antworten auf die häufigsten Fragen zu dansal. Hinter jedem Verweis steckt die ausführliche Anleitung.

## Besucher

### Was ist Bal Folk und Fest-noz?

Bal Folk und Fest-noz sind Abende mit traditionellen Tänzen aus Frankreich und Westeuropa – meist in Kreisen, Ketten oder Paaren, häufig mit Live-Musik. Allgemeine Informationen zu den Tänzen und der Szene findest du auf der [Wikipedia-Seite zu Bal Folk](https://de.wikipedia.org/wiki/Bal_folk) und auf [www.balfolk.social](https://www.balfolk.social). dansal ist ein offener Kalender für solche Veranstaltungen und verzeichnet zusätzlich Workshops, Sessions und Konzerte.

### Kostet die Nutzung etwas?

Nein. Suchen, die Merkliste, Kalender-Abos und das Eintragen von Veranstaltungen sind kostenlos – und beides geht größtenteils sogar ohne Konto. Ob eine einzelne Veranstaltung Eintritt kostet, steht auf ihrer Veranstaltungsseite (siehe [Besucher](Besucher)).

### Brauche ich ein Benutzerkonto?

Zum Finden und Ansehen von Veranstaltungen nicht. Ein kostenloses Konto brauchst du erst, wenn du selbst Veranstaltungen, Orte oder Musikerprofile pflegen willst (siehe [Benutzer](Benutzer)). Auch ohne Konto kannst du eine fehlende Veranstaltung oder einen Kalender-Feed vorschlagen (siehe [Besucher-Empfehlen](Besucher-Empfehlen)).

### Wie abonniere ich den Kalender?

Auf der Veranstaltungsseite öffnet das 📅-Symbol ein Menü: „Zum Kalender hinzufügen“ lädt die Veranstaltung als `.ics`-Datei, „Kalender abonnieren“ richtet ein Abo ein, das sich automatisch aktualisiert. Auch für die Startseite und die Seiten von Organisationen, Orten und Musikern gibt es solche Feeds; sie lassen sich mit `?days=N` oder `?count=N` eingrenzen (siehe [Besucher](Besucher)).

### Wie finde ich alle Veranstaltungen zu einem bestimmten Tanzstil?

Über die Seite **Tanzstile** (`/dances`). Dort siehst du alle Tanzstile mit veröffentlichten Veranstaltungen – von Bal Folk über Fest-noz bis Tango. Ein Klick auf einen Stil zeigt dir alle kommenden Veranstaltungen, die Städte, in denen er getanzt wird, und bei Bedarf auch vergangene Termine. Auch auf jeder Veranstaltungsseite sind die Tanzstile verlinkt.

### Warum fehlt eine Veranstaltung?

Am wahrscheinlichsten ist sie noch nicht eingetragen oder ein eingereichter Vorschlag wurde noch nicht geprüft – erst freigegebene Veranstaltungen sind öffentlich sichtbar. Wurde sie abgesagt, erscheint sie weiterhin, aber mit „Abgesagt“-Hinweis. Du kannst fehlende Veranstaltungen selbst vorschlagen (siehe [Besucher-Empfehlen](Besucher-Empfehlen)).

### Welche Daten werden gespeichert?

Ohne dein Zutun keine persönlichen Daten: Cookies dienen nur Funktionen wie der Sprachwahl oder der Pinnwand-Sitzung, die Merkliste liegt im Browser, und IP-Adressen erscheinen in Logs nur als gekürzter Hash. Details stehen unter [Besucher-Datenschutz](Besucher-Datenschutz) und in der Datenschutzerklärung der Instanz.

## Veranstalter

### Wie trage ich meine Veranstaltungen ein?

Am bequemsten mit kostenlosem Benutzerkonto in deiner Organisation – von Hand im Veranstaltungsformular oder als Serie für wiederkehrende Termine (siehe [Benutzer-Veranstaltungen](Benutzer-Veranstaltungen)). Für laufenden Nachschub kannst du einen iCal- oder JSON-Feed deiner Kalenderquelle anbinden (siehe [Benutzer-Organisationen](Benutzer-Organisationen)); wer WordPress nutzt, pflegt Veranstaltungen direkt aus dem gewohnten WordPress-Admin (siehe [Benutzer-WordPress](Benutzer-WordPress)). Einmalige Vorschläge gehen auch ganz ohne Konto (siehe [Besucher-Empfehlen](Besucher-Empfehlen)).

### Wie binde ich die Veranstaltungsliste in meine eigene Webseite ein?

Die Veranstaltungsdaten sind über offene Feeds abrufbar: Auf den Seiten von Veranstaltungen, Organisationen und Orten bietet das 📅-Menü iCal-Abonnement, Download sowie RSS und JSON. Für WordPress-Webseiten gibt es das Plugin **wp-dansal**, das Veranstaltungen und Orte aus dem WordPress-Admin heraus direkt in dansal pflegt (siehe [Benutzer-WordPress](Benutzer-WordPress)).

### Wer darf meine Veranstaltungen bearbeiten?

Die Mitglieder deiner Organisation, die ein Administrator hinzugefügt hat – sie können Veranstaltungen für diese Organisation anlegen und verwalten. Darüber hinaus können Administratoren der Instanz alles bearbeiten; Organisationen selbst legt ebenfalls der Administrator an bzw. genehmigt Anträge aus der Registrierung (siehe [Benutzer-Organisationen](Benutzer-Organisationen)).

### Was passiert bei einer Absage?

Du sagst eine Veranstaltung über das 🚫-Symbol „Veranstaltung absagen“ ab (oder setzt im Bearbeiten-Formular die Checkbox „Abgesagt“). Sie bleibt erhalten und wird auf der Veranstaltungsseite und auf der Karte mit einem „Abgesagt“-Hinweis angezeigt, damit Besucher nicht vergebens hinfahren (siehe [Benutzer-Veranstaltungen](Benutzer-Veranstaltungen)).

## Webseiten einbinden

### Wie binde ich dansal-Inhalte per iFrame in meine Webseite ein?

dansal stellt fertige Widgets unter `/embed/…` bereit, die du per `<iframe>` in jede Webseite einbinden kannst – ohne Benutzerkonto, ohne API-Schlüssel:

| Widget | URL | Beschreibung |
|--------|-----|--------------|
| Veranstaltungsliste | `/embed/events` | Filterbare Liste kommender Veranstaltungen (nach Organisation, Ort, Tags, Land, Umkreis) |
| Einzelne Veranstaltung | `/embed/event/{id}` | Karte einer einzelnen Veranstaltung |
| Stundenplan | `/embed/timetable/{id}` | Vollständiger Zeitplan (mehrere Räume/Tage) |
| Organisation | `/embed/org/{slug}` | Profilkarte mit kommenden Veranstaltungen |
| Ticker | `/embed/next` | Kompakter Ticker der nächsten Veranstaltungen |
| Orte-Karte | `/embed/locations` | Karte aller Veranstaltungsorte |
| Kalender | `/embed/calendar` | Karte + filterbare Liste mit Datumsbereich |
| Monatskalender | `/embed/month` | Monatsraster (Montag zuerst) |
| Sammlung | `/embed/collection/{slug}` | Events einer Sammlung |

Beispiel:
```html
<iframe src="https://deine-instanz.de/embed/events?org=meine-org" width="100%" height="600"></iframe>
```

Alle Widgets unterstützen den Parameter `?lang=xx` für die Anzeigesprache. Die vollständige Liste der Parameter findest du maschinenlesbar unter `/embed/manifest.json`.

### Wie aboniere ich Veranstaltungsdaten als Feed?

dansal bietet offene Feeds in mehreren Formaten:
- **iCal** (`.ics`) – für Kalender-Apps wie Apple Kalender, Google Kalender, Thunderbird
- **RSS** – für Feed-Reader
- **JSON** – für eigene Anwendungen

Die Feeds sind auf allen Seiten verfügbar (Startseite, Organisationen, Orte, Musiker, Anleiter) über das 📅-Menü. Du kannst sie mit `?days=N` (nur nächste N Tage) oder `?count=N` (nur nächste N Veranstaltungen) eingrenzen.

### Gibt es ein WordPress-Plugin?

Ja, das Plugin **wp-dansal** ermöglicht es, Veranstaltungen und Orte direkt aus dem WordPress-Admin heraus in dansal zu pflegen. Es bietet auch Shortcodes (`[dansal_events]`, `[dansal_locations]`) und Vorlagen für die Darstellung. Details unter [Benutzer-WordPress](Benutzer-WordPress).

### Was sind Sammlungen und wie binde ich sie ein?

Sammlungen sind feste Auswahl von Veranstaltungen (z. B. „Balfolk im Rheinland"). Administratoren können Sammlungen anlegen; jede Sammlung bekommt eine eigene Seite mit **Einbettungscode** für andere Webseiten und einer **Bildschirmanzeige** (für Monitore/Displays). Details unter [Benutzer-Pflege](Benutzer-Pflege).
