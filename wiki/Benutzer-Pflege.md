---
nav_order: 12
---

# Daten pflegen

Für Nutzer gibt es verschiedene Möglichkeiten, Veranstaltungen zu pflegen.

Neben der großen Liste, die über den Menü-Link oben erreicht werden kann, können die Veranstaltungen auch direkt bei den Veranstaltungsorten oder Organisationen verwaltet werden. Bei den Orten und Organisationen gibt es zwei Ansichten: Eine Sicht, die auch den Besuchern dargestellt wird und eine Verwaltungssicht, in der die Veranstaltungen auch über Mehrfachauswahl verarbeitet werden können.

Auf den Dashboards von Organisationen, Orten, Musikern und Anleitern gibt es ein 📅-Symbol, das die Verwaltungsansicht bereits auf diesen Eintrag vorfiltert.

## Löschen von Veranstaltungen

Das Löschen von Veranstaltungen ist zeitlich begrenzt möglich: für normale Nutzer **einen Monat nach Erstellung**, spätestens aber **einen Monat vor Beginn** (mindestens die ersten **7 Tage** nach Erstellung). Administratoren können jederzeit löschen. Ist eine Veranstaltung schon eine Zeit sichtbar, ist es besser, sie abzusagen – die Absage wird auf der Seite transparent dargestellt.

## Übersicht mit Mehrfachselektion

In dieser Tabelle werden die Veranstaltungen dargestellt.

Pro Zeile:
- **Datum**: Vorsortiert nach Datum der Veranstaltung
- **Titel**: Mit Link zur normalen Ansicht der Veranstaltung
- **Ort**: zugewiesener Ort, wo die Veranstaltung stattfindet
- **Organisation**: zugewiesener Verein
- **Status**: Veröffentlicht oder noch nicht sichtbar
- **Kurzlinks**: Direkt Editieren, Buchungen (falls aktiviert), Direkt absagen, Direkt löschen

Links neben der Tabelle sind verschiedene Aktionen für eine Mehrfachauswahl:
- **Zusammenführen**: Speziell über Import können Duplikate entstehen, die hier zu einer Veranstaltung wieder zusammengeführt werden.
- **Vorlage anwenden**: Eine Vorlage auf die ausgewählten Veranstaltungen anwenden.
- **Ort Zuweisen**: Die ausgewählten Veranstaltungen können einem Ort zugewiesen werden.
- **Organisation zuweisen**: Die ausgewählten Veranstaltungen können einer Organisation zugewiesen werden.
- **Terminserie**: Zuweisen zu einer Terminserie
- **Weitere…**: Verschiedene Eigenschaften (Tags, Tanzstile, Essen, Getränke, Barrierefreiheit, Eintritt) können den ausgewählten Veranstaltungen zugewiesen werden.
- **Absagen**: Die ausgewählten Veranstaltungen werden abgesagt.
- **Quelle erneut prüfen**: Die Herkunftsquelle der ausgewählten Veranstaltungen neu abrufen.
- **Keine Live-Musik**: Ja oder Nein setzen. Gibt es Konflikte mit eingetragenen Musikern, fragt ein Dialog, ob diese Veranstaltungen übersprungen oder überschrieben werden sollen (Details: [Multi-Select](Benutzer-Multi-Select)).

Das Löschen von Veranstaltungen ist in dieser Verwaltungsansicht nicht enthalten. Administratoren finden es auf der Veranstaltungsliste und auf den Dashboards.


## Filter und CSV-Export

Oberhalb der Tabelle kannst du die Liste eingrenzen: nach **Organisation**, **Ort**, **Stadt**, **Datum** (von / bis), **Musikern** und **Anleitern** (jeweils mehrere möglich), sowie nach **nicht veröffentlicht** und **mit Quelle**. Die Filter wirken auf dem Server, die Liste bleibt also vollständig, auch bei vielen Veranstaltungen.

Mit **CSV exportieren** lädst du genau die gefilterten Veranstaltungen als Tabelle herunter. Die Datei nutzt das Trennzeichen `|` und ein UTF-8-Kodierungszeichen. In LibreOffice Calc wählst du dafür im Importdialog das Trennzeichen „Andere“ und tippst `|` ein.

## Zu prüfen

Alles, was auf eine Entscheidung wartet, steht gesammelt unter **„Zu prüfen“** (Menü oben, mit Zähler):

