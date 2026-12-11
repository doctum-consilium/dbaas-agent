# Construction : binaire statique, dépendances figées par go.sum.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
# Version, commit et date : ce que répondent /version et `dbaas-agent version`.
ARG VERSION=dev
ARG COMMIT=inconnu
ARG DATE=inconnue
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /out/dbaas-agent ./cmd/dbaas-agent

# Exécution : image « distroless » (ni shell, ni gestionnaire de paquets),
# utilisateur non root, un seul fichier.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/dbaas-agent /dbaas-agent
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/dbaas-agent"]
CMD ["serve", "--transport", "http"]
