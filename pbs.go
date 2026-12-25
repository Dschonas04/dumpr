package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const pbsClient = "proxmox-backup-client"

// PBS spricht mit dem Proxmox Backup Server über dessen Client. Anmeldung und
// Ziel stehen in PBS_REPOSITORY und PBS_PASSWORD bzw. PBS_PASSWORD_FILE.
// Der Server zerlegt die Dumps in Blöcke und speichert gleiche nur einmal.
type PBS struct {
	ns    string
	cache string // Ordner für schon geholte Beschreibungen

	mu     sync.Mutex
	liste  []Sicherung
	geholt time.Time
}

// Sicherung ist ein Dump auf dem PBS.
type Sicherung struct {
	Name       string
	Zeit       time.Time
	Groesse    int64
	Geschuetzt bool
	Meta       Meta
}

// Meta liegt neben jedem Dump auf dem PBS. Die Zeilen stammen aus demselben
// Datenbankstand wie der Dump, eine Prüfung muss sie genau wiederfinden.
type Meta struct {
	Datenbank string           `json:"datenbank"`
	Benutzer  string           `json:"benutzer"`
	Bild      string           `json:"bild"`
	Version   int              `json:"version"`
	Grund     string           `json:"grund"`
	Dauer     float64          `json:"dauer"`
	Tabellen  map[string]int64 `json:"tabellen"`
}

func (m Meta) Zeilen() (n int64) {
	for _, z := range m.Tabellen {
		n += z
	}
	return
}

// ID ist der Pfad auf dem PBS, etwa host/docker-x/2026-12-25T11:30:00Z.
func (s Sicherung) ID() string {
	return "host/" + s.Name + "/" + s.Zeit.UTC().Format("2006-01-02T15:04:05Z")
}

// Schluessel steht in Adressen: Sekunden seit 1970.
func (s Sicherung) Schluessel() string { return strconv.FormatInt(s.Zeit.Unix(), 10) }

func (p *PBS) ruf(ctx context.Context, args ...string) ([]byte, error) {
	return lauf(ctx, pbsClient, append(args, "--ns", p.ns)...)
}

func (p *PBS) veraltet() {
	p.mu.Lock()
	p.geholt = time.Time{}
	p.mu.Unlock()
}

// Sicherungen gibt alle Dumps zurück, neueste zuerst. Das Ergebnis gilt eine
// Minute, eigene Änderungen verwerfen es sofort.
func (p *PBS) Sicherungen(ctx context.Context) ([]Sicherung, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.geholt) < time.Minute {
		return p.liste, nil
	}
	aus, err := p.ruf(ctx, "snapshot", "list", "--output-format", "json")
	if err != nil {
		return nil, err
	}
	liste, err := leseListe(aus)
	if err != nil {
		return nil, err
	}
	for i := range liste {
		liste[i].Meta = p.meta(ctx, liste[i])
	}
	p.liste, p.geholt = liste, time.Now()
	return liste, nil
}

