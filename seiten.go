package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dschonas04/baukasten/sso"
	"github.com/Dschonas04/baukasten/web"
)

func groesse(n int64) string {
	f := float64(n)
	for _, e := range []string{"B", "KB", "MB", "GB"} {
		if f < 1000 {
			if e == "B" || f >= 100 {
				return fmt.Sprintf("%.0f %s", f, e)
			}
			return strings.Replace(fmt.Sprintf("%.1f %s", f, e), ".", ",", 1)
		}
		f /= 1000
	}
	return strings.Replace(fmt.Sprintf("%.2f TB", f), ".", ",", 1)
}

func tausend(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	return s
}

func dauer(s float64) string {
	if s < 60 {
		return strings.Replace(fmt.Sprintf("%.1f s", s), ".", ",", 1)
	}
	return fmt.Sprintf("%d min %d s", int(s)/60, int(s)%60)
}

var tagNamen = [7]string{"So", "Mo", "Di", "Mi", "Do", "Fr", "Sa"}

func termin(t time.Time) string {
	if t.IsZero() {
		return "kein Termin"
	}
	t = t.Local()
	return tagNamen[t.Weekday()] + t.Format(", 02.01. 15:04")
}

func funktionen() template.FuncMap {
	return template.FuncMap{"groesse": groesse, "tausend": tausend, "dauer": dauer, "termin": termin,
		"differenz": func(ab Abweichung) string {
			d := max(ab.Nachher, 0) - max(ab.Vorher, 0)
			if d > 0 {
				return "+" + tausend(d)
			}
			return tausend(d)
		}}
}

type Daten struct {
	App, Titel, Nav string
	Nutzer          sso.SSONutzer
	Token           string
	Hinweis, Fehler string
	Lage            string
	D               any
}

func (a *App) zeigen(w http.ResponseWriter, r *http.Request, seite, titel, nav string, d any, fehler ...error) {
	n, _ := a.sso.Wer(r)
	dt := Daten{App: "Dumpr", Titel: titel, Nav: nav, Nutzer: n, Token: web.FormToken(w, r), Hinweis: r.URL.Query().Get("hinweis"), D: d}
	dt.Lage = a.lageText()
	for _, f := range fehler {
		if f != nil {
			dt.Fehler = strings.TrimSpace(dt.Fehler + " " + f.Error())
		}
	}
	a.v.Ausgeben(w, seite, dt)
}

func (a *App) lageText() string {
	jetzt, seit, wartend := a.arbeiter.Lage()
	if jetzt == "" && wartend == 0 {
		return ""
	}
	t := "Läuft: " + jetzt + ", seit " + dauer(time.Since(seit).Truncate(time.Second).Seconds())
	if jetzt == "" {
		t = "Startet gleich"
	}
	if wartend > 0 {
		t += ", " + web.Mehrzahl(wartend, "Auftrag wartet", "Aufträge warten")
	}
	return t
}

func (a *App) lage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	web.AlsJSON(w, http.StatusOK, map[string]string{"text": a.lageText()})
}

func (a *App) wer(r *http.Request) string {
	n, _ := a.sso.Wer(r)
	if n.Nutzer != "" {
		return n.Nutzer
	}
	return n.Name
}

// ---------- Übersicht ----------

type Zeile struct {
	Name, Ort   string
	Da, Aus     bool // läuft gerade, von der Sicherung ausgenommen
	Anzahl      int
	Letzte      *Sicherung
	Probe       *Probe
	ProbeZeit   time.Time
	Alt, Fehler bool
}

