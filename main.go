// Dumpr verwaltet Postgres-Dumps auf einem Proxmox Backup Server: findet die
// Datenbanken in Docker und Kubernetes, sichert nach Plan, prüft durch
// Einspielen, vergleicht, lädt herunter und spielt zurück. Gleiche Blöcke
// speichert der PBS nur einmal.
package main

import (
	"context"
	"embed"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Dschonas04/baukasten/sso"
	"github.com/Dschonas04/baukasten/web"
)

//go:embed web
var webDateien embed.FS

// version wird beim Bau gesetzt: -ldflags "-X main.version=v0.1.0".
var version = "entwicklung"

type App struct {
	sso        *sso.SSO
	v          web.Vorlagen
	stand      *Speicher
	pbs        *PBS
	arbeiter   Arbeiter
	arbeit     string // Ordner für Dumps auf dem Weg
	namespaces []string
	metrik     string // Kennwort für /metrics, leer schaltet es ab

	verwaltung sso.Sperre // Änderungen an Konten und Anmeldung nacheinander

	qmu     sync.Mutex
	quellen []Quelle
	qfehler error
	qzeit   time.Time
}

func neueApp(daten string) (*App, error) {
	a := &App{
		// Kein Notausgang: Ohne Anmeldung könnte jeder im Netz Datenbanken ersetzen.
		sso:        sso.NeuesSSO("Dumpr", filepath.Join(daten, "sso.json"), ""),
		v:          web.LadeVorlagen(webDateien, funktionen()),
		pbs:        &PBS{ns: web.Umgebung("DUMPR_NAMESPACE", "datenbanken"), cache: filepath.Join(daten, "meta")},
		arbeiter:   Arbeiter{wecken: make(chan struct{}, 1)},
		arbeit:     filepath.Join(daten, "arbeit"),
		namespaces: strings.Fields(web.Umgebung("DUMPR_K8S_NAMESPACES", "")),
		metrik:     web.Umgebung("DUMPR_METRIK_KENNWORT", ""),
	}
	for _, o := range []string{a.pbs.cache, a.arbeit} {
		if err := os.MkdirAll(o, 0o700); err != nil {
			return nil, err
		}
	}
	var err error
	a.stand, err = ladeSpeicher(daten)
	return a, err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := neueApp(web.Umgebung("DUMPR_DATEN", "./daten"))
	if err != nil {
		log.Fatal(err)
	}
	a.reste(ctx)
	fertig := make(chan struct{})
	go func() { a.arbeiten(ctx); close(fertig) }()
	go a.planen(ctx)

	adresse := ":" + web.Umgebung("DUMPR_PORT", "8470")
	srv := &http.Server{Addr: adresse, Handler: a.wege(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("Dumpr %s lauscht auf %s", version, adresse)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	ende, abbruch := context.WithTimeout(context.Background(), 8*time.Second)
	defer abbruch()
	_ = srv.Shutdown(ende)
	select { // der laufende Auftrag räumt seine Dateien und Container weg
	case <-fertig:
	case <-ende.Done():
	}
}

func (a *App) wege() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", web.Gesund)
	m.HandleFunc("GET /favicon.svg", web.Logo(webDateien))
	m.HandleFunc("GET /favicon.ico", web.Logo(webDateien))
	m.Handle("GET /statisch/", web.Statisch(webDateien))
	m.HandleFunc("GET /metrics", a.metriken)
	a.sso.Frei = []string{"/statisch/", "/healthz", "/metrics"}
	a.sso.Wege(m, a.einstellen)

	m.HandleFunc("GET /{$}", a.uebersicht)
	m.HandleFunc("GET /d/{name}", a.datenbank)
	m.HandleFunc("GET /d/{name}/vergleich", a.vergleich)
	m.HandleFunc("GET /d/{name}/{zeit}/laden", a.laden)
	m.HandleFunc("POST /sichern", a.formular(a.sichernStarten))
	m.HandleFunc("POST /d/{name}/{zeit}/pruefen", a.formular(a.pruefenStarten))
	m.HandleFunc("POST /d/{name}/{zeit}/schuetzen", a.formular(a.schuetzen))
	m.HandleFunc("POST /d/{name}/{zeit}/loeschen", a.formular(a.loeschen))
	m.HandleFunc("POST /d/{name}/{zeit}/zurueckspielen", a.formular(a.zurueckspielenStarten))
	m.HandleFunc("GET /plan", a.plan)
	m.HandleFunc("POST /plan", a.formular(a.planSpeichern))
	m.HandleFunc("GET /protokoll", a.protokoll)
	m.HandleFunc("GET /api/lage", a.lage)
	return web.Sicherheitskopf(web.NurAngemeldet(a.sso, m))
}

// einstellen schützt Konten und Anmeldung: nur eigene Konten, vor der
// Einrichtung nur mit dem Code aus dem Log. Die Anfrage wird zuerst ganz
// gelesen, geprüft wird unter der Sperre: Entzogene Rechte gelten sofort.
func (a *App) einstellen(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !web.InhaltZuerst(w, r) {
			return
		}
		a.verwaltung.FuehreAus(w, r, func(w http.ResponseWriter, r *http.Request) {
			n, ok := a.sso.Wer(r)
			eigenes := ok && strings.HasPrefix(n.Kennung, "konto:")
			if !eigenes && (a.sso.Geschuetzt() || !a.sso.EinrichtungErlaubt(w, r)) {
				http.Error(w, "Nur für eigene Konten von Dumpr", http.StatusForbidden)
				return
			}
			h(w, r)
		})
	}
}

func (a *App) formular(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if web.PruefeFormular(w, r) {
			h(w, r)
		}
	}
}

// alleQuellen merkt sich das Ergebnis eine halbe Minute.
func (a *App) alleQuellen(ctx context.Context) ([]Quelle, error) {
	a.qmu.Lock()
	defer a.qmu.Unlock()
	if time.Since(a.qzeit) > 30*time.Second {
		a.quellen, a.qfehler = findeQuellen(ctx, a.namespaces)
		a.qzeit = time.Now()
	}
	return a.quellen, a.qfehler
}
