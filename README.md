<p align="center"><img src="docs/logo.svg" width="76" alt=""></p>
<h1 align="center">Dumpr</h1>
<p align="center">Verwaltung für Postgres-Dumps auf einem Proxmox Backup Server (PBS), geschrieben in Go.</p>

<p align="center">

[![prüfen](https://github.com/Dschonas04/dumpr/actions/workflows/pruefen.yml/badge.svg)](https://github.com/Dschonas04/dumpr/actions/workflows/pruefen.yml)
[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8)](https://go.dev)
[![Lizenz: MIT](https://img.shields.io/badge/Lizenz-MIT-blue.svg)](LICENSE)

</p>

![Übersicht mit vier Datenbanken, letzter Sicherung und Prüfergebnis](docs/uebersicht.png)

Dumpr findet laufende Postgres-Container in Docker und Kubernetes, sichert sie nach Plan und legt die Dumps auf dem PBS ab. Der PBS zerlegt sie in Blöcke und speichert gleiche Blöcke nur einmal. Dumpr zeigt je Sicherung, wie viel wirklich neu dazukam.

- Dump mit dem `pg_dump` aus dem jeweiligen Container, die Version passt damit zum Server
- Zeilenzahl jeder Tabelle aus demselben Datenbankstand wie der Dump
- Prüfen: Dump in einen Wegwerf-Container ohne Netz einspielen und alle Zeilen nachzählen, auf Wunsch nach jedem Lauf reihum
- Vergleichen: welche Tabellen zwischen zwei Ständen gewachsen, geschrumpft oder verschwunden sind
- Herunterladen, vor dem Ausdünnen schützen, löschen
- Zurückspielen in die laufende Datenbank: vorher eine frische Sicherung, dann alles in einer Transaktion
- `/metrics` für Prometheus
- Anmeldung mit eigenen Konten oder per OpenID Connect (etwa Keycloak)

![Sicherungen einer Datenbank mit Größe, neu gespeicherter Menge und Zeilenzahl](docs/datenbank.png)

## Start

```sh
git clone https://github.com/Dschonas04/dumpr.git
cd dumpr
```

Die `.env` neben `docker-compose.yml`:

| Variable | Bedeutung |
|---|---|
| `PBS_REPOSITORY` | etwa `dumpr@pbs!app@192.0.2.10:Backup` |
| `PBS_PASSWORD` | Geheimnis des Tokens |
| `PBS_FINGERPRINT` | nur bei einem Zertifikat, dem das System nicht vertraut |
| `DUMPR_NAMESPACE` | Namespace auf dem PBS, Vorgabe `datenbanken`; muss schon bestehen |
| `DUMPR_K8S_NAMESPACES` | Kubernetes-Namespaces, durch Leerzeichen getrennt; leer: nur Docker |
| `KUBECONFIG` | Pfad der eingehängten Datei, Rechte siehe `k8s.yaml` |
| `DUMPR_METRIK_KENNWORT` | Bearer-Kennwort für `/metrics`; leer schaltet es ab |
| `DOCKER_GRUPPE` | Gruppe von `/var/run/docker.sock` (`stat -c %g`) |

Benutzer und Token auf dem PBS brauchen die Rolle `DatastorePowerUser` auf `/datastore/<Name>/datenbanken`. `docker compose up -d` holt das Image `ghcr.io/dschonas04/dumpr` und startet Dumpr auf Port 8470. Mit `--build` entsteht es aus dem Quelltext. Der Link zum Einrichten des ersten Kontos steht im Log (`docker compose logs dumpr`).

## Grenzen

- Der Zugriff auf den Docker-Socket gibt Dumpr volle Rechte auf dem Host, und jedes Konto darf jede Datenbank ersetzen. Dumpr gehört nicht ins Internet.
- Ausdünnen erledigt ein Prune-Job auf dem PBS.
- Beim Zurückspielen bleiben Tabellen stehen, die es im alten Stand noch nicht gab.
- Rollen und Rechte außerhalb der Datenbank (`pg_dumpall --globals-only`) sind nicht dabei.
- Nur amd64, für andere Prozessoren gibt es kein Paket des PBS-Clients.

## Lizenz

MIT
