# Crypto Wallet & Ledger Service

A Go and PostgreSQL wallet ledger. Phase 1 implements an atomic, idempotent transfer core; it does not yet include an HTTP API, account-management API, blockchain integration, or production operations tooling.

## Phase 1 transfer guarantees

- Transfer amounts are accepted as plain positive decimal strings with at most 18 integer and 18 fractional digits. They are stored as PostgreSQL `NUMERIC`, never as floats.
- A transfer runs in one `READ COMMITTED` transaction. It claims its idempotency key with `INSERT ... ON CONFLICT DO NOTHING`; a matching payload returns the persisted transfer, and a different payload returns a conflict. Failed transfers roll back the claim and both balance changes.
- Both account rows are locked with `FOR NO KEY UPDATE` in sorted UUID order. Consistent ordering avoids opposing transfers each holding one account while waiting for the other. This lock mode is compatible with the foreign-key `KEY SHARE` locks taken by the ledger insert.
- A failed transaction is retried in a fresh transaction only for PostgreSQL serialization failures (`40001`) and deadlocks (`40P01`). Retries are bounded, use exponential backoff with jitter, and stop when the context is cancelled.
- `db.Migrate` holds a PostgreSQL advisory lock on a dedicated connection for the full migration run.

## Run locally

Start PostgreSQL:

```sh
docker compose up -d --wait postgres
```

The Compose file creates the `wallet` database. Create a separate database for integration tests once:

```sh
docker compose exec -T postgres createdb -U postgres wallet_test
```

Then run the checks:

```sh
go vet ./...
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/wallet_test?sslmode=disable' go test -race ./...
```

For the repeated race run used to exercise concurrency:

```sh
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/wallet_test?sslmode=disable' go test -race -count=20 ./...
```

The PostgreSQL tests create an isolated schema, apply the embedded migrations with `db.Migrate`, and drop the schema during cleanup. They fail when `TEST_DATABASE_URL` is unset or PostgreSQL cannot be reached; they do not skip. The concurrent migration test is `TestMigrateConcurrentCallsOnFreshSchema` in `internal/ledger/transfer_test.go`. It creates a fresh schema without applying migrations, invokes `db.Migrate` concurrently, and verifies both migrations were recorded once.

GitHub Actions runs `go vet ./...` and `go test -race ./...` against a PostgreSQL service.

## Known limitations

- There is no API, authentication, user/account provisioning flow, or balance/history query interface.
- `ledger_entries` stores one transfer row with source, destination, and amount; account balances are materialized columns. It is not yet an independently replayable pair of debit/credit posting rows, and there is no reconciliation job.
- Account creation and funding are test/setup concerns only. Deposits, withdrawals, blockchain monitoring, and key custody are not implemented.
- The service assumes trusted callers. There are no database-role boundaries or authorization rules for user-owned accounts yet.
- Phase 2 needs explicit accounting and operational decisions for chain finality, reorgs, wallet signing, and withdrawal recovery. See [docs/phase2-design.md](docs/phase2-design.md).

## Phase 2 deposit accounting note

The proposed direction is a system external account per chain and asset. Deposits debit that account and credit the user's account, so deposit accounting remains paired even when the external account has a negative balance. Only that account should be allowed below zero. The full deposit and withdrawal design, including how to prevent users from transferring from system accounts, is in [docs/phase2-design.md](docs/phase2-design.md).
