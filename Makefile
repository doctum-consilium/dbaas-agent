# Les mêmes commandes en local et dans la CI.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@2026.2.2

GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0

# Ce que répondent /version et `dbaas-agent version`.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo inconnu)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)
IMAGE   ?= dbaas-agent:dev

.PHONY: check fmt vet lint test vuln build image teams demo up e2e down

# Tout ce que la CI vérifie hors cluster.
check: fmt vet lint test

# Échoue si un fichier n'est pas formaté.
fmt:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then echo "Fichiers à formater (gofmt -w) :"; echo "$$unformatted"; exit 1; fi

vet:
	go vet -tags e2e ./...

lint:
	go run $(STATICCHECK) -tags e2e ./...

# Tests unitaires, sur le faux cluster.
test:
	go test -race -count=1 -cover ./...

# Failles connues dans le code réellement appelé (dépendances et Go).
vuln:
	go run $(GOVULNCHECK) ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/dbaas-agent ./cmd/dbaas-agent

image:
	docker build -t $(IMAGE) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .

# Réécrit les teams.yaml des overlays à partir de leurs quotas et plafonds.
teams:
	go test ./deploy -run TestTeamNamespacesCarryQuotaAndLimitRange -update

# Scénario complet sans cluster.
demo:
	go run ./cmd/dbaas-agent demo

# Cluster k3d, CloudNativePG, stockage objet et service.
up:
	./scripts/demo-k3d.sh up

# Tests de bout en bout, après `make up`.
e2e:
	KUBECONFIG=$(CURDIR)/.kube/demo.yaml go test -tags e2e -count=1 -timeout 30m -v ./test/e2e/

down:
	./scripts/demo-k3d.sh down
