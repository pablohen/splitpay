// Load test for splitpay. Run with `make load` (Docker) or:
//   API=http://localhost:8080 k6 run loadtest/payments.js
//
// Scenarios, all at a constant arrival rate (open model, so a slow server
// shows up as latency and dropped iterations, not as a politely slower test):
//   payments  random B2B payments between many companies, 70% smart split
//   hotspot   everyone buys from the same supplier: lock contention on its
//             wallet and credit accounts
//   retries   the same request sent twice with one Idempotency-Key; the
//             second must be a replay of the first
//   reads     balance lookups
// Teardown runs the full reconciliation: the test fails if the ledger does
// not balance after the run.
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';
import exec from 'k6/execution';

const API = __ENV.API || 'http://localhost:8080';
const RATE = Number(__ENV.RATE || 150); // payments/s in the main scenario
const DURATION = __ENV.DURATION || '1m';
const COMPANIES = Number(__ENV.COMPANIES || 100);
const HOTSPOT_RATE = (__ENV.HOTSPOT_RATE || '') === '' ? Math.max(1, Math.round(RATE / 4)) : Number(__ENV.HOTSPOT_RATE); // 0 disables it

const replayMismatch = new Counter('splitpay_replay_mismatch');
const reconcileFailures = new Counter('splitpay_reconcile_failures');
const insufficientFunds = new Counter('splitpay_insufficient_funds');
// 503 = the API shed the request because an account stayed locked past
// LOCK_TIMEOUT. Expected under overload; counted, not treated as failure.
const shed = new Counter('splitpay_shed');
const settledCount = new Counter('splitpay_settled');
const shedReads = new Counter('splitpay_shed_reads');
const paymentStatuses = http.expectedStatuses(201, 503);