func leseListe(roh []byte) ([]Sicherung, error) {
	var l []struct {
		ID        string `json:"backup-id"`
		Zeit      int64  `json:"backup-time"`
		Art       string `json:"backup-type"`
		Protected bool   `json:"protected"`
		Files     []struct {
			Filename string `json:"filename"`
			Size     int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(roh, &l); err != nil {
		return nil, fmt.Errorf("Liste vom PBS: %w", err)
	}
	var alle []Sicherung
	for _, e := range l {
		s := Sicherung{Name: e.ID, Zeit: time.Unix(e.Zeit, 0), Geschuetzt: e.Protected}
		dump, meta := false, false
		for _, f := range e.Files {
			switch f.Filename {
			case "dump.pxar.didx":
				dump, s.Groesse = true, f.Size
			case "meta.conf.blob":
				meta = true
			}
		}
		// Unfertige und fremde Einträge zeigt Dumpr nicht.
		if e.Art == "host" && dump && meta && nameMuster.MatchString(e.ID) {
			alle = append(alle, s)
		}
	}
	sort.Slice(alle, func(i, j int) bool { return alle[i].Zeit.After(alle[j].Zeit) })
	return alle, nil
}

func (p *PBS) metaDatei(s Sicherung) string {
	return filepath.Join(p.cache, s.Name+"_"+s.Schluessel()+".json")
}

func (p *PBS) meta(ctx context.Context, s Sicherung) (m Meta) {
	roh, err := os.ReadFile(p.metaDatei(s))
	if err != nil {
		if roh, err = p.ruf(ctx, "restore", s.ID(), "meta.conf", "-"); err != nil {
			return
		}
		if json.Unmarshal(roh, &m) == nil {
			_ = os.WriteFile(p.metaDatei(s), roh, 0o600)
		}
		return
	}
	_ = json.Unmarshal(roh, &m)
	return
}

// Suche findet eine Sicherung nach Name und Schlüssel aus der Adresse. Nur was
// der PBS selbst aufzählt, wird je an den Client weitergegeben.
func (p *PBS) Suche(ctx context.Context, name, schluessel string) (Sicherung, error) {
	liste, err := p.Sicherungen(ctx)
	if err != nil {
		return Sicherung{}, err
	}
	for _, s := range liste {
		if s.Name == name && s.Schluessel() == schluessel {
			return s, nil
		}
	}
	return Sicherung{}, errNichtDa
}

var errNichtDa = errors.New("Diese Sicherung gibt es auf dem PBS nicht mehr")

// Uebertragen: wie viel der PBS wirklich neu speichern musste.
type Uebertragen struct {
	Inhalt  int64 `json:"inhalt"`
	Neu     int64 `json:"neu"`
	Gepackt int64 `json:"gepackt"`
}

// Ablegen schickt den Ordner mit dump.pgdump und die Beschreibung zum PBS.
func (p *PBS) Ablegen(ctx context.Context, name, ordner, metaDatei string) (Uebertragen, error) {
	c := exec.CommandContext(ctx, pbsClient, "backup", "dump.pxar:"+ordner, "meta.conf:"+metaDatei,
		"--backup-id", name, "--backup-type", "host", "--ns", p.ns)
	aus, err := c.CombinedOutput()
	p.veraltet()
	if err != nil {
		return Uebertragen{}, befehlsFehler(pbsClient, err, string(aus))
	}
	return leseUebertragen(string(aus)), nil
}

var uebertragenMuster = regexp.MustCompile(`dump\.pxar: had to backup ([\d.]+ \w+) of ([\d.]+ \w+) \(compressed ([\d.]+ \w+)\)`)

func leseUebertragen(text string) (u Uebertragen) {
	if m := uebertragenMuster.FindStringSubmatch(text); m != nil {
		u = Uebertragen{Neu: leseGroesse(m[1]), Inhalt: leseGroesse(m[2]), Gepackt: leseGroesse(m[3])}
	}
	return
}

func leseGroesse(s string) int64 {
	z, einheit, _ := strings.Cut(s, " ")
	f, _ := strconv.ParseFloat(z, 64)
	mal := map[string]float64{"B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}[einheit]
	return int64(f * mal)
}

// Holen legt den Dump in einem neuen Unterordner von arbeit ab.
func (p *PBS) Holen(ctx context.Context, s Sicherung, arbeit string) (datei string, weg func(), err error) {
	if err = platzPruefen(arbeit, s.Groesse); err != nil {
		return
	}
	ordner, err := os.MkdirTemp(arbeit, "holen-")
	if err != nil {
		return
	}
	weg = func() { _ = os.RemoveAll(ordner) }
	if _, err = p.ruf(ctx, "restore", s.ID(), "dump.pxar", ordner, "--allow-existing-dirs", "true"); err != nil {
		weg()
		return
	}
	datei = filepath.Join(ordner, "dump.pgdump")
	if err = istDump(datei); err != nil {
		weg()
		return
	}
	return datei, weg, nil
}

func (p *PBS) Loeschen(ctx context.Context, s Sicherung) error {
	_, err := p.ruf(ctx, "snapshot", "forget", s.ID())
	p.veraltet()
	if err == nil {
		_ = os.Remove(p.metaDatei(s))
	}
	return err
}

func (p *PBS) Schuetzen(ctx context.Context, s Sicherung, an bool) error {
	_, err := p.ruf(ctx, "snapshot", "protected", "update", s.ID(), strconv.FormatBool(an))
	p.veraltet()
	return err
}
