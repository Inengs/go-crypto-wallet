ALTER TABLE accounts
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'customer',
    ADD COLUMN chain_id BIGINT,
    ADD COLUMN asset TEXT,
    ADD COLUMN address TEXT;

ALTER TABLE accounts
    DROP CONSTRAINT accounts_balance_check,
    ADD CONSTRAINT accounts_kind_valid
        CHECK (kind IN ('customer', 'withdrawal_pending', 'platform_capital', 'hot_wallet', 'deposit_address', 'gas_expense')),
    ADD CONSTRAINT accounts_balance_sign_by_kind
        CHECK (
            (kind IN ('customer', 'withdrawal_pending', 'platform_capital') AND balance >= 0)
            OR (kind IN ('hot_wallet', 'deposit_address', 'gas_expense') AND balance <= 0)
        ),
    ADD CONSTRAINT accounts_system_identity_present
        CHECK (
            kind IN ('customer', 'withdrawal_pending')
            OR (chain_id IS NOT NULL AND asset IS NOT NULL AND asset <> '')
        ),
    ADD CONSTRAINT accounts_deposit_address_present
        CHECK (kind <> 'deposit_address' OR (address IS NOT NULL AND address <> ''));

CREATE UNIQUE INDEX accounts_one_hot_wallet_per_asset
    ON accounts (chain_id, asset) WHERE kind = 'hot_wallet';
CREATE UNIQUE INDEX accounts_one_platform_capital_per_asset
    ON accounts (chain_id, asset) WHERE kind = 'platform_capital';
CREATE UNIQUE INDEX accounts_one_gas_expense_per_asset
    ON accounts (chain_id, asset) WHERE kind = 'gas_expense';
CREATE UNIQUE INDEX accounts_unique_deposit_address
    ON accounts (chain_id, asset, lower(address)) WHERE kind = 'deposit_address';

CREATE FUNCTION prevent_account_kind_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.kind IS DISTINCT FROM OLD.kind THEN
        RAISE EXCEPTION 'account kind is immutable';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER accounts_kind_immutable
    BEFORE UPDATE OF kind ON accounts
    FOR EACH ROW EXECUTE FUNCTION prevent_account_kind_change();

ALTER TABLE ledger_entries
    DROP CONSTRAINT ledger_entries_idempotency_key_key,
    ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'customer_transfer',
    ADD CONSTRAINT ledger_entries_entry_type_valid
        CHECK (entry_type IN ('customer_transfer', 'deposit', 'withdrawal_reserve', 'withdrawal_settle', 'withdrawal_release', 'sweep', 'fee', 'operator_funding'));

CREATE UNIQUE INDEX ledger_entries_idempotency_by_type
    ON ledger_entries (entry_type, idempotency_key);

CREATE FUNCTION enforce_ledger_entry_kinds() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    source_kind TEXT;
    destination_kind TEXT;
    kinds_allowed BOOLEAN := FALSE;
BEGIN
    SELECT kind INTO source_kind FROM accounts WHERE id = NEW.source_account_id;
    SELECT kind INTO destination_kind FROM accounts WHERE id = NEW.destination_account_id;

    IF source_kind IS NULL OR destination_kind IS NULL THEN
        RAISE EXCEPTION 'ledger entry account does not exist';
    END IF;

    CASE NEW.entry_type
        WHEN 'customer_transfer' THEN
            kinds_allowed := source_kind = 'customer' AND destination_kind = 'customer';
        WHEN 'deposit' THEN
            kinds_allowed := source_kind = 'deposit_address' AND destination_kind = 'customer';
        WHEN 'withdrawal_reserve' THEN
            kinds_allowed := source_kind = 'customer' AND destination_kind = 'withdrawal_pending';
        WHEN 'withdrawal_settle' THEN
            kinds_allowed := source_kind = 'withdrawal_pending' AND destination_kind = 'hot_wallet';
        WHEN 'withdrawal_release' THEN
            kinds_allowed := source_kind = 'withdrawal_pending' AND destination_kind = 'customer';
        WHEN 'sweep' THEN
            kinds_allowed := source_kind = 'hot_wallet' AND destination_kind = 'deposit_address';
        WHEN 'fee' THEN
            kinds_allowed := source_kind = 'gas_expense' AND destination_kind IN ('hot_wallet', 'deposit_address');
        WHEN 'operator_funding' THEN
            kinds_allowed := source_kind = 'hot_wallet' AND destination_kind = 'platform_capital';
        ELSE
            kinds_allowed := FALSE;
    END CASE;

    IF NOT kinds_allowed THEN
        RAISE EXCEPTION 'entry type % does not allow account kinds % -> %', NEW.entry_type, source_kind, destination_kind;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER ledger_entries_kind_mapping
    BEFORE INSERT OR UPDATE OF entry_type, source_account_id, destination_account_id ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION enforce_ledger_entry_kinds();

CREATE FUNCTION prevent_ledger_entry_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'ledger entries are immutable';
END;
$$;

CREATE TRIGGER ledger_entries_immutable
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_entry_mutation();

CREATE TRIGGER ledger_entries_no_truncate
    BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION prevent_ledger_entry_mutation();
