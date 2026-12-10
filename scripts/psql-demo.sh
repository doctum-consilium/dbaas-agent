#!/usr/bin/env bash
# Ouvre une vraie session PostgreSQL avec les identifiants d'un Secret,
# sans jamais les afficher ni les sortir du cluster.
#
#   ./scripts/psql-demo.sh ÉQUIPE INSTANCE SECRET BASE "REQUÊTE SQL"
#   ./scripts/psql-demo.sh paiement paiement-db paiement-db-user-app-6ef405 paiement "select current_user"
#
# Le script lance un pod dans le namespace de l'équipe. Le pod reçoit
# l'hôte, l'utilisateur et le mot de passe par `secretKeyRef` : c'est
# Kubernetes qui les lui donne, exactement comme à une application.
set -euo pipefail

if [[ $# -ne 5 ]]; then
  echo "usage : $0 ÉQUIPE INSTANCE SECRET BASE \"REQUÊTE SQL\"" >&2
  exit 2
fi
team="$1" instance="$2" secret="$3" database="$4" sql="$5"
ns="team-${team}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.kube/demo.yaml}"

# La même image que l'instance : elle contient psql.
image="$(kubectl -n "$ns" get cluster "$instance" -o jsonpath='{.status.image}')"
pod="psql-$(date +%s)"

kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${pod}
  namespace: ${ns}
spec:
  restartPolicy: Never
  containers:
    - name: psql
      image: ${image}
      command: ["sh", "-c", "exec psql -v ON_ERROR_STOP=1 -At -c \"\$SQL\""]
      env:
        - { name: PGHOST,     valueFrom: { secretKeyRef: { name: ${secret}, key: host } } }
        - { name: PGPORT,     valueFrom: { secretKeyRef: { name: ${secret}, key: port } } }
        - { name: PGUSER,     valueFrom: { secretKeyRef: { name: ${secret}, key: username } } }
        - { name: PGPASSWORD, valueFrom: { secretKeyRef: { name: ${secret}, key: password } } }
        - { name: PGDATABASE, value: "${database}" }
        - { name: PGSSLMODE,  value: require }
        - { name: PGCONNECT_TIMEOUT, value: "10" }
        - name: SQL
          value: |-
            ${sql}
YAML

cleanup() { kubectl -n "$ns" delete pod "$pod" --wait=false >/dev/null 2>&1 || true; }
trap cleanup EXIT

for _ in $(seq 1 60); do
  phase="$(kubectl -n "$ns" get pod "$pod" -o jsonpath='{.status.phase}')"
  if [[ "$phase" == "Succeeded" || "$phase" == "Failed" ]]; then break; fi
  sleep 1
done
kubectl -n "$ns" logs "$pod"
[[ "$phase" == "Succeeded" ]]
