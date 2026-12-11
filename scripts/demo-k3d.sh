#!/usr/bin/env bash
# Démo complète sur un cluster k3d jetable.
#   ./scripts/demo-k3d.sh up     crée le cluster, installe CloudNativePG, déploie le service
#   ./scripts/demo-k3d.sh down   supprime le cluster
#
# Le script n'écrit jamais dans votre ~/.kube/config : il range l'accès au
# cluster de démo dans .kube/demo.yaml, et toutes les commandes l'utilisent.
set -euo pipefail

CLUSTER="${CLUSTER:-dbaas-demo}"
PORT="${PORT:-18081}"
IMAGE="dbaas-agent:dev"
TOOL="${CONTAINER_TOOL:-docker}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
export KUBECONFIG="$ROOT/.kube/demo.yaml"
PIDFILE="$ROOT/.kube/port-forward.pid"
OPERATOR_DIR="$ROOT/deploy/kustomize/overlays/production-example/cnpg-operator"
# Le groupe de nœuds où tournent le service, l'opérateur et les bases.
NODE_LABEL="node-pool=apps-b"

# CloudNativePG : version épinglée, manifeste vérifié par son empreinte.
CNPG_VERSION="1.30.2"
CNPG_SHA256="ea4cc355b394e10661d30c6b409cefb19029dd973bccb76b1ed8c789985bc68c"
CNPG_URL="https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_VERSION}/cnpg-${CNPG_VERSION}.yaml"

random_hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }

# Garde : ce script ne parle qu'au cluster de démo. Si le kubeconfig de démo
# désigne autre chose, il s'arrête avant la première commande kubectl.
assert_demo_cluster() {
  local context
  context="$(kubectl config current-context 2>/dev/null || true)"
  if [[ "$context" != "k3d-${CLUSTER}" ]]; then
    echo "Refus : le contexte kubectl est « ${context} », attendu « k3d-${CLUSTER} »." >&2
    exit 1
  fi
}

# L'opérateur est installé comme en production : manifeste épinglé et
# vérifié, puis le patch de overlays/production-example/cnpg-operator
# (nœud choisi, priorité basse, ressources bornées).
install_cnpg() {
  local manifest="$ROOT/.kube/cnpg-${CNPG_VERSION}.yaml"
  if [[ ! -f "$manifest" ]]; then
    curl -fsSL -o "$manifest" "$CNPG_URL"
  fi
  echo "${CNPG_SHA256}  ${manifest}" | sha256sum --check --quiet
  cp "$manifest" "$OPERATOR_DIR/cnpg-${CNPG_VERSION}.yaml"
  # --server-side : les CRD de l'opérateur dépassent la taille d'une annotation.
  kubectl apply --server-side -k "$OPERATOR_DIR" >/dev/null
  kubectl -n cnpg-system rollout status deployment/cnpg-controller-manager --timeout=300s
}

# Identifiants du stockage objet : tirés au hasard à chaque création, jamais
# affichés, jamais écrits sur le disque. Ils vont dans deux Secrets : un
# pour le stockage objet, un par équipe pour l'opérateur CloudNativePG.
create_credentials() {
  if kubectl -n objectstore get secret objectstore-credentials >/dev/null 2>&1; then
    return
  fi
  local access secret
  access="demo$(random_hex 6)"
  secret="$(random_hex 24)"
  kubectl -n objectstore create secret generic objectstore-credentials \
    --from-literal=ROOT_ACCESS_KEY="$access" --from-literal=ROOT_SECRET_KEY="$secret" >/dev/null
  for ns in team-paiement team-data; do
    kubectl -n "$ns" create secret generic backup-credentials \
      --from-literal=ACCESS_KEY_ID="$access" --from-literal=ACCESS_SECRET_KEY="$secret" >/dev/null
  done
}

stop_forward() {
  if [[ -f "$PIDFILE" ]]; then
    kill "$(cat "$PIDFILE")" 2>/dev/null || true
    rm -f "$PIDFILE"
  fi
}

start_forward() {
  stop_forward
  nohup kubectl -n dbaas-agent port-forward svc/dbaas-agent "${PORT}:8080" --address 127.0.0.1 \
    >"$ROOT/.kube/port-forward.log" 2>&1 &
  echo $! >"$PIDFILE"
  for _ in $(seq 1 30); do
    if curl -fsS "http://localhost:${PORT}/healthz" >/dev/null 2>&1; then return; fi
    sleep 1
  done
  echo "Le service ne répond pas sur le port ${PORT}. Voir .kube/port-forward.log" >&2
  exit 1
}

up() {
  mkdir -p "$ROOT/.kube"
  if ! k3d cluster list "$CLUSTER" >/dev/null 2>&1; then
    k3d cluster create "$CLUSTER" --wait \
      --kubeconfig-update-default=false \
      --k3s-arg "--disable=traefik@server:0"
  fi
  k3d kubeconfig get "$CLUSTER" >"$KUBECONFIG"
  chmod 600 "$KUBECONFIG"
  assert_demo_cluster
  kubectl label node --all "$NODE_LABEL" --overwrite >/dev/null

  install_cnpg

  "$TOOL" build -t "$IMAGE" \
    --build-arg VERSION="$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)" \
    --build-arg COMMIT="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo inconnu)" \
    --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    "$ROOT"
  k3d image import "$IMAGE" -c "$CLUSTER" >/dev/null

  # Les namespaces d'abord : les Secrets du stockage objet doivent exister
  # avant le pod qui les lit.
  kubectl apply -f "$ROOT/deploy/kustomize/overlays/k3d/teams.yaml" >/dev/null
  kubectl create namespace objectstore --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  create_credentials
  kubectl apply -k "$ROOT/deploy/kustomize/overlays/k3d" >/dev/null
  kubectl -n objectstore rollout status deployment/objectstore --timeout=180s
  kubectl -n dbaas-agent rollout restart deployment/dbaas-agent >/dev/null
  kubectl -n dbaas-agent rollout status deployment/dbaas-agent --timeout=180s

  start_forward

  cat <<MSG

Cluster prêt. Le service répond sur http://localhost:${PORT}
  curl -s http://localhost:${PORT}/healthz
  go run ./cmd/dbaas-agent ask "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"
Pour utiliser kubectl sur ce cluster, sans toucher à votre configuration :
  export KUBECONFIG=$KUBECONFIG
Le scénario complet est dans DEMO.md. Pour tout supprimer :
  ./scripts/demo-k3d.sh down
MSG
}

down() {
  stop_forward
  k3d cluster delete "$CLUSTER"
  rm -f "$KUBECONFIG" "$ROOT/.kube/port-forward.log" "$OPERATOR_DIR/cnpg-${CNPG_VERSION}.yaml"
}

case "${1:-up}" in
  up) up ;;
  down) down ;;
  forward) assert_demo_cluster; start_forward ;;
  *) echo "usage : $0 [up|down|forward]" >&2; exit 2 ;;
esac
