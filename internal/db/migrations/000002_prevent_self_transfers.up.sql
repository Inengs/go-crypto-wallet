ALTER TABLE ledger_entries
    ADD CONSTRAINT ledger_entries_distinct_accounts
    CHECK (source_account_id <> destination_account_id);
