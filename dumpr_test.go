package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dschonas04/baukasten/sso"
)

// Nachgestelltes docker: eine Datenbank „test-db“, deren psql feste Antworten gibt.
const falschesDocker = `#!/bin/sh
echo "$*" >>"$FALSCH/docker.log"
case "$1" in
ps) case "$*" in *-aq*) ;; *) echo "test-db postgres:18-alpine"; echo "web nginx:1"; echo "dumpr-probe-1 postgres:18 1";; esac ;;
exec) case "$*" in
  *pg_dump*) [ -e "$FALSCH/dump-kaputt" ] && { echo "server version mismatch" >&2; exit 1; }; printf 'PGDMPinhalt' ;;
  *pg_restore*) cat >"$FALSCH/eingespielt"; [ -e "$FALSCH/restore-kaputt" ] && { echo "lock timeout" >&2; exit 1; }; exit 0 ;;
  *pg_isready*) exit 0 ;;
  *psql*) while read -r z; do case "$z" in
      *pg_export_snapshot*) echo 00000003-0000001B-1 ;;
      *json_build_object*) echo '{"datenbank":"app","benutzer":"app","version":18}' ;;
      *json_object_agg*) cat "$FALSCH/zeilen"; echo ;;
    esac; done ;;
  esac ;;
esac
`

// Nachgestellter PBS: Sicherungen sind Ordner unter $FALSCH/pbs.
const falscherPBS = `#!/bin/sh
P="$FALSCH/pbs"; mkdir -p "$P"
case "$1 $2" in
"snapshot list")
  printf '['; k=
  for d in "$P"/*/*; do [ -d "$d" ] || continue
    printf '%s{"backup-id":"%s","backup-type":"host","backup-time":%s,"protected":%s,"files":[{"filename":"dump.pxar.didx","size":11},{"filename":"meta.conf.blob","size":9}]}' \
      "$k" "$(basename "$(dirname "$d")")" "$(basename "$d")" "$([ -e "$d/schutz" ] && echo true || echo false)"; k=,
  done; printf ']' ;;
"snapshot forget") IFS=/; set -- $3; rm -r "$P/$2/$(date -u -d "$3" +%s)" ;;
"snapshot protected") IFS=/; set -- $4 $5; touch "$P/$2/$(date -u -d "${3% *}" +%s)/schutz" ;;
backup*) o=${2#dump.pxar:}; m=${3#meta.conf:}; z=$(date +%s)
  while [ -e "$P/$5/$z" ]; do z=$((z+1)); done
  mkdir -p "$P/$5/$z"; cp "$o/dump.pgdump" "$P/$5/$z/"; cp "$m" "$P/$5/$z/meta"
  echo "dump.pxar: had to backup 1.5 MiB of 2 GiB (compressed 512 KiB) in 1 s" ;;
restore*) a=$3; ziel=$4; IFS=/; set -- $2; d="$P/$2/$(date -u -d "$3" +%s)"
  case "$a" in meta.conf) cat "$d/meta" ;; *) cp "$d/dump.pgdump" "$ziel/" ;; esac ;;
esac
`