func (a *App) uebersicht(w http.ResponseWriter, r *http.Request) {
	quellen, qf := a.alleQuellen(r.Context())
	liste, pf := a.pbs.Sicherungen(r.Context())
	st := a.stand.Lesen()
	zeilen := map[string]*Zeile{}
	for _, q := range quellen {
		zeilen[q.Name] = &Zeile{Name: q.Name, Ort: q.Ort, Da: true, Aus: st.Aus[q.Name]}
	}
	for i := range liste {
		s := &liste[i]
		z := zeilen[s.Name]
		if z == nil {
			z = &Zeile{Name: s.Name, Aus: st.Aus[s.Name]}
			zeilen[s.Name] = z
		}
		z.Anzahl++
		if z.Letzte == nil {
			z.Letzte = s
		}
		if p, da := st.Proben[s.ID()]; da && z.Probe == nil {
			z.Probe, z.ProbeZeit = &p, s.Zeit
		}
	}
	var alle []*Zeile
	probleme := 0
	for _, z := range zeilen {
		z.Alt = !z.Aus && (z.Letzte == nil || z.Letzte.Zeit.Before(time.Now().Add(-altNach)))
		z.Fehler = z.Probe != nil && !z.Probe.OK
		if z.Alt || z.Fehler {
			probleme++
		}
		alle = append(alle, z)
	}
	sort.Slice(alle, func(i, j int) bool { return alle[i].Name < alle[j].Name })
	a.zeigen(w, r, "uebersicht", "Datenbanken", "uebersicht", map[string]any{
		"Zeilen": alle, "Anzahl": len(liste), "Summe": st.Summe, "Naechster": st.naechster(time.Now()), "Probleme": probleme,
	}, qf, pf)
}

// altNach passt zum Alarm: zwei Termine pro Woche liegen höchstens vier Tage auseinander.
const altNach = 5 * 24 * time.Hour

// ---------- Eine Datenbank ----------

type SicherungsZeile struct {
	Sicherung
	Speicher *Uebertragen
	Probe    *Probe
	Davor    string // Schlüssel der nächstälteren
}

func (a *App) datenbank(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	quellen, qf := a.alleQuellen(r.Context())
	liste, pf := a.pbs.Sicherungen(r.Context())
	st := a.stand.Lesen()
	var zeilen []SicherungsZeile
	for _, s := range liste {
		if s.Name != name {
			continue
		}
		z := SicherungsZeile{Sicherung: s}
		if u, da := st.Speicher[s.ID()]; da {
			z.Speicher = &u
		}
		if p, da := st.Proben[s.ID()]; da {
			z.Probe = &p
		}
		if n := len(zeilen); n > 0 {
			zeilen[n-1].Davor = s.Schluessel()
		}
		zeilen = append(zeilen, z)
	}
	var q *Quelle
	for i := range quellen {
		if quellen[i].Name == name {
			q = &quellen[i]
		}
	}
	if q == nil && len(zeilen) == 0 && qf == nil && pf == nil {
		http.NotFound(w, r)
		return
	}
	a.zeigen(w, r, "datenbank", name, "uebersicht", map[string]any{"Name": name, "Quelle": q, "Zeilen": zeilen, "Aus": st.Aus[name]}, qf, pf)
}

