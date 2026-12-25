package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Auftrag ist eine Sicherung, Prüfung oder Rücksicherung. Alle laufen
// nacheinander: Sie teilen sich Arbeitsordner und Platte.
type Auftrag struct {
	Art  string // sichern, prüfen, zurückspielen
	Name string
	Wer  string
	tun  func(context.Context) (string, error)
}

type Arbeiter struct {
	mu      sync.Mutex
	jetzt   *Auftrag
	seit    time.Time
	wartend []Auftrag
	wecken  chan struct{}
}

func (w *Arbeiter) Dazu(a Auftrag) {
	w.mu.Lock()
	defer w.mu.Unlock()
	alle := w.wartend
	if w.jetzt != nil {
		alle = append([]Auftrag{*w.jetzt}, alle...)
	}
	for _, x := range alle {
		if x.Art == a.Art && x.Name == a.Name {
			return // doppelt geklickt
		}
	}
	w.wartend = append(w.wartend, a)
	select {
	case w.wecken <- struct{}{}:
	default:
	}
}

// Lage sagt, was läuft und was wartet.
func (w *Arbeiter) Lage() (jetzt string, seit time.Time, wartend int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.jetzt != nil {
		jetzt = w.jetzt.Name + " " + w.jetzt.Art
	}
	return jetzt, w.seit, len(w.wartend)
}

func (a *App) arbeiten(ctx context.Context) {
	w := &a.arbeiter
	for {
		w.mu.Lock()
		if len(w.wartend) == 0 {
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-w.wecken:
				continue
			}
		}
		auf := w.wartend[0]
		w.wartend = w.wartend[1:]
		w.jetzt, w.seit = &auf, time.Now()
		w.mu.Unlock()

		c, ende := context.WithTimeout(ctx, 3*time.Hour)
		text, err := auf.tun(c)
		ende()
		if err != nil {
			text = err.Error()
			log.Printf("%s %s: FEHLER: %s", auf.Name, auf.Art, text)
		} else {
			log.Printf("%s %s: %s", auf.Name, auf.Art, text)
		}
		a.merken(func(s *Stand) {
			e := Eintrag{Zeit: w.seit, Art: auf.Art, Name: auf.Name, OK: err == nil, Text: text, Dauer: time.Since(w.seit).Seconds(), Wer: auf.Wer}
			s.Protokoll = append([]Eintrag{e}, s.Protokoll...)
			if len(s.Protokoll) > 300 {
				s.Protokoll = s.Protokoll[:300]
			}
		})
		w.mu.Lock()
		w.jetzt = nil
		w.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

func (a *App) merken(f func(*Stand)) {
	if err := a.stand.Aendern(f); err != nil {
		log.Printf("Stand nicht gespeichert: %v", err)
	}
}

// platzPruefen lässt neben der Datei immer 2 GiB frei.
func platzPruefen(ordner string, braucht int64) error {
	var f syscall.Statfs_t
	if err := syscall.Statfs(ordner, &f); err != nil {
		return err
	}
	if frei := int64(f.Bavail) * int64(f.Bsize); frei < braucht+2<<30 {
		return fmt.Errorf("zu wenig Platz im Arbeitsordner: %s frei, gebraucht werden %s und 2 GB Reserve", groesse(frei), groesse(braucht))
	}
	return nil
}

// ---------- Sichern ----------

// psql und pg_dump laufen im Container der Datenbank, die Version passt damit
// immer zum Server. Die Variablen setzt das Postgres-Abbild.
const (
	// Der feste search_path verhindert, dass eine gleichnamige Funktion aus der
	// Datenbank selbst mit den Rechten des Superusers läuft (CVE-2018-1058).
	shPsql = `PGOPTIONS="-c search_path=pg_catalog" exec psql -X -q -At -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-${POSTGRES_USER:-postgres}}"`
	shDump = `exec pg_dump -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-${POSTGRES_USER:-postgres}}" -Fc -Z0 --snapshot="$1"`

	sqlZeilen = `select coalesce(json_object_agg(table_schema||'.'||table_name,
 (xpath('/row/c/text()', query_to_xml(format('select count(*) c from only %I.%I', table_schema, table_name), false, true, '')))[1]::text::bigint), '{}')
 from information_schema.tables where table_type='BASE TABLE' and table_schema not in ('pg_catalog','information_schema') and table_schema not like 'pg_temp%';`
	sqlKopf = `select json_build_object('datenbank', current_database(), 'benutzer', current_user, 'version', current_setting('server_version_num')::int/10000);`
)

var schnappschussMuster = regexp.MustCompile(`^[0-9A-Fa-f-]{5,64}$`)

func einzeilig(s string) string { return strings.ReplaceAll(s, "\n", " ") + "\n" }

// dumpen schreibt den Dump nach ziel. Eine offene Transaktion hält den Stand
// fest: Der Dump und die gezählten Zeilen beschreiben denselben Augenblick.
func dumpen(ctx context.Context, q Quelle, ziel string) (m Meta, err error) {
	ctx, ende := context.WithCancel(ctx)
	defer ende()
	c := q.imContainer(ctx, "sh", "-c", shPsql)
	var psqlFehler bytes.Buffer
	c.Stderr = &psqlFehler
	ein, err := c.StdinPipe()
	if err != nil {
		return m, err
	}
	aus, err := c.StdoutPipe()
	if err != nil {
		return m, err
	}
	if err = c.Start(); err != nil {
		return m, err
	}
	fertig := false
	defer func() {
		if !fertig {
			ende()
			_ = c.Wait()
		}
	}()
	leser := bufio.NewReader(aus)
	frage := func(sql string) (string, error) {
		if _, err := io.WriteString(ein, einzeilig(sql)); err != nil {
			return "", befehlsFehler("psql", err, psqlFehler.String())
		}
		z, err := leser.ReadString('\n')
		if err != nil {
			ende()
			_ = c.Wait()
			fertig = true
			return "", befehlsFehler("psql", err, psqlFehler.String())
		}
		return strings.TrimSpace(z), nil
	}
	schnappschuss, err := frage("begin isolation level repeatable read read only; select pg_export_snapshot();")
	if err != nil {
		return m, err
	}
	if !schnappschussMuster.MatchString(schnappschuss) {
		return m, fmt.Errorf("psql: unerwartete Antwort %q", schnappschuss)
	}
	kopf, err := frage(sqlKopf)
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal([]byte(kopf), &m); err != nil {
		return m, fmt.Errorf("psql: %w", err)
	}

	f, err := os.OpenFile(ziel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return m, err
	}
	var dumpFehler bytes.Buffer
	d := q.imContainer(ctx, "sh", "-c", shDump, "sh", schnappschuss)
	d.Stdout, d.Stderr = f, &dumpFehler
	err = d.Run()
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return m, befehlsFehler("pg_dump", err, dumpFehler.String())
	}
	if err = istDump(ziel); err != nil {
		return m, err
	}

	zeilen, err := frage(sqlZeilen)
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal([]byte(zeilen), &m.Tabellen); err != nil {
		return m, fmt.Errorf("psql: %w", err)
	}
	_, _ = io.WriteString(ein, "commit;\n")
	_ = ein.Close()
	err = c.Wait()
	fertig = true
	if err != nil {
		return m, befehlsFehler("psql", err, psqlFehler.String())
	}
	m.Bild = q.Bild
	return m, nil
}

