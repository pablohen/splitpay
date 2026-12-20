# splitpay

[![ci](https://github.com/pablohen/splitpay/actions/workflows/ci.yml/badge.svg)](https://github.com/pablohen/splitpay/actions/workflows/ci.yml)

Simulador de **split payment de CBS/IBS** da reforma tributária brasileira, em Go puro (stdlib `net/http` + Postgres via `pgx`, sem framework).

No split payment, o próprio pagamento já separa o imposto: quando uma empresa paga outra, o PSP manda a CBS para a União e o IBS para o estado e o município de destino, e só o resto chega ao fornecedor. Em 2027 isso começa de forma facultativa e gradual nas operações entre empresas. Este projeto modela esse fluxo sobre um **ledger de partidas dobradas**.

> **Aviso:** é um modelo didático, não uma ferramenta fiscal. As alíquotas vêm de perfis nomeados (`teste-2026` usa os 0,9% / 0,1% do ano de teste; `ilustrativo-pleno` usa números redondos e **não oficiais**), e várias regras reais (regimes específicos, reduções, Simples Nacional, apuração assistida) ficaram de fora de propósito.

## O que ele faz

- **Split simples:** retém todo o imposto da operação.
- **Split inteligente:** retém o imposto menos os créditos que o fornecedor já tem. Os créditos usados voltam para ele como dinheiro.
- **Créditos:** quem compra ganha crédito de CBS/IBS por todo o imposto da compra, que fica extinto no pagamento. O crédito é um ativo separado do dinheiro (`CRED_CBS`, `CRED_IBS`) e nunca se compensa com BRL.
- **Destino:** o IBS vai para a UF e o município de quem compra.

Uma cadeia Indústria (MG) → Distribuidora (SP) → Varejo (RJ), saída real de `scripts/demo.sh`:

```text
== 2. Varejo compra R$ 15.000 da Distribuidora (split inteligente)
  "total": 1897500,          # R$ 18.975 = 15.000 + CBS 1.350 + IBS 1.500 + 1.125
  "cbs_credit_used": 90000,  # créditos que a distribuidora ganhou na compra 1
  "ibs_credit_used": 175000,
  "withheld_cbs": 45000,     # só a diferença vai para o governo
  "to_supplier": 1765000     # base + créditos usados
== Conciliação
{"ok":true,"entries":4,"postings":26,"asset_totals":{"BRL":0,"CRED_CBS":0,"CRED_IBS":0}}
```

Somando a cadeia inteira, o governo recebe exatamente o imposto sobre a venda final. Isso é a não cumulatividade, e há um teste que verifica (`TestSmartSplitAlongChain`).

## Decisões de engenharia

| Problema | Como foi resolvido |
|---|---|
| Arredondamento | Valores em centavos (`int64`) e alíquotas em partes por milhão. Nenhum float. Cada tributo é arredondado uma vez (half up), e a repartição do crédito entre UF e município usa *largest remainder*, então as partes somam sempre o total. |
| Dinheiro que some ou aparece | Ledger de partidas dobradas: cada lançamento soma zero **por ativo**. O código checa, e um *constraint trigger* `DEFERRABLE` no Postgres checa de novo no commit. `postings` e `entries` são append-only (trigger bloqueia UPDATE e DELETE). |
| Saldo negativo | `CHECK (allow_negative OR balance >= 0)` no banco, além da checagem no código, que dá um erro legível. |
| Corrida entre pagamentos | Contas travadas com `SELECT … FOR UPDATE` **ordenado por ID** numa única query, então não há deadlock. Os créditos lidos são os créditos gastos. Um teste dispara 30 compras concorrentes contra um fornecedor com crédito para 10 e verifica que o crédito nunca é gasto duas vezes. |
| Contas quentes | Contas do governo e do sistema são tocadas por todo pagamento. Travar a linha delas serializaria tudo, então elas não guardam saldo corrente: o saldo é `SUM(postings)`. |
| Retry do cliente | `Idempotency-Key` obrigatório nos POST. A chave é gravada **na mesma transação** do pagamento: uma requisição concorrente com a mesma chave espera no índice único e recebe a resposta guardada (`Idempotent-Replayed: true`). A mesma chave com outro corpo dá 422. Erros de negócio (4xx) também são guardados, e o trabalho roda num *savepoint* para desfazer só ele. |
| Deadlock e serialização | `WithTx` repete a transação em `40001`/`40P01`. |
| Gargalos | OpenTelemetry de ponta a ponta e teste de carga com k6 (veja abaixo). Foi assim que apareceu o limite do fornecedor quente. |
| Auditoria | `GET /reconciliation` recalcula tudo a partir dos lançamentos num snapshot `REPEATABLE READ`: lançamentos desbalanceados, contas com saldo divergente e total por ativo (que deve ser zero). |
| Invariantes do cálculo | Testes de fuzz (`FuzzSplitInvariants`, `FuzzAllocateSumsToTotal`) também rodam no CI. |

## Rodando

Precisa de Go 1.27+ e Docker.

```bash
make test        # sobe o Postgres e roda todos os testes com -race
make run         # API em :8080
./scripts/demo.sh  # em outro terminal (precisa de curl e jq)
```

Ou o stack completo em container (Postgres, API e Grafana LGTM): `make up`.

Cada teste de integração cria e apaga o próprio banco. `go test -short ./...` roda só os testes unitários.

## Observabilidade (OpenTelemetry)

![Dashboard do splitpay no Grafana durante um teste de carga](docs/dashboard.jpg)

`make up` sobe a API junto com o [`grafana/otel-lgtm`](https://github.com/grafana/docker-otel-lgtm), que traz coletor OTLP, Tempo, Prometheus, Loki e Grafana. O dashboard é provisionado e abre em http://localhost:3000.

- **Traces:** cada requisição é um trace com `POST /payments` → `payment.settle` → `ledger.lock` / `ledger.post` → um span por comando SQL (via `otelpgx`). Nele se vê quanto tempo foi espera por conexão do pool, espera por lock de linha e commit. Um teste (`TestPaymentIsTraced`) garante essa árvore.
- **Métricas de negócio:** pagamentos por modo e resultado, imposto retido por tributo, créditos usados no split inteligente, valor por pagamento, replays de idempotência e retries de transação.
- **Métricas técnicas:** latência HTTP por rota (`http.route` com os padrões do `ServeMux`) e o pool do pgx.
- **Logs:** JSON no stdout e também via OTLP para o Loki, com `trace_id` e `span_id`, então do log se chega ao trace.
- **Sem custo quando desligado:** sem `OTEL_EXPORTER_OTLP_ENDPOINT`, os providers ficam no-op. Os testes e o `make run` não exportam nada.

## Teste de carga (k6)

```bash
make load                                  # 150 pagamentos/s por 1 min
RATE=500 DURATION=30s make load            # mais pesado
RATE=500 HOTSPOT_RATE=0 make load          # sem o fornecedor quente
```

O [script](loadtest/payments.js) usa taxa de chegada constante (modelo aberto: se o servidor ficar lento, aparece como latência e iterações descartadas, em vez de o teste desacelerar junto). Ele cria 100 empresas e roda quatro cenários ao mesmo tempo:

| Cenário | O que faz | Taxa padrão |
|---|---|---|
| `payments` | pagamentos aleatórios entre empresas, 70% com split inteligente | `RATE` |
| `hotspot` | todo mundo compra do **mesmo** fornecedor: disputa pelo lock das contas dele | `RATE/4` |
| `retries` | a mesma requisição duas vezes com a mesma chave; a segunda tem que ser replay idêntico | `RATE/10` |
| `reads` | consulta de saldos | `RATE/3` |

No fim, o teardown roda a conciliação completa, e o teste **falha se o ledger não fechar**. As métricas do k6 vão para o mesmo Prometheus (remote write) e aparecem no dashboard.

### Resultados

Medido num Mac com Apple M2, com tudo (k6, API, Postgres e LGTM) dividindo 8 CPUs no Docker. Os números valem como comparação entre execuções, não como benchmark absoluto.

| Carga | req/s servidas | p95 `payments` | p95 `hotspot` | Falhas | Conciliação |
|---|---|---|---|---|---|
| `RATE=150` (padrão) | 269 | 9,4 ms | 10,1 ms | 0 | ok |
| `RATE=500`, sem hotspot | 737 | 17,9 ms | n/a | 0 | ok |
| `RATE=500`, hotspot 125/s | 739 | 890 ms | 930 ms | 0 (3.713 iterações descartadas) | ok |
| só hotspot, 250/s | n/a | n/a | 13,6 ms | 0 | ok |

Em nenhuma execução houve erro, replay divergente ou retry de transação por deadlock, e a conciliação sempre fechou em zero.

**O que a observabilidade mostrou.** Com `RATE=500`, a latência foi para quase 1 s. O pool do pgx (8 conexões, o padrão de uma por CPU) aparecia como gargalo: 61% das requisições esperavam por conexão, em média 655 ms. Só que **aumentar o pool para 32 piorou** (550 req/s). Um trace lento mostrou o motivo: a transação em si levava cerca de 20 ms, sendo 16 ms esperando o lock de linha. Sem o hotspot, os mesmos 500/s passam com p95 de 18 ms, e o fornecedor quente sozinho aguenta 250/s. O gargalo é a combinação: com o banco mais carregado, cada transação segura o lock do fornecedor quente por mais tempo, a fila desse lock cresce, e quem está na fila **ocupa uma conexão do pool**, o que trava todo o resto (*head-of-line blocking*). Um pool maior só deixa mais gente esperando o mesmo lock.

Caminhos para resolver (não implementados):

- **Saldo particionado:** dividir a conta de um fornecedor muito disputado em N subcontas, com o saldo sendo a soma delas.
- **`lock_timeout` curto com 503 + `Retry-After`:** limita quanto tempo uma transação segura uma conexão esperando lock.
- **Fila por fornecedor:** um *bulkhead* que limita quantas requisições do mesmo fornecedor podem estar no banco ao mesmo tempo.

## API

Todos os valores estão em **centavos**. Os POST exigem o header `Idempotency-Key`.

| Método | Rota | Descrição |
|---|---|---|
| `POST` | `/participants` | `{cnpj, name, uf, municipio_ibge}`: cadastra a empresa e abre as contas dela (carteira e créditos) |
| `POST` | `/participants/{id}/deposits` | `{amount}`: coloca dinheiro na carteira |
| `POST` | `/payments` | `{payer_id, supplier_id, base, mode: simple\|smart, profile}`: liquida com split |
| `GET` | `/payments/{id}` | detalhe do pagamento |
| `GET` | `/participants/{id}/balances` | carteira e créditos |
| `GET` | `/participants/{id}/statement?account=wallet\|cbs_credit\|ibs_credit` | extrato |
| `GET` | `/profiles` | perfis de alíquota |
| `GET` | `/reconciliation` | conciliação completa (200 ok, 409 se algo divergir) |
| `GET` | `/healthz` | saúde |

## Estrutura

```text
cmd/splitpay       servidor HTTP, shutdown gracioso, logs JSON (slog)
internal/money     centavos, alíquotas em ppm, repartição exata
internal/tax       perfis de alíquota, cálculo de CBS/IBS e do split
internal/ledger    partidas dobradas, travas, extrato, conciliação
internal/payment   empresas, depósitos, liquidação com split
internal/httpapi   rotas, idempotência, mapeamento de erros
internal/store     pool, migrações embutidas, transações com retry
internal/telemetry setup OTLP (traces, métricas, logs) e logger com trace_id
loadtest/          script k6
deploy/grafana/    dashboard provisionado
```

## Próximos passos

- Outbox transacional e publicação de eventos (`payment.settled`) em NATS ou Kafka
- Saldo particionado para fornecedores muito disputados (ver resultados do teste de carga)
- Estorno e devolução (lançamento reverso, com crédito devolvido)
- Motor de regras em Rust para alíquotas por NCM e regimes específicos