func (a *App) vergleich(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	alt, err := a.pbs.Suche(r.Context(), name, r.URL.Query().Get("alt"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	neu, err := a.pbs.Suche(r.Context(), name, r.URL.Query().Get("neu"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if alt.Zeit.After(neu.Zeit) {
		alt, neu = neu, alt
	}
	a.zeigen(w, r, "vergleich", name+" vergleichen", "uebersicht", map[string]any{"Name": name, "Alt": alt, "Neu": neu,
		"Ab": vergleiche(alt.Meta.Tabellen, neu.Meta.Tabellen), "Gleich": len(neu.Meta.Tabellen)})
}

// ---------- Aufträge ----------

func ziel(name string) string { return "/d/" + url.PathEscape(name) }

func (a *App) sichernStarten(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	if name == "" {
		a.arbeiter.Dazu(Auftrag{Art: "sichern", Name: "Alle Datenbanken", Wer: a.wer(r), tun: a.planlauf})
		web.Zurueck(w, r, "/", "Die Sicherung aller Datenbanken läuft.")
		return
	}
	// Nur Namen annehmen, die gerade wirklich laufen.
	if _, err := a.quelle(r.Context(), name); err != nil {
		web.Zurueck(w, r, "/", err.Error())
		return
	}
	a.arbeiter.Dazu(Auftrag{Art: "sichern", Name: name, Wer: a.wer(r),
		tun: func(c context.Context) (string, error) { return a.sichern(c, name, "von Hand") }})
	web.Zurueck(w, r, ziel(name), "Die Sicherung läuft.")
}

// ausAdresse findet die Sicherung zur Adresse oder antwortet mit 404.
func (a *App) ausAdresse(w http.ResponseWriter, r *http.Request) (Sicherung, bool) {
	s, err := a.pbs.Suche(r.Context(), r.PathValue("name"), r.PathValue("zeit"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return s, false
	}
	return s, true
}

func (a *App) pruefenStarten(w http.ResponseWriter, r *http.Request) {
	if s, ok := a.ausAdresse(w, r); ok {
		a.arbeiter.Dazu(Auftrag{Art: "prüfen", Name: s.Name, Wer: a.wer(r),
			tun: func(c context.Context) (string, error) { return a.pruefen(c, s) }})
		web.Zurueck(w, r, ziel(s.Name), "Die Prüfung läuft.")
	}
}

func (a *App) zurueckspielenStarten(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ausAdresse(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(r.FormValue("bestaetigung")) != s.Name {
		web.Zurueck(w, r, ziel(s.Name), "Nichts geändert: Der eingetippte Name stimmt nicht.")
		return
	}
	a.arbeiter.Dazu(Auftrag{Art: "zurückspielen", Name: s.Name, Wer: a.wer(r),
		tun: func(c context.Context) (string, error) { return a.zurueckspielen(c, s) }})
	web.Zurueck(w, r, ziel(s.Name), "Dumpr sichert den jetzigen Stand und spielt dann den alten ein.")
}

func (a *App) schuetzen(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ausAdresse(w, r)
	if !ok {
		return
	}
	text := "Die Sicherung ist geschützt und wird nicht ausgedünnt."
	if s.Geschuetzt {
		text = "Der Schutz ist aufgehoben."
	}
	if err := a.pbs.Schuetzen(r.Context(), s, !s.Geschuetzt); err != nil {
		text = "Nicht geändert: " + err.Error()
	}
	web.Zurueck(w, r, ziel(s.Name), text)
}

func (a *App) loeschen(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ausAdresse(w, r)
	if !ok {
		return
	}
	if s.Geschuetzt {
		web.Zurueck(w, r, ziel(s.Name), "Diese Sicherung ist geschützt.")
		return
	}
	text := "Die Sicherung vom " + s.Zeit.Local().Format("02.01.2006 15:04") + " ist gelöscht."
	err := a.pbs.Loeschen(r.Context(), s)
	if err != nil {
		text = "Nicht gelöscht: " + err.Error()
	}
	a.merken(func(st *Stand) {
		st.Protokoll = append([]Eintrag{{Zeit: time.Now(), Art: "löschen", Name: s.Name, OK: err == nil, Text: text, Wer: a.wer(r)}}, st.Protokoll...)
	})
	web.Zurueck(w, r, ziel(s.Name), text)
}

// laden holt den Dump vom PBS und schickt ihn an den Browser.
func (a *App) laden(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ausAdresse(w, r)
	if !ok {
		return
	}
	datei, weg, err := a.pbs.Holen(r.Context(), s, a.arbeit)
	if err != nil {
		log.Printf("Laden %s: %v", s.ID(), err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer weg()
	f, err := os.Open(datei)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+s.Name+"_"+s.Zeit.Local().Format("2006-01-02_15-04")+`.dump"`)
	http.ServeContent(w, r, "", s.Zeit, f)
}

// ---------- Plan und Protokoll ----------

func (a *App) plan(w http.ResponseWriter, r *http.Request) {
	quellen, qf := a.alleQuellen(r.Context())
	st := a.stand.Lesen()
	type wahl struct {
		Name string
		An   bool
	}
	namen := map[string]bool{}
	for _, q := range quellen {
		namen[q.Name] = true
	}
	for n := range st.Letzte {
		namen[n] = true
	}
	for n := range st.Aus {
		namen[n] = true
	}
	var db []wahl
	for n := range namen {
		db = append(db, wahl{n, !st.Aus[n]})
	}
	sort.Slice(db, func(i, j int) bool { return db[i].Name < db[j].Name })
	type tag struct {
		Nr   int
		Name string
		An   bool
	}
	var tage []tag
	for i := 1; i <= 7; i++ {
		tage = append(tage, tag{i % 7, tagNamen[i%7], st.Tage[i%7]})
	}
	a.zeigen(w, r, "plan", "Plan", "plan", map[string]any{"Tage": tage, "Uhrzeit": st.Uhrzeit, "Probe": st.ProbeNachher, "DB": db, "Naechster": st.naechster(time.Now())}, qf)
}

func (a *App) planSpeichern(w http.ResponseWriter, r *http.Request) {
	if _, err := time.Parse("15:04", r.FormValue("uhrzeit")); err != nil {
		web.Zurueck(w, r, "/plan", "Nicht gespeichert: Die Uhrzeit braucht die Form 12:30.")
		return
	}
	an := map[string]bool{}
	for _, n := range r.Form["db"] {
		an[n] = true
	}
	a.merken(func(s *Stand) {
		s.Tage = [7]bool{}
		for _, t := range r.Form["tag"] {
			if n, err := strconv.Atoi(t); err == nil && n >= 0 && n < 7 {
				s.Tage[n] = true
			}
		}
		s.Uhrzeit = r.FormValue("uhrzeit")
		s.ProbeNachher = r.FormValue("probe") != ""
		// Nur was im Formular stand, ändert sich.
		for _, n := range r.Form["bekannt"] {
			if !nameMuster.MatchString(n) {
				continue
			}
			if an[n] {
				delete(s.Aus, n)
			} else {
				s.Aus[n] = true
				delete(s.Letzte, n)
			}
		}
		s.LetzterPlan = time.Now() // ein schon vergangener Termin wird nicht nachgeholt
	})
	web.Zurueck(w, r, "/plan", "Der Plan ist gespeichert.")
}

func (a *App) protokoll(w http.ResponseWriter, r *http.Request) {
	a.zeigen(w, r, "protokoll", "Protokoll", "protokoll", a.stand.Lesen().Protokoll)
}

// ---------- Prometheus ----------

func (a *App) metriken(w http.ResponseWriter, r *http.Request) {
	if a.metrik == "" {
		http.NotFound(w, r)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.metrik)) != 1 {
		http.Error(w, "Kennwort fehlt", http.StatusUnauthorized)
		return
	}
	s := a.stand.Lesen()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintln(w, "# TYPE pbs_datenbank_letzte_sicherung_sekunden gauge")
	for n, t := range s.Letzte {
		if !s.Aus[n] {
			fmt.Fprintf(w, "pbs_datenbank_letzte_sicherung_sekunden{datenbank=%q} %d\n", n, t.Unix())
		}
	}
	fmt.Fprintf(w, "# TYPE pbs_datenbanken_erfolg gauge\npbs_datenbanken_erfolg %d\n", eins(s.PlanOK))
	// Je Datenbank zählt nur die jüngste Prüfung.
	juengste := map[string]Probe{}
	for id, p := range s.Proben {
		if t := strings.Split(id, "/"); len(t) == 3 && p.Zeit.After(juengste[t[1]].Zeit) {
			juengste[t[1]] = p
		}
	}
	fmt.Fprintln(w, "# TYPE pbs_datenbank_pruefung_erfolg gauge")
	for n, p := range juengste {
		if !s.Aus[n] {
			fmt.Fprintf(w, "pbs_datenbank_pruefung_erfolg{datenbank=%q} %d\n", n, eins(p.OK))
		}
	}
}

func eins(b bool) int {
	if b {
		return 1
	}
	return 0
}
