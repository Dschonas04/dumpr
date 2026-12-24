FROM golang:1.27.5-alpine AS bau
WORKDIR /quelle
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=entwicklung
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /dumpr .

FROM docker:29-cli AS docker
FROM registry.k8s.io/kubectl:v1.37.3 AS kubectl

# Debian, weil es den Client für den PBS nur dafür gibt (amd64)
FROM debian:trixie-slim
ADD --checksum=sha256:136673be77aba35dcce385b28737689ad64fd785a797e57897589aed08db6e45 https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg /usr/share/keyrings/proxmox.gpg
RUN chmod 644 /usr/share/keyrings/proxmox.gpg \
 && echo "deb [arch=amd64 signed-by=/usr/share/keyrings/proxmox.gpg] http://download.proxmox.com/debian/pbs-client trixie main" > /etc/apt/sources.list.d/proxmox.list \
 && apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata curl proxmox-backup-client-static \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -u 10001 -m dumpr && install -d -m 700 -o dumpr /daten
COPY --from=docker /usr/local/bin/docker /usr/local/bin/docker
COPY --from=kubectl /bin/kubectl /usr/local/bin/kubectl
COPY --from=bau /dumpr /usr/local/bin/dumpr
ENV TZ=Europe/Berlin DUMPR_DATEN=/daten
USER dumpr
EXPOSE 8470
VOLUME /daten
HEALTHCHECK --interval=30s --timeout=3s CMD curl -fsS -o /dev/null http://127.0.0.1:8470/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/dumpr"]