1. Menü öffnen und **„Zu prüfen“** anklicken.
2. Oben eine Liste wählen, z. B. **„Vorschläge“**, **„Mögliche Duplikate“** oder **„Ohne Ort“**. Die Zahl zeigt, wie viele Einträge warten.
3. Beim Eintrag den passenden Knopf drücken:
   - **„Veröffentlichen“**: Der Termin wird öffentlich.
   - **„Ablehnen“**: Optional einen Grund eintragen, dann **„Ablehnen“** drücken. Der Grund geht per E-Mail an die Person, die den Termin empfohlen hat.
   - **„Vergleichen“** oder **„Kein Duplikat“** bei möglichen Duplikaten.
   - **„Ort zuordnen“** öffnet das Bearbeitungsformular beim Abschnitt „Ort“.
4. Mehrere Vorschläge auf einmal: Häkchen setzen, dann **„Auswahl veröffentlichen“**.

Ist eine Liste leer, steht dort **„Alles geprüft“**. Importe, Fediverse-Fotos und Feed-Vorschläge sehen nur Administratoren.

## Terminempfehlungen

Besucher können Veranstaltungen empfehlen (siehe [Besucher-Empfehlen](Besucher-Empfehlen)). Diese sind zunächst nicht veröffentlicht. Über den Filter **„Nicht verifiziert"** (👁️, mit Zähler `*`, sofern offene Einträge vorhanden sind) lassen sie sich anzeigen und einzeln veröffentlichen. Veröffentlichen klappt erst, wenn zwei Dinge geklärt sind; sonst erscheint oben ein Hinweis mit Link:
- **Ortsprüfung offen**: Die Empfehlung hat einen neuen Ort angelegt. Im Bearbeitungsformular unter „Ort“ entweder einen vorhandenen Ort übernehmen oder den neuen behalten
- **Mögliches Duplikat**: Die Empfehlung passt zu einer schon veröffentlichten Veranstaltung (gleiche Zeit und derselbe Ort, ein anderer Ort an derselben Stelle oder ein ähnlicher Titel im selben Ort). Über **„Vergleichen“** zusammenführen oder mit **„Akzeptieren“** beide behalten Empfehlungen können auch abgelehnt werden; der Ablehnungsgrund wird dem Empfehlenden per E-Mail mitgeteilt.

## Duplikate

Der automatische Import funktioniert nicht immer einwandfrei, da Veranstaltungen aus einem iCal-Feed nicht immer zuverlässig einer bereits gespeicherten Veranstaltung zugeordnet werden können. Dasselbe gilt für Empfehlungen, die zu einer schon veröffentlichten Veranstaltung passen. Entsprechende Veranstaltungen werden markiert und lassen sich über den Button **„Mögliche Duplikate"** anzeigen. In der Liste tragen sie ein Badge **„Mögliches Duplikat"** mit einem Link **„Klären"**, über den das Duplikat paarweise aufgelöst werden kann.

## 🗂️ Sammlungen

Eine Sammlung ist eine feste Auswahl von Veranstaltungen, zum Beispiel „Balfolk im Rheinland, ohne Workshops“. Sie bekommt eine eigene Seite unter `/c/…` mit Karte und Kalender, Abonnements (iCal, RSS, JSON), einen Einbettungscode für andere Webseiten und eine Bildschirmanzeige. Sammlungen legen Administratoren an:

1. Im Menü **Sammlungen** öffnen und **Neue Sammlung** wählen
2. **Name** und **Adresse** eintragen (z. B. `balfolk-rheinland`), optional eine **Beschreibung**
3. Die Auswahl festlegen:
   - **Tags**: „Eines davon“ ankreuzen, was dabei sein soll, „Keines davon“, was wegfallen soll
   - **Organisationen**, **Orte** (ein Gebäude schließt seine Räume ein) und **Feed-Quellen**
   - **Gebiet**: einen Ort eintragen, **Koordinaten suchen** klicken und den **Umkreis** in km angeben; oder Länder und Regionen
   - **Zeitraum**: z. B. nur die nächsten 60 Tage
4. Rechts zeigt die **Vorschau** sofort, wie viele Veranstaltungen passen, und die ersten davon
5. **Speichern**

Mit **Auf der Startseite zeigen** erscheint die Sammlung als Link über der Karte der Startseite (in der angegebenen **Reihenfolge**), solange sie kommende Veranstaltungen hat. Auf der Seite der Sammlung stehen unter **Einbetten und Bildschirmanzeige** der Einbettungscode und der Link zur Bildschirmanzeige.

Wird die **Adresse** geändert, funktionieren alte Links und Abonnements nicht mehr.

---

**Weiter zu**: [Benutzer-Musiker](Benutzer-Musiker) | [Benutzer](Benutzer)

