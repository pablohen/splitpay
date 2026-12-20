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
| Gargalos | OpenTelemetry de ponta a ponta e teste de carga com k6 (veja abaixo). A investigação desmentiu a primeira hipótese e achou a causa real. |
| Lock segurado por muito tempo | `LOCK_TIMEOUT` opcional: ao estourar, responde 503 + `Retry-After` e não grava a chave de idempotência, então o retry executa. |
| Sobrecarga | `ACQUIRE_TIMEOUT` opcional: sem conexão livre no prazo, escrita ou leitura recebe 503 na hora em vez de entrar numa fila que não se desfaz. Medido abaixo. |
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
- **Amostragem:** no compose, 10% dos traces (decidido na raiz). Rastrear tudo a centenas de req/s custou caro, veja os resultados abaixo.
- **Sem custo quando desligado:** sem `OTEL_EXPORTER_OTLP_ENDPOINT`, os providers ficam no-op. Os testes e o `make run` não exportam nada.

## Teste de carga (k6)

```bash
make load                                  # 150 pagamentos/s por 1 min
RATE=500 DURATION=30s make load            # mais pesado
RATE=500 HOTSPOT_RATE=0 make load          # sem o fornecedor quente
make reset-data                            # zera o banco entre rodadas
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

Medido num Mac com Apple M2, com tudo (k6, API, Postgres e LGTM) dividindo 8 CPUs no Docker. Cada rodada começa com o banco zerado (`make reset-data`), pool de 8 conexões e 10% dos traces amostrados. Os números valem como comparação entre execuções, não como benchmark absoluto.

| Carga | req/s servidas | p95 `payments` | p95 `hotspot` | Falhas | Conciliação |
|---|---|---|---|---|---|
| `RATE=150` (padrão), 1 min | 269 | 7,1 ms | 7,6 ms | 0 | ok |
| `RATE=500`, sem hotspot | 760 | 6,6 ms | n/a | 0 | ok |
| `RATE=500`, hotspot 125/s (5 de 6 rodadas) | ~880 | 6,3 a 8,3 ms | 6,7 a 7,0 ms | 0 | ok |
| `RATE=500`, hotspot 125/s (1 de 6 rodadas) | 309 | 3,9 s | 4,0 s | 0 (15.483 iterações descartadas) | ok |
| hotspot 250/s (com `payments` a 20/s) | 283 | 7,1 ms | 7,6 ms | 0 | ok |

Em nenhuma rodada houve erro, replay divergente ou retry por deadlock, e a conciliação sempre fechou em zero.

### O que a investigação mostrou

Esta seção corrige uma primeira leitura errada, e o caminho até a resposta é parte do resultado.

1. **Primeira hipótese (errada): o lock do fornecedor quente.** Com 500/s, a latência ia a segundos. Um trace mostrava a requisição 1,1 s esperando conexão do pool, e a transação, depois de pegar a conexão, gastando 16 ms em `SELECT … FOR UPDATE`. Daí veio a ideia de limitar a espera por lock com `LOCK_TIMEOUT` (implementado: ao estourar, a API responde **503 + `Retry-After`** e desfaz a transação inteira, inclusive a chave de idempotência, então o retry com a mesma chave executa de verdade). Medido com 50 ms e com 10 ms, o 503 **nunca disparou**.
2. **Por quê: as esperas por lock existem, mas são curtas.** Amostrando `pg_stat_activity` durante a carga, metade das conexões estava em `Lock:tuple` / `Lock:transactionid`, sempre no `FOR UPDATE`. Pela lei de Little, ~4 esperando a ~600 transações/s dá ~6 ms por espera. Um `lock_timeout` curto o bastante para disparar derrubaria pagamentos legítimos.
3. **O que pesava de verdade: rastrear 100% das requisições.** O container LGTM tinha acumulado 5,8 GB de traces e usava 129% de CPU **com a API parada**, disputando a máquina com o Postgres. Com amostragem de 10% (`OTEL_TRACES_SAMPLER=parentbased_traceidratio`) e o LGTM recriado, o mesmo cenário de 500/s com hotspot passou de p95 de segundos para **6 a 8 ms**. As medições anteriores também eram injustas: o banco crescia de uma rodada para a outra (até 1,5 milhão de lançamentos).
4. **O que sobra: colapso metaestável.** Em 1 de 6 rodadas idênticas, o sistema entrou numa fila que não se desfez até o fim: 309 req/s, p95 de 3,9 s. Perto desse nível de carga, um soluço passageiro (checkpoint, GC, flush do LGTM) alonga as transações, a capacidade cai abaixo da carga oferecida e a fila no pool não se recupera. O `lock_timeout` não atua aqui porque a fila não está no lock, está no pool.

### Cortando a fila na porta: `ACQUIRE_TIMEOUT`

Se a fila se forma na espera por conexão, o lugar de cortá-la é ali. Com `ACQUIRE_TIMEOUT`, uma requisição que não consegue conexão dentro do prazo recebe **503 + `Retry-After`** sem executar nada, e a chave de idempotência não é gravada. Isso vale para escritas e leituras: na primeira versão só as escritas tinham limite, e as leituras, que esperavam sem prazo, tomavam as conexões que os pagamentos recusados liberavam.

Para medir, a API rodou direto no macOS, com o Postgres e o k6 no Docker. Foram 700 pagamentos/s mais o hotspot, em rodadas de 30 s com o banco zerado:

| `ACQUIRE_TIMEOUT` | Rodadas | Liquidados/s | p95 `payments` | Iterações descartadas pelo k6 | Recusados com 503 |
|---|---|---|---|---|---|
| desligado | 4 | 101 a 496 (média 273) | 1,1 a 6,5 s | 16.907 a 31.086 | 0 |
| 10 ms | 3 | 322 a 530 (média 410) | 28 a 37 ms | 0 a 24 | 41 a 65% dos pagamentos |
| 50 ms | 3 | 144 a 419 (média 307) | 72 a 105 ms | 9 a 172 | 54 a 84% dos pagamentos |

- **Sem limite, colapsou nas 4 rodadas.** A fila no pool cresce até o fim, a latência vai a segundos e o k6 fica sem usuários virtuais para manter a taxa.
- **Com 10 ms, nunca colapsou.** Quem é atendido sai em dezenas de milissegundos, o excesso recebe 503 na hora, e a vazão útil média foi maior do que sem limite. Recusar rápido custa menos que enfileirar.
- **Prazo maior é pior.** Com 50 ms, cada requisição recusada ainda passou 50 ms esperando, e a fila que sobra deixa as transações mais lentas.
- A vazão útil varia bastante entre rodadas idênticas. Atravessar a fronteira da VM do Docker a cada comando SQL deixa as transações mais lentas, então o teto do pool (8 conexões) fica perto de 500 transações/s. Comparando com a outra montagem: lá, com a API dentro do Docker, o teto passou de 850.

**Ponto em aberto:** com a API dentro do Docker, o limite não disparou nenhuma vez, nem com 10 ms, embora os traces mostrem esperas de 48 ms terminando em sucesso. O mesmo código, rodando no macOS ou num teste com 64 goroutines disputando 8 conexões, recusa como esperado (espera máxima de 15 ms para um limite de 10 ms). Fora do Docker, a única explicação que encontrei é o prazo disparar atrasado dentro da VM. Ainda não confirmei isso.

Por isso os dois limites vêm desligados por padrão. Variáveis do stack: `ACQUIRE_TIMEOUT` (ex.: `10ms`), `LOCK_TIMEOUT` (ex.: `100ms`), `DB_POOL_MAX` (padrão 8), `TRACE_SAMPLE` (padrão `0.1`), `API` (alvo do k6).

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
- Entender por que o `ACQUIRE_TIMEOUT` não dispara com a API dentro do Docker
- Estorno e devolução (lançamento reverso, com crédito devolvido)
- Motor de regras em Rust para alíquotas por NCM e regimes específicos
