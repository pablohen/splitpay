CREATE TABLE participants (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    cnpj           char(14) NOT NULL UNIQUE CHECK (cnpj ~ '^[0-9]{14}$'),
    name           text NOT NULL,
    uf             char(2) NOT NULL CHECK (uf ~ '^[A-Z]{2}$'),
    municipio_ibge char(7) NOT NULL CHECK (municipio_ibge ~ '^[0-9]{7}$'),
    created_at     timestamptz NOT NULL DEFAULT now()
);

-- One row per ledger account. Each account holds a single asset: BRL is
-- money, CRED_* are tax credits, which are not money and must never be
-- netted against it.
--
-- "hot" accounts (government and system accounts that every payment
-- touches) keep no running balance: locking one row per payment would
-- serialize all traffic. Their balance is SUM(postings).
CREATE TABLE accounts (
    id             text PRIMARY KEY,
    asset          text NOT NULL CHECK (asset IN ('BRL', 'CRED_CBS', 'CRED_IBS')),
    allow_negative boolean NOT NULL DEFAULT false,
    hot            boolean NOT NULL DEFAULT false,
    balance        bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now(),
    CHECK (allow_negative OR balance >= 0),
    CHECK (NOT hot OR balance = 0)
);

CREATE TABLE entries (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind       text NOT NULL,
    ref        text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE postings (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entry_id   bigint NOT NULL REFERENCES entries (id),
    account_id text NOT NULL REFERENCES accounts (id),
    amount     bigint NOT NULL CHECK (amount <> 0)
);
CREATE INDEX postings_entry_idx ON postings (entry_id);
CREATE INDEX postings_account_idx ON postings (account_id);

-- Double entry, enforced by the database: at commit, every entry touched in
-- the transaction must sum to zero per asset.
CREATE FUNCTION check_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    bad record;
BEGIN
    SELECT a.asset, SUM(p.amount) AS total INTO bad
    FROM postings p JOIN accounts a ON a.id = p.account_id
    WHERE p.entry_id = NEW.entry_id
    GROUP BY a.asset
    HAVING SUM(p.amount) <> 0
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'entry % does not balance: % sums to %', NEW.entry_id, bad.asset, bad.total
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER postings_balanced
    AFTER INSERT ON postings
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_entry_balanced();

-- The ledger is append-only.
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;
CREATE TRIGGER postings_append_only BEFORE UPDATE OR DELETE ON postings
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER entries_append_only BEFORE UPDATE OR DELETE ON entries
    FOR EACH ROW EXECUTE FUNCTION forbid_change();

CREATE TABLE payments (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    payer_id         uuid NOT NULL REFERENCES participants (id),
    supplier_id      uuid NOT NULL REFERENCES participants (id),
    profile          text NOT NULL,
    mode             text NOT NULL CHECK (mode IN ('simple', 'smart')),
    base             bigint NOT NULL CHECK (base > 0),
    cbs              bigint NOT NULL,
    ibs_uf           bigint NOT NULL,
    ibs_mun          bigint NOT NULL,
    total            bigint NOT NULL,
    cbs_credit_used  bigint NOT NULL,
    ibs_credit_used  bigint NOT NULL,
    withheld_cbs     bigint NOT NULL,
    withheld_ibs_uf  bigint NOT NULL,
    withheld_ibs_mun bigint NOT NULL,
    to_supplier      bigint NOT NULL,
    ibs_uf_code      char(2) NOT NULL,
    ibs_mun_code     char(7) NOT NULL,
    entry_id         bigint NOT NULL REFERENCES entries (id),
    created_at       timestamptz NOT NULL DEFAULT now(),
    CHECK (payer_id <> supplier_id),
    CHECK (total = base + cbs + ibs_uf + ibs_mun),
    CHECK (to_supplier + withheld_cbs + withheld_ibs_uf + withheld_ibs_mun = total)
);

CREATE TABLE idempotency_keys (
    scope        text NOT NULL,
    key          text NOT NULL,
    request_hash bytea NOT NULL,
    status       int,
    body         bytea,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, key)
);
