package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Quelle ist eine laufende Postgres-Datenbank in Docker oder Kubernetes.
type Quelle struct {
	Name  string // docker-<container> oder k3s-<namespace>.<app>, zugleich Gruppe auf dem PBS
	Ort   string // „Docker“ oder „k3s“
	Bild  string
	davor []string // Befehl, der im Container ausführt
}

var (
	bildMuster = regexp.MustCompile(`(^|/)(postgres|pgvector)([:/@]|$)`)
	nameMuster = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,120}$`)
	hashEnde   = regexp.MustCompile(`(-[a-z0-9]{6,10})?-[a-z0-9]{5}$`)
)

// lauf führt ein Programm aus und gibt seine Ausgabe zurück, bei Fehlern mit
// dem Ende der Fehlerausgabe.
func lauf(ctx context.Context, name string, args ...string) ([]byte, error) {
	var aus, fehler bytes.Buffer
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = &aus, &fehler
	c.WaitDelay = 10 * time.Second
	if err := c.Run(); err != nil {
		return aus.Bytes(), befehlsFehler(name, err, fehler.String())
	}
	return aus.Bytes(), nil
}

func befehlsFehler(name string, err error, text string) error {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > 600 {
		text = "…" + string(r[len(r)-600:])
	}
	if text == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %s", name, text)
}

// imContainer baut den Aufruf eines Programms im Container der Quelle.
func (q Quelle) imContainer(ctx context.Context, args ...string) *exec.Cmd {
	alle := append(append([]string{}, q.davor[1:]...), args...)
	c := exec.CommandContext(ctx, q.davor[0], alle...)
	c.WaitDelay = 10 * time.Second // nach einem Abbruch nicht ewig auf offene Leitungen warten
	return c
}

// findeQuellen fragt Docker und, wenn Namespaces angegeben sind, Kubernetes.
// Fällt eines aus, kommen die übrigen Quellen trotzdem zurück, dazu der Fehler.
func findeQuellen(ctx context.Context, namespaces []string) ([]Quelle, error) {
	var alle []Quelle
	var fehler []error
	aus, err := lauf(ctx, "docker", "ps", "--filter", "status=running", "--format", `{{.Names}} {{.Image}} {{.Label "dumpr.probe"}}`)
	if err != nil {
		fehler = append(fehler, err)
	}
	for _, z := range strings.Split(string(aus), "\n") {
		f := strings.Fields(z)
		if len(f) != 2 || !bildMuster.MatchString(f[1]) || !nameMuster.MatchString(f[0]) {
			continue // drei Felder: ein Probe-Container von Dumpr selbst
		}
		alle = append(alle, Quelle{Name: "docker-" + f[0], Ort: "Docker", Bild: f[1], davor: []string{"docker", "exec", "-i", f[0]}})
	}
	for _, ns := range namespaces {
		aus, err := lauf(ctx, "kubectl", "-n", ns, "get", "pods", "--field-selector=status.phase=Running", "-o", "json")
		if err != nil {
			fehler = append(fehler, err)
			continue
		}
		q, err := podQuellen(ns, aus)
		if err != nil {
			fehler = append(fehler, err)
		}
		alle = append(alle, q...)
	}
	sort.Slice(alle, func(i, j int) bool { return alle[i].Name < alle[j].Name })
	return alle, errors.Join(fehler...)
}

func podQuellen(ns string, roh []byte) ([]Quelle, error) {
	var liste struct {
		Items []struct {
			Metadata struct {
				Name              string
				Labels            map[string]string
				DeletionTimestamp *string
			}
			Spec struct {
				Containers []struct{ Name, Image string }
			}
		}
	}
	if err := json.Unmarshal(roh, &liste); err != nil {
		return nil, fmt.Errorf("kubectl: %w", err)
	}
	var alle []Quelle
	anzahl := map[string]int{}
	for _, p := range liste.Items {
		if p.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Spec.Containers {
			if !bildMuster.MatchString(c.Image) {
				continue
			}
			name := p.Metadata.Labels["app"]
			if name == "" {
				name = hashEnde.ReplaceAllString(p.Metadata.Name, "")
			}
			name = "k3s-" + ns + "." + name // Namespaces enthalten keinen Punkt
			if !nameMuster.MatchString(name) {
				continue
			}
			anzahl[name]++
			alle = append(alle, Quelle{Name: name, Ort: "k3s", Bild: c.Image,
				davor: []string{"kubectl", "-n", ns, "exec", "-i", p.Metadata.Name, "-c", c.Name, "--"}})
			break
		}
	}
	// Tragen zwei Pods denselben Namen, ist unklar, welche Datenbank gemeint ist.
	var fehler []error
	eindeutig := alle[:0]
	for _, q := range alle {
		if anzahl[q.Name] == 1 {
			eindeutig = append(eindeutig, q)
		} else if anzahl[q.Name] > 1 {
			fehler = append(fehler, fmt.Errorf("%s gibt es mehrfach und wird nicht gesichert", q.Name))
			anzahl[q.Name] = 0
		}
	}
	return eindeutig, errors.Join(fehler...)
}
