package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Stand ist alles, was Dumpr sich selbst merkt. Die Sicherungen stehen nicht
// hier: Die Liste kommt immer vom PBS.
type Stand struct {
	Tage         [7]bool                `json:"tage"` // 0 = Sonntag wie time.Weekday
	Uhrzeit      string                 `json:"uhrzeit"`
	ProbeNachher bool                   `json:"probeNachher"`
	Aus          map[string]bool        `json:"aus"` // Datenbanken, die nicht gesichert werden
	LetzterPlan  time.Time              `json:"letzterPlan"`
	PlanOK       bool                   `json:"planOK"`
	Letzte       map[string]time.Time   `json:"letzte"`   // letzte gelungene Sicherung je Datenbank
	Proben       map[string]Probe       `json:"proben"`   // je Sicherung (ID)
	Speicher     map[string]Uebertragen `json:"speicher"` // je Sicherung (ID)
	Summe        Uebertragen            `json:"summe"`    // über alle jemals abgelegten Dumps
	Protokoll    []Eintrag              `json:"protokoll"`
}

// Probe ist das Ergebnis eines Einspielens in einen Wegwerf-Container.
type Probe struct {
	Zeit time.Time `json:"zeit"`
	OK   bool      `json:"ok"`
	Text string    `json:"text"`
}

// Eintrag ist ein erledigter Auftrag.
type Eintrag struct {
	Zeit  time.Time `json:"zeit"`
	Art   string    `json:"art"`
	Name  string    `json:"name"`
	OK    bool      `json:"ok"`
	Text  string    `json:"text"`
	Dauer float64   `json:"dauer"`
	Wer   string    `json:"wer"`
}

type Speicher struct {
	mu    sync.Mutex
	datei string
	s     Stand
}

func ladeSpeicher(ordner string) (*Speicher, error) {
	sp := &Speicher{datei: filepath.Join(ordner, "stand.json")}
	sp.s = Stand{Uhrzeit: "12:30", ProbeNachher: true, PlanOK: true, LetzterPlan: time.Now()}
	sp.s.Tage[time.Monday], sp.s.Tage[time.Thursday] = true, true
	roh, err := os.ReadFile(sp.datei)
	if err == nil {
		err = json.Unmarshal(roh, &sp.s)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if sp.s.Aus == nil {
		sp.s.Aus = map[string]bool{}
	}
	if sp.s.Letzte == nil {
		sp.s.Letzte = map[string]time.Time{}
	}
	if sp.s.Proben == nil {
		sp.s.Proben = map[string]Probe{}
	}
	if sp.s.Speicher == nil {
		sp.s.Speicher = map[string]Uebertragen{}
	}
	if err != nil {
		return nil, err
	}
	return sp, sp.Aendern(func(*Stand) {})
}

// Aendern ändert den Stand und schreibt ihn atomar.
func (sp *Speicher) Aendern(f func(*Stand)) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	f(&sp.s)
	roh, err := json.MarshalIndent(sp.s, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(sp.datei+".neu", roh, 0o600); err != nil {
		return err
	}
	return os.Rename(sp.datei+".neu", sp.datei)
}

// Lesen gibt eine eigene Kopie zurück.
func (sp *Speicher) Lesen() (s Stand) {
	sp.mu.Lock()
	roh, _ := json.Marshal(sp.s)
	sp.mu.Unlock()
	_ = json.Unmarshal(roh, &s)
	return
}

// faellig ist der letzte Termin des Plans vor jetzt, Nullzeit ohne Plan.
func (s Stand) faellig(jetzt time.Time) time.Time {
	return s.termin(jetzt, 0, -1)
}

// naechster ist der nächste Termin nach jetzt.
func (s Stand) naechster(jetzt time.Time) time.Time {
	return s.termin(jetzt, 0, 1)
}

func (s Stand) termin(jetzt time.Time, ab, schritt int) time.Time {
	u, err := time.Parse("15:04", s.Uhrzeit)
	if err != nil {
		return time.Time{}
	}
	for i := ab; i <= 7; i++ {
		t := time.Date(jetzt.Year(), jetzt.Month(), jetzt.Day()+i*schritt, u.Hour(), u.Minute(), 0, 0, jetzt.Location())
		if s.Tage[t.Weekday()] && (schritt < 0) != t.After(jetzt) {
			return t
		}
	}
	return time.Time{}
}