export const options = {
  setupTimeout: '2m',
  scenarios: {
    payments: {
      executor: 'constant-arrival-rate', exec: 'payments',
      rate: RATE, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 50, maxVUs: 300,
    },
    hotspot: {
      executor: 'constant-arrival-rate', exec: 'hotspot',
      rate: Math.max(1, HOTSPOT_RATE), timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 20, maxVUs: 200,
    },
    retries: {
      executor: 'constant-arrival-rate', exec: 'retries',
      rate: Math.max(1, Math.round(RATE / 10)), timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 10, maxVUs: 100,
    },
    reads: {
      executor: 'constant-arrival-rate', exec: 'reads',
      rate: Math.max(1, Math.round(RATE / 3)), timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 10, maxVUs: 100,
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    checks: ['rate>0.99'],
    'http_req_duration{scenario:payments}': ['p(95)<250', 'p(99)<500'],
    'http_req_duration{scenario:hotspot}': ['p(95)<1000'],
    'http_req_duration{scenario:reads}': ['p(95)<100'],
    splitpay_replay_mismatch: ['count==0'],
    splitpay_reconcile_failures: ['count==0'],
    dropped_iterations: ['count<100'],
  },
};
if (HOTSPOT_RATE === 0) {
  delete options.scenarios.hotspot;
  delete options.thresholds['http_req_duration{scenario:hotspot}'];
}

// Capitals with their IBGE municipality codes.
const PLACES = [
  ['SP', '3550308'], ['RJ', '3304557'], ['MG', '3106200'], ['RS', '4314902'],
  ['BA', '2927408'], ['PR', '4106902'], ['PE', '2611606'], ['CE', '2304400'],
];

function cnpj() {
  const d = [];
  for (let i = 0; i < 8; i++) d.push(Math.floor(Math.random() * 10));
  d.push(0, 0, 0, 1);
  for (const n of [12, 13]) {
    const w = n === 12 ? [5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2] : [6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2];
    const r = w.reduce((s, x, i) => s + x * d[i], 0) % 11;
    d.push(r < 2 ? 0 : 11 - r);
  }
  return d.join('');
}

function key() {
  return `${exec.scenario.name}-${exec.vu.idInTest}-${exec.scenario.iterationInTest}-${Math.random().toString(36).slice(2, 10)}`;
}

function post(path, body, idemKey, name, responseCallback) {
  const params = {
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': idemKey },
    tags: { name },
  };
  if (responseCallback) params.responseCallback = responseCallback;
  return http.post(`${API}${path}`, JSON.stringify(body), params);
}

function pay(body, idemKey, name) {
  return post('/payments', body, idemKey, name, paymentStatuses);
}

function pick(arr) { return arr[Math.floor(Math.random() * arr.length)]; }

function payment(payer, supplier) {
  return {
    payer_id: payer,
    supplier_id: supplier,
    base: 1_000 + Math.floor(Math.random() * 499_000), // R$10 a R$5.000
    mode: Math.random() < 0.7 ? 'smart' : 'simple',
    profile: 'ilustrativo-pleno',
  };
}

function settled(res) {
  if (res.status === 422) insufficientFunds.add(1);
  if (res.status === 503) shed.add(1);
  if (res.status === 201) settledCount.add(1);
  return check(res, { 'payment settled or shed (201/503)': (r) => r.status === 201 || r.status === 503 });
}

export function setup() {
  for (let i = 0; i < 30; i++) {
    if (http.get(`${API}/healthz`).status === 200) break;
    if (i === 29) fail(`API not healthy at ${API}`);
    sleep(1);
  }
  const ids = [];
  while (ids.length < COMPANIES) {
    const [uf, ibge] = PLACES[ids.length % PLACES.length];
    const res = post('/participants', { cnpj: cnpj(), name: `Empresa ${ids.length}`, uf, municipio_ibge: ibge },
      `setup-company-${Date.now()}-${ids.length}-${Math.random()}`, 'setup');
    if (res.status === 409) continue; // random CNPJ collided; draw another
    if (res.status !== 201) fail(`create company: ${res.status} ${res.body}`);
    const id = res.json('id');
    const dep = post(`/participants/${id}/deposits`, { amount: 1_000_000_000 }, `setup-dep-${id}`, 'setup');
    if (dep.status !== 201) fail(`deposit: ${dep.status} ${dep.body}`);
    ids.push(id);
  }
  return { ids, hot: ids[0] };
}

export function payments(data) {
  const payer = pick(data.ids);
  let supplier = pick(data.ids);
  while (supplier === payer) supplier = pick(data.ids);
  settled(pay(payment(payer, supplier), key(), 'POST /payments'));
}

export function hotspot(data) {
  let payer = pick(data.ids);
  while (payer === data.hot) payer = pick(data.ids);
  settled(pay(payment(payer, data.hot), key(), 'POST /payments (hotspot)'));
}

export function retries(data) {
  const payer = pick(data.ids);
  let supplier = pick(data.ids);
  while (supplier === payer) supplier = pick(data.ids);
  const body = payment(payer, supplier);
  const k = key();
  const first = pay(body, k, 'POST /payments (retry 1)');
  if (first.status === 503) { // shed: the key was not stored, nothing to replay
    shed.add(1);
    return;
  }
  const second = pay(body, k, 'POST /payments (retry 2)');
  const ok = check(second, {
    'retry is a replay': (r) => r.headers['Idempotent-Replayed'] === 'true',
    'retry returns the same payment': (r) => r.status === first.status && r.body === first.body,
  });
  if (!ok) replayMismatch.add(1);
}

export function reads(data) {
  const res = http.get(`${API}/participants/${pick(data.ids)}/balances`, {
    tags: { name: 'GET balances' },
    responseCallback: http.expectedStatuses(200, 503),
  });
  if (res.status === 503) shedReads.add(1);
  check(res, { 'balances 200 or shed': (r) => r.status === 200 || r.status === 503 });
}

export function teardown() {
  const res = http.get(`${API}/reconciliation`, { tags: { name: 'reconciliation' }, timeout: '120s' });
  const ok = res.status === 200 && res.json('ok') === true;
  if (!ok) {
    reconcileFailures.add(1);
    console.error(`reconciliation failed: ${res.status} ${res.body}`);
  } else {
    console.log(`reconciliation ok: ${res.json('entries')} entries, ${res.json('postings')} postings`);
  }
}
