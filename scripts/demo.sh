#!/usr/bin/env bash
# Runs a three-company chain against a running API:
#   Indústria (MG) -> Distribuidora (SP) -> Varejo (RJ)
# The second sale uses smart split, so the distributor's credits from the
# first purchase reduce what is withheld.
set -euo pipefail

API=${API:-http://localhost:8080}
RUN=$(date +%s)
need() { command -v "$1" >/dev/null || { echo "precisa de $1" >&2; exit 1; }; }
need curl
need jq

post() { # path key json
  curl -fsS -X POST "$API$1" -H "Idempotency-Key: $RUN-$2" -H 'Content-Type: application/json' -d "$3"
}
company() { # key cnpj name uf ibge
  post /participants "$1" "{\"cnpj\":\"$2\",\"name\":\"$3\",\"uf\":\"$4\",\"municipio_ibge\":\"$5\"}" | jq -r .id
}

# CNPJs de exemplo (dígitos válidos). Mudam a cada execução para não colidir.
cnpj() { # 8-digit prefix -> valid CNPJ
  local base="$1$(printf '%04d' $((RUN % 10000)))" s d w
  for n in 12 13; do
    s=0; w=$((n - 7))
    for ((i = 0; i < n; i++)); do
      s=$((s + ${base:i:1} * w)); w=$((w - 1)); ((w < 2)) && w=9
    done
    d=$((11 - s % 11)); ((d >= 10)) && d=0
    base="$base$d"
  done
  echo "$base"
}

IND=$(company ind "$(cnpj 11111111)" "Indústria Mineira" MG 3106200)
DIST=$(company dist "$(cnpj 22222222)" "Distribuidora Paulista" SP 3550308)
VAR=$(company var "$(cnpj 33333333)" "Varejo Carioca" RJ 3304557)
post "/participants/$DIST/deposits" dep-dist '{"amount": 2000000}' >/dev/null
post "/participants/$VAR/deposits" dep-var '{"amount": 5000000}' >/dev/null

echo "== 1. Distribuidora compra R\$ 10.000 da Indústria (split simples)"
post /payments pay1 "{\"payer_id\":\"$DIST\",\"supplier_id\":\"$IND\",\"base\":1000000,\"profile\":\"ilustrativo-pleno\"}" | jq .split

echo "== 2. Varejo compra R\$ 15.000 da Distribuidora (split inteligente)"
post /payments pay2 "{\"payer_id\":\"$VAR\",\"supplier_id\":\"$DIST\",\"base\":1500000,\"mode\":\"smart\",\"profile\":\"ilustrativo-pleno\"}" | jq .split

echo "== Retry do pagamento 2 com a mesma chave (não cobra de novo)"
curl -fsS -o /dev/null -D - -X POST "$API/payments" -H "Idempotency-Key: $RUN-pay2" -H 'Content-Type: application/json' \
  -d "{\"payer_id\":\"$VAR\",\"supplier_id\":\"$DIST\",\"base\":1500000,\"mode\":\"smart\",\"profile\":\"ilustrativo-pleno\"}" | grep -i idempotent

echo "== Saldos"
for p in IND DIST VAR; do
  printf '%-5s ' "$p"; curl -fsS "$API/participants/${!p}/balances" | jq -c .
done

echo "== Conciliação"
curl -fsS "$API/reconciliation" | jq -c '{ok, entries, postings, asset_totals}'
