DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM accounts WHERE kind <> 'customer' OR balance < 0)
       OR EXISTS (SELECT 1 FROM ledger_entries WHERE entry_type <> 'customer_transfer') THEN
        RAISE EXCEPTION 'migration 000003 cannot be reverted while non-customer account or typed ledger data exists';
    END IF;
END;
$$;

DROP TRIGGER ledger_entries_no_truncate ON ledger_entries;
DROP TRIGGER ledger_entries_immutable ON ledger_entries;
DROP TRIGGER ledger_entries_kind_mapping ON ledger_entries;
DROP FUNCTION prevent_ledger_entry_mutation();
DROP FUNCTION enforce_ledger_entry_kinds();

DROP TRIGGER accounts_kind_immutable ON accounts;
DROP FUNCTION prevent_account_kind_change();

DROP INDEX ledger_entries_idempotency_by_type;
DROP INDEX accounts_unique_deposit_address;
DROP INDEX accounts_one_gas_expense_per_asset;
DROP INDEX accounts_one_platform_capital_per_asset;
DROP INDEX accounts_one_hot_wallet_per_asset;

ALTER TABLE ledger_entries
    DROP CONSTRAINT ledger_entries_entry_type_valid,
    DROP COLUMN entry_type,
    ADD CONSTRAINT ledger_entries_idempotency_key_key UNIQUE (idempotency_key);

ALTER TABLE accounts
    DROP CONSTRAINT accounts_deposit_address_present,
    DROP CONSTRAINT accounts_system_identity_present,
    DROP CONSTRAINT accounts_balance_sign_by_kind,
    DROP CONSTRAINT accounts_kind_valid,
    ADD CONSTRAINT accounts_balance_check CHECK (balance >= 0),
    DROP COLUMN address,
    DROP COLUMN asset,
    DROP COLUMN chain_id,
    DROP COLUMN kind;