func istDump(datei string) error {
	// Ein Verweis im Archiv könnte sonst auf Dateien von Dumpr selbst zeigen.
	if i, err := os.Lstat(datei); err != nil {
		return err
	} else if !i.Mode().IsRegular() {
		return errors.New("Der Dump ist keine gewöhnliche Datei")
	}
	f, err := os.Open(datei)
	if err != nil {
		return err
	}
	defer f.Close()
	k := make([]byte, 5)
	if _, err := io.ReadFull(f, k); err != nil || string(k) != "PGDMP" {
		return errors.New("Die Datei ist kein gültiger Dump")
	}
	return nil
}

func (a *App) quelle(ctx context.Context, name string) (Quelle, error) {
	liste, err := findeQuellen(ctx, a.namespaces)
	for _, q := range liste {
		if q.Name == name {
			return q, nil
		}
	}
	if err != nil {
		return Quelle{}, err
	}
	return Quelle{}, fmt.Errorf("Die Datenbank %s läuft gerade nicht", name)
}

func (a *App) sichern(ctx context.Context, name, grund string) (string, error) {
	q, err := a.quelle(ctx, name)
	if err != nil {
		return "", err
	}
	// Die vorige Größe ist die beste Schätzung für den Platzbedarf.
	var bisher int64
	liste, err := a.pbs.Sicherungen(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range liste {
		if s.Name == name {
			bisher = s.Groesse
			break
		}
	}
	if err := platzPruefen(a.arbeit, bisher); err != nil {
		return "", err
	}
	ordner, err := os.MkdirTemp(a.arbeit, "sichern-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(ordner)
	inhalt := filepath.Join(ordner, "inhalt")
	if err := os.Mkdir(inhalt, 0o700); err != nil {
		return "", err
	}
	beginn := time.Now()
	m, err := dumpen(ctx, q, filepath.Join(inhalt, "dump.pgdump"))
	if err != nil {
		return "", err
	}
	m.Grund, m.Dauer = grund, time.Since(beginn).Seconds()
	roh, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	metaDatei := filepath.Join(ordner, "meta.json")
	if err := os.WriteFile(metaDatei, roh, 0o600); err != nil {
		return "", err
	}
	u, err := a.pbs.Ablegen(ctx, name, inhalt, metaDatei)
	if err != nil {
		return "", err
	}
	liste, err = a.pbs.Sicherungen(ctx)
	if err != nil {
		return "", fmt.Errorf("abgelegt, aber die Liste vom PBS fehlt: %w", err)
	}
	for _, s := range liste {
		if s.Name != name {
			continue
		}
		if s.Zeit.Before(beginn.Add(-time.Minute)) {
			break
		}
		a.merken(func(st *Stand) {
			st.Letzte[name] = s.Zeit
			st.Speicher[s.ID()] = u
			st.Summe.Inhalt += u.Inhalt
			st.Summe.Neu += u.Neu
			st.Summe.Gepackt += u.Gepackt
			aufraeumen(st, liste)
		})
		return fmt.Sprintf("%s gesichert, %s neu gespeichert", groesse(u.Inhalt), groesse(u.Gepackt)), nil
	}
	return "", errors.New("Der PBS führt die neue Sicherung nicht auf")
}

// aufraeumen vergisst Angaben zu Sicherungen, die der PBS ausgedünnt hat.
func aufraeumen(st *Stand, liste []Sicherung) {
	da := map[string]bool{}
	for _, s := range liste {
		da[s.ID()] = true
	}
	for id := range st.Speicher {
		if !da[id] {
			delete(st.Speicher, id)
		}
	}
	for id := range st.Proben {
		if !da[id] {
			delete(st.Proben, id)
		}
	}
}

// ---------- Prüfen ----------

// probeBildMuster: Die Beschreibung liegt auf dem PBS und gilt als fremd. Gestartet
// werden nur die offiziellen Abbilder.
var probeBildMuster = regexp.MustCompile(`^(docker\.io/)?((library/)?postgres|pgvector/pgvector):[A-Za-z0-9_.-]+$`)

// probeBild wählt das Abbild der Prüfung: das ursprüngliche, wenn es erlaubt und
// schon da ist, sonst das offizielle in derselben Hauptversion.
func probeBild(ctx context.Context, m Meta) (string, error) {
	if m.Version < 10 || m.Version > 99 {
		return "", fmt.Errorf("unbekannte Postgres-Version %d", m.Version)
	}
	erlaubt := probeBildMuster.MatchString(m.Bild)
	if erlaubt && strings.Contains(m.Bild, "pgvector") {
		return m.Bild, nil
	}
	if !erlaubt {
		return fmt.Sprintf("postgres:%d-alpine", m.Version), nil
	}
	if _, err := lauf(ctx, "docker", "image", "inspect", "-f", "{{.Id}}", m.Bild); err == nil {
		return m.Bild, nil
	}
	return fmt.Sprintf("postgres:%d-alpine", m.Version), nil
}

// pruefen spielt eine Sicherung in einen Wegwerf-Container ohne Netz ein und
// zählt die Zeilen jeder Tabelle nach.
func (a *App) pruefen(ctx context.Context, s Sicherung) (text string, err error) {
	defer func() {
		if ctx.Err() != nil {
			return // Abbruch sagt nichts über die Sicherung
		}
		p := Probe{Zeit: time.Now(), OK: err == nil, Text: text}
		if err != nil {
			p.Text = err.Error()
		}
		a.merken(func(st *Stand) { st.Proben[s.ID()] = p })
	}()
	if s.Meta.Benutzer == "" || s.Meta.Bild == "" {
		return "", errors.New("Die Beschreibung der Sicherung fehlt")
	}
	datei, weg, err := a.pbs.Holen(ctx, s, a.arbeit)
	if err != nil {
		return "", err
	}
	defer weg()
	if err := platzPruefen(a.arbeit, 2*s.Groesse); err != nil {
		return "", err
	}
	zufall := make([]byte, 4)
	_, _ = rand.Read(zufall)
	name := "dumpr-probe-" + hex.EncodeToString(zufall)
	bild, err := probeBild(ctx, s.Meta)
	if err != nil {
		return "", err
	}
	defer func() {
		c, ende := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer ende()
		_, _ = lauf(c, "docker", "rm", "-fv", name)
	}()
	if _, err := lauf(ctx, "docker", "run", "-d", "--name", name, "--label", "dumpr.probe=1", "--network", "none",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER", "--cap-add", "SETUID", "--cap-add", "SETGID",
		"--security-opt", "no-new-privileges", "--memory", "2g", "--pids-limit", "256",
		"-e", "POSTGRES_USER="+s.Meta.Benutzer, "-e", "POSTGRES_DB="+s.Meta.Datenbank, "-e", "POSTGRES_HOST_AUTH_METHOD=trust", bild); err != nil {
		return "", err
	}
	q := Quelle{Name: name, davor: []string{"docker", "exec", "-i", name}}
	// Beim Einrichten lauscht Postgres nur auf dem Socket, über TCP erst danach.
	for i := 0; ; i++ {
		if q.imContainer(ctx, "pg_isready", "-q", "-h", "127.0.0.1", "-U", s.Meta.Benutzer).Run() == nil {
			break
		}
		if i >= 90 || ctx.Err() != nil {
			return "", errors.New("Der Probe-Container startet nicht")
		}
		time.Sleep(time.Second)
	}
	if err := einspielen(ctx, q, datei, `exec pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --no-owner --no-acl --exit-on-error`); err != nil {
		return "", err
	}
	c := q.imContainer(ctx, "sh", "-c", shPsql)
	c.Stdin = strings.NewReader(einzeilig(sqlZeilen))
	var aus, fehler bytes.Buffer
	c.Stdout, c.Stderr = &aus, &fehler
	if err := c.Run(); err != nil {
		return "", befehlsFehler("psql", err, fehler.String())
	}
	var ist map[string]int64
	if err := json.Unmarshal(aus.Bytes(), &ist); err != nil {
		return "", err
	}
	if ab := vergleiche(s.Meta.Tabellen, ist); len(ab) > 0 {
		return "", fmt.Errorf("%d Tabellen weichen ab, zuerst %s: %d statt %d Zeilen", len(ab), ab[0].Tabelle, ab[0].Nachher, ab[0].Vorher)
	}
	return fmt.Sprintf("%d Tabellen mit %s Zeilen vollständig", len(ist), tausend(s.Meta.Zeilen())), nil
}

func einspielen(ctx context.Context, q Quelle, datei, befehl string) error {
	f, err := os.Open(datei)
	if err != nil {
		return err
	}
	defer f.Close()
	var fehler bytes.Buffer
	c := q.imContainer(ctx, "sh", "-c", befehl)
	c.Stdin, c.Stderr = f, &fehler
	if err := c.Run(); err != nil {
		return befehlsFehler("pg_restore", err, fehler.String())
	}
	return nil
}

// Abweichung ist eine Tabelle mit verschiedener Zeilenzahl, -1 heißt: gibt es nicht.
type Abweichung struct {
	Tabelle         string
	Vorher, Nachher int64
}

func vergleiche(vorher, nachher map[string]int64) (ab []Abweichung) {
	for t, n := range vorher {
		if m, da := nachher[t]; !da {
			ab = append(ab, Abweichung{t, n, -1})
		} else if m != n {
			ab = append(ab, Abweichung{t, n, m})
		}
	}
	for t, m := range nachher {
		if _, da := vorher[t]; !da {
			ab = append(ab, Abweichung{t, -1, m})
		}
	}
	sort.Slice(ab, func(i, j int) bool { return ab[i].Tabelle < ab[j].Tabelle })
	return
}

// ---------- Zurückspielen ----------

// zurueckspielen ersetzt den Inhalt der laufenden Datenbank. Vorher entsteht
// eine frische Sicherung. Alles läuft in einer Transaktion: Geht etwas schief,
// bleibt die Datenbank, wie sie war.
func (a *App) zurueckspielen(ctx context.Context, s Sicherung) (string, error) {
	q, err := a.quelle(ctx, s.Name)
	if err != nil {
		return "", err
	}
	datei, weg, err := a.pbs.Holen(ctx, s, a.arbeit)
	if err != nil {
		return "", err
	}
	defer weg()
	if _, err := a.sichern(ctx, s.Name, "vor dem Zurückspielen"); err != nil {
		return "", fmt.Errorf("nichts geändert, die Sicherung davor ist gescheitert: %w", err)
	}
	err = einspielen(ctx, q, datei, `export PGOPTIONS="-c lock_timeout=30s"
exec pg_restore -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-${POSTGRES_USER:-postgres}}" --clean --if-exists --single-transaction`)
	if err != nil {
		return "", fmt.Errorf("nichts geändert: %w", err)
	}
	return "Stand vom " + s.Zeit.Local().Format("02.01.2006 15:04") + " eingespielt", nil
}

// ---------- Plan ----------

// planen sieht jede Minute nach, ob ein Termin fällig ist. Ein Termin, der auf
// eine Auszeit fiel, wird beim Start nachgeholt.
func (a *App) planen(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s := a.stand.Lesen()
		if f := s.faellig(time.Now()); !f.IsZero() && s.LetzterPlan.Before(f) {
			a.merken(func(s *Stand) { s.LetzterPlan = time.Now() })
			a.arbeiter.Dazu(Auftrag{Art: "nach Plan sichern", Name: "Alle Datenbanken", Wer: "Plan", tun: a.planlauf})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) planlauf(ctx context.Context) (string, error) {
	quellen, err := findeQuellen(ctx, a.namespaces)
	var fehler []string
	if err != nil {
		fehler = append(fehler, err.Error())
	}
	stand := a.stand.Lesen()
	gut := 0
	for _, q := range quellen {
		if stand.Aus[q.Name] {
			continue
		}
		if _, err := a.sichern(ctx, q.Name, "Plan"); err != nil {
			log.Printf("%s: %v", q.Name, err)
			fehler = append(fehler, q.Name+": "+err.Error())
			continue
		}
		gut++
	}
	if gut == 0 && len(fehler) == 0 {
		fehler = append(fehler, "keine Datenbank gefunden")
	}
	a.merken(func(s *Stand) { s.PlanOK = len(fehler) == 0 })
	if stand.ProbeNachher {
		if s, ok := a.naechsteProbe(ctx); ok {
			a.arbeiter.Dazu(Auftrag{Art: "prüfen", Name: s.Name, Wer: "Plan", tun: func(c context.Context) (string, error) { return a.pruefen(c, s) }})
		}
	}
	if len(fehler) > 0 {
		return "", fmt.Errorf("%d gesichert, Fehler: %s", gut, strings.Join(fehler, "; "))
	}
	return fmt.Sprintf("%d Datenbanken gesichert", gut), nil
}

// naechsteProbe wählt die neueste Sicherung der Datenbank, deren letzte Prüfung
// am längsten her ist.
func (a *App) naechsteProbe(ctx context.Context) (Sicherung, bool) {
	liste, err := a.pbs.Sicherungen(ctx)
	if err != nil {
		return Sicherung{}, false
	}
	stand := a.stand.Lesen()
	neueste := map[string]Sicherung{}
	zuletzt := map[string]time.Time{}
	for _, s := range liste {
		if stand.Aus[s.Name] {
			continue
		}
		if _, da := neueste[s.Name]; !da {
			neueste[s.Name] = s
		}
		if p := stand.Proben[s.ID()]; p.Zeit.After(zuletzt[s.Name]) {
			zuletzt[s.Name] = p.Zeit
		}
	}
	var wahl Sicherung
	gefunden := false
	for n, s := range neueste {
		if !gefunden || zuletzt[n].Before(zuletzt[wahl.Name]) || (zuletzt[n].Equal(zuletzt[wahl.Name]) && n < wahl.Name) {
			wahl, gefunden = s, true
		}
	}
	return wahl, gefunden
}

// reste entfernt, was ein harter Abbruch hinterlassen hat.
func (a *App) reste(ctx context.Context) {
	alt, _ := filepath.Glob(filepath.Join(a.arbeit, "*-*"))
	for _, o := range alt {
		_ = os.RemoveAll(o)
	}
	aus, err := lauf(ctx, "docker", "ps", "-aq", "--filter", "label=dumpr.probe=1")
	if err != nil {
		log.Printf("Docker: %v", err)
		return
	}
	for _, id := range strings.Fields(string(aus)) {
		_, _ = lauf(ctx, "docker", "rm", "-fv", id)
	}
}
