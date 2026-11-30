# Image go-loom (DEP-03) : binaire compilé sans cgo, puis image d'exécution minimale.
# Binaire déjà compilé sur l'hôte (même commande que l'étape build, sortie dist/go-loom) :
#   docker build --build-context build=dist -t go-loom:local .
FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /go-loom ./cmd/go-loom

FROM alpine:3.22
# Outils appelés dans le conteneur : bash (run_shell), git (plugins). llama-server reste
# sur l'hôte (DEP-04). Utilisateur sans privilège ; racine de données /data (CFG-05).
RUN apk add --no-cache bash git \
    && adduser -D -u 10001 loom \
    && mkdir -p /data/config /data/models /data/var \
    && chown -R loom:loom /data
COPY --from=build /go-loom /usr/local/bin/go-loom
USER loom
WORKDIR /data
EXPOSE 8000
ENTRYPOINT ["go-loom"]
