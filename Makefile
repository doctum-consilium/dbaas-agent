# Les mêmes commandes en local et dans la CI.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@2026.2.2

.PHONY: check fmt vet lint test build demo up e2e down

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

build:
	CGO_ENABLED=0 go build -trimpath -o bin/dbaas-agent ./cmd/dbaas-agent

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