func testApp(t *testing.T) (*App, string) {
	t.Helper()
	falsch := t.TempDir()
	for n, s := range map[string]string{"docker": falschesDocker, pbsClient: falscherPBS} {
		if err := os.WriteFile(filepath.Join(falsch, n), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	schreibe(t, falsch, "zeilen", `{"public.a":3,"public.b":1200}`)
	t.Setenv("FALSCH", falsch)
	t.Setenv("PATH", falsch+":"+os.Getenv("PATH"))
	t.Setenv("DUMPR_METRIK_KENNWORT", "geheim")
	a, err := neueApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return a, falsch
}

func schreibe(t *testing.T, ordner, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ordner, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAblauf(t *testing.T) {
	a, falsch := testApp(t)
	ctx := context.Background()
	if _, err := a.sichern(ctx, "docker-test-db", "von Hand"); err != nil {
		t.Fatal(err)
	}
	liste, err := a.pbs.Sicherungen(ctx)
	if err != nil || len(liste) != 1 {
		t.Fatalf("Liste: %v %v", liste, err)
	}
	s := liste[0]
	if s.Meta.Zeilen() != 1203 || s.Meta.Bild != "postgres:18-alpine" || s.Meta.Grund != "von Hand" {
		t.Errorf("Beschreibung: %+v", s.Meta)
	}
	st := a.stand.Lesen()
	if u := st.Speicher[s.ID()]; u.Gepackt != 512<<10 || u.Inhalt != 2<<30 {
		t.Errorf("Übertragen: %+v", u)
	}
	if st.Letzte["docker-test-db"].IsZero() {
		t.Error("letzte Sicherung nicht gemerkt")
	}

	if text, err := a.pruefen(ctx, s); err != nil || !strings.Contains(text, "1.203 Zeilen") {
		t.Errorf("Prüfung: %q %v", text, err)
	}
	log, _ := os.ReadFile(filepath.Join(falsch, "docker.log"))
	if !strings.Contains(string(log), "--network none") || !strings.Contains(string(log), "rm -fv dumpr-probe-") {
		t.Errorf("Probe-Container ohne Abschottung oder nicht entfernt:\n%s", log)
	}
	schreibe(t, falsch, "zeilen", `{"public.a":3,"public.b":1199}`)
	if _, err := a.pruefen(ctx, s); err == nil || !strings.Contains(err.Error(), "public.b: 1199 statt 1200") {
		t.Errorf("fehlende Zeile nicht erkannt: %v", err)
	}
	if a.stand.Lesen().Proben[s.ID()].OK {
		t.Error("fehlgeschlagene Prüfung steht als gelungen da")
	}

	// Zurückspielen sichert vorher den jetzigen Stand.
	if _, err := a.zurueckspielen(ctx, s); err != nil {
		t.Fatal(err)
	}
	liste, _ = a.pbs.Sicherungen(ctx)
	if len(liste) != 2 || liste[0].Meta.Grund != "vor dem Zurückspielen" {
		t.Errorf("Sicherung davor fehlt: %+v", liste)
	}
	if err := a.pbs.Loeschen(ctx, s); err != nil {
		t.Fatal(err)
	}
	if liste, _ = a.pbs.Sicherungen(ctx); len(liste) != 1 {
		t.Errorf("nicht gelöscht: %+v", liste)
	}
	if reste, _ := os.ReadDir(a.arbeit); len(reste) != 0 {
		t.Errorf("Arbeitsordner nicht leer: %v", reste)
	}
}

func TestKaputterDumpWirdNichtAbgelegt(t *testing.T) {
	a, falsch := testApp(t)
	schreibe(t, falsch, "dump-kaputt", "")
	_, err := a.sichern(context.Background(), "docker-test-db", "Plan")
	if err == nil || !strings.Contains(err.Error(), "version mismatch") {
		t.Fatalf("Fehler von pg_dump verloren: %v", err)
	}
	if _, err := a.planlauf(context.Background()); err == nil {
		t.Error("Planlauf meldet Erfolg")
	}
	if a.stand.Lesen().PlanOK {
		t.Error("Alarmwert steht auf gut")
	}
	if l, _ := a.pbs.Sicherungen(context.Background()); len(l) != 0 {
		t.Errorf("abgelegt: %v", l)
	}
	// Scheitert die Sicherung davor, wird nichts eingespielt.
	_ = os.Remove(filepath.Join(falsch, "dump-kaputt"))
	if _, err := a.sichern(context.Background(), "docker-test-db", "Plan"); err != nil {
		t.Fatal(err)
	}
	l, _ := a.pbs.Sicherungen(context.Background())
	schreibe(t, falsch, "dump-kaputt", "")
	if _, err := a.zurueckspielen(context.Background(), l[0]); err == nil || !strings.Contains(err.Error(), "nichts geändert") {
		t.Errorf("Zurückspielen ohne Sicherung davor: %v", err)
	}
	if _, err := os.Stat(filepath.Join(falsch, "eingespielt")); err == nil {
		t.Error("trotzdem eingespielt")
	}
}

func TestQuellen(t *testing.T) {
	testApp(t)
	q, err := findeQuellen(context.Background(), nil)
	if err != nil || len(q) != 1 || q[0].Name != "docker-test-db" {
		t.Errorf("%+v %v", q, err)
	}
	p, err := podQuellen("web", []byte(`{"items":[
	 {"metadata":{"name":"paperless-db-657f6984d4-vs8rl","labels":{"app":"paperless-db"}},"spec":{"containers":[{"name":"db","image":"postgres:16"}]}},
	 {"metadata":{"name":"shop-db-657f6984d4-abcde"},"spec":{"containers":[{"name":"db","image":"docker.io/pgvector/pgvector:pg18"}]}},
	 {"metadata":{"name":"alt-1","deletionTimestamp":"2026-01-01T00:00:00Z"},"spec":{"containers":[{"name":"db","image":"postgres:16"}]}},
	 {"metadata":{"name":"postgres-exporter-1"},"spec":{"containers":[{"name":"x","image":"postgres-exporter:1"}]}}]}`))
	if err != nil || len(p) != 2 || p[0].Name != "k3s-web.paperless-db" || p[1].Name != "k3s-web.shop-db" {
		t.Errorf("%+v %v", p, err)
	}
}

func TestPlan(t *testing.T) {
	s := Stand{Uhrzeit: "12:30"}
	s.Tage[time.Monday], s.Tage[time.Thursday] = true, true
	fr := time.Date(2026, 12, 25, 9, 0, 0, 0, time.Local)
	if f := s.faellig(fr); f.Day() != 24 || f.Hour() != 12 {
		t.Errorf("fällig: %v", f)
	}
	if n := s.naechster(fr); n.Day() != 28 {
		t.Errorf("nächster: %v", n)
	}
	mo := time.Date(2026, 12, 28, 12, 29, 0, 0, time.Local)
	if s.faellig(mo).Day() != 24 || s.faellig(mo.Add(time.Minute)).Day() != 28 {
		t.Error("Termin am selben Tag falsch")
	}
	nur := Stand{Uhrzeit: "12:30"}
	nur.Tage[time.Monday] = true
	if n := nur.naechster(mo.Add(2 * time.Minute)); n.Day() != 4 {
		t.Errorf("eine Woche weiter: %v", n)
	}
	if !(Stand{Uhrzeit: "12:30"}).naechster(fr).IsZero() {
		t.Error("ohne Tage kein Termin")
	}
}

func TestZahlen(t *testing.T) {
	for n, soll := range map[int64]string{0: "0", 999: "999", 1000: "1.000", 1234567: "1.234.567", -1000: "-1.000", -100: "-100"} {
		if ist := tausend(n); ist != soll {
			t.Errorf("tausend(%d) = %s", n, ist)
		}
	}
	if groesse(1906000000) != "1,9 GB" || groesse(512) != "512 B" {
		t.Error(groesse(1906000000), groesse(512))
	}
}

func TestSeitenUndSchutz(t *testing.T) {
	a, _ := testApp(t)
	if _, err := a.sichern(context.Background(), "docker-test-db", "Plan"); err != nil {
		t.Fatal(err)
	}
	l, _ := a.pbs.Sicherungen(context.Background())
	weg := "/d/docker-test-db/" + l[0].Schluessel()
	h := a.wege()
	ruf := func(art, pfad string, form url.Values, kekse []*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(art, "http://dumpr"+pfad, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, k := range kekse {
			r.AddCookie(k)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// Ohne Konto und ohne Anmeldung kommt niemand an Daten.
	for _, eingerichtet := range []bool{false, true} {
		if eingerichtet {
			a.sso.TestKontoDazu(sso.Konto{Name: "jonas", Hash: sso.PasswortHash("ein langes Passwort")})
		}
		for _, p := range []string{"/", "/plan", "/protokoll", "/api/lage", weg + "/laden"} {
			if w := ruf("GET", p, nil, nil); w.Code == http.StatusOK {
				t.Errorf("%s ist offen (eingerichtet: %v)", p, eingerichtet)
			}
		}
		ruf("POST", weg+"/zurueckspielen", url.Values{"bestaetigung": {"docker-test-db"}}, nil)
		if j, _, n := a.arbeiter.Lage(); j != "" || n != 0 {
			t.Fatal("Auftrag ohne Anmeldung angenommen")
		}
	}
	if w := ruf("GET", "/metrics", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("/metrics ohne Kennwort: %d", w.Code)
	}

	k, _ := a.sso.Konto("jonas")
	an := httptest.NewRecorder()
	a.sso.LokalAnmelden(an, httptest.NewRequest("POST", "http://dumpr/", nil), k)
	kekse := an.Result().Cookies()
	for _, p := range []string{"/", "/plan", "/protokoll", "/d/docker-test-db"} {
		w := ruf("GET", p, nil, kekse)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "</html>") {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if w := ruf("GET", weg+"/laden", nil, kekse); w.Body.String() != "PGDMPinhalt" {
		t.Errorf("Laden: %d %q", w.Code, w.Body.String())
	}
	if w := ruf("GET", "/d/docker-test-db/1/laden", nil, kekse); w.Code != http.StatusNotFound {
		t.Errorf("fremder Schlüssel: %d", w.Code)
	}
	// Ohne Formulartoken und mit falschem Namen passiert nichts.
	ruf("POST", weg+"/zurueckspielen", url.Values{"bestaetigung": {"docker-test-db"}}, kekse)
	token := strings.Repeat("a", 32)
	mit := append(kekse, &http.Cookie{Name: "formular", Value: token})
	ruf("POST", weg+"/zurueckspielen", url.Values{"token": {token}, "bestaetigung": {"falsch"}}, mit)
	if _, _, n := a.arbeiter.Lage(); n != 0 {
		t.Fatal("Zurückspielen ohne Bestätigung angenommen")
	}
	ruf("POST", weg+"/zurueckspielen", url.Values{"token": {token}, "bestaetigung": {"docker-test-db"}}, mit)
	if _, _, n := a.arbeiter.Lage(); n != 1 {
		t.Error("Zurückspielen nicht angenommen")
	}
	// Geschützte Stände lassen sich nicht löschen.
	ruf("POST", weg+"/schuetzen", url.Values{"token": {token}}, mit)
	ruf("POST", weg+"/loeschen", url.Values{"token": {token}}, mit)
	if l, _ := a.pbs.Sicherungen(context.Background()); len(l) != 1 || !l[0].Geschuetzt {
		t.Errorf("Schutz: %+v", l)
	}
	// Ausgenommene Datenbanken melden keinen Alarmwert mehr.
	ruf("POST", "/plan", url.Values{"token": {token}, "uhrzeit": {"08:15"}, "tag": {"3"}, "bekannt": {"docker-test-db"}}, mit)
	if s := a.stand.Lesen(); s.Uhrzeit != "08:15" || !s.Tage[3] || s.Tage[1] || !s.Aus["docker-test-db"] {
		t.Errorf("Plan: %+v", s)
	}
}

func TestProbeBild(t *testing.T) {
	testApp(t)
	for bild, soll := range map[string]string{
		"postgres:18-alpine":        "postgres:18-alpine",
		"boese.example/postgres:18": "postgres:18-alpine",
		"--privileged":              "postgres:18-alpine",
		"pgvector/pgvector:pg18":    "pgvector/pgvector:pg18",
		"boese.example/pgvector:1":  "postgres:18-alpine",
		"postgres:18 -v /:/host":    "postgres:18-alpine",
	} {
		if ist, err := probeBild(context.Background(), Meta{Bild: bild, Version: 18}); err != nil || ist != soll {
			t.Errorf("%s: %s %v", bild, ist, err)
		}
	}
	if _, err := probeBild(context.Background(), Meta{Bild: "x"}); err == nil {
		t.Error("ohne Version angenommen")
	}
}

func TestVerweisStattDump(t *testing.T) {
	o := t.TempDir()
	schreibe(t, o, "geheim", "PGDMPgeheim")
	if err := os.Symlink(filepath.Join(o, "geheim"), filepath.Join(o, "dump.pgdump")); err != nil {
		t.Fatal(err)
	}
	if istDump(filepath.Join(o, "dump.pgdump")) == nil {
		t.Error("Verweis als Dump angenommen")
	}
}

func TestNamensgleichePods(t *testing.T) {
	pod := `{"metadata":{"name":"%","labels":{"app":"db"}},"spec":{"containers":[{"name":"db","image":"postgres:16"}]}}`
	q, err := podQuellen("web", []byte(`{"items":[`+strings.Replace(pod, "%", "a", 1)+","+strings.Replace(pod, "%", "b", 1)+`]}`))
	if len(q) != 0 || err == nil {
		t.Errorf("mehrdeutig: %v %v", q, err)
	}
}

func TestKontenNurFuerEigene(t *testing.T) {
	a, _ := testApp(t)
	t.Setenv("DUMPR_SSO_AUS", "1")
	h := a.wege()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://dumpr/sso/konten", nil))
	if w.Code == http.StatusOK {
		t.Error("Konten ohne Anmeldung offen")
	}
}

// Wer sein Konto verliert, während seine Anfrage noch hereintröpfelt, ändert nichts mehr.
func TestEntzugWaehrendDerAnfrage(t *testing.T) {
	a, _ := testApp(t)
	a.sso.TestKontoDazu(sso.Konto{Name: "alt", Hash: sso.PasswortHash("ein langes Passwort")})
	a.sso.TestKontoDazu(sso.Konto{Name: "bleibt", Hash: sso.PasswortHash("ein langes Passwort")})
	k, _ := a.sso.Konto("alt")
	an := httptest.NewRecorder()
	a.sso.LokalAnmelden(an, httptest.NewRequest("POST", "http://dumpr/", nil), k)
	lies, schreib := io.Pipe()
	r := httptest.NewRequest("POST", "http://dumpr/sso/konten", lies)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://dumpr")
	for _, c := range an.Result().Cookies() {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	fertig := make(chan struct{})
	go func() { a.wege().ServeHTTP(w, r); close(fertig) }()
	_, _ = schreib.Write([]byte("name=neu&passwort=noch-ein-passwort&"))
	a.sso.TestKontenLeeren()
	a.sso.TestKontoDazu(sso.Konto{Name: "bleibt", Hash: sso.PasswortHash("ein langes Passwort")})
	_, _ = schreib.Write([]byte("wiederholung=noch-ein-passwort"))
	_ = schreib.Close()
	<-fertig
	if _, da := a.sso.Konto("neu"); da || w.Code != http.StatusForbidden {
		t.Errorf("Konto trotz Entzug angelegt: %v, %d", da, w.Code)
	}
}
