package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Inengs/go-crypto-wallet/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var testSchemaSequence atomic.Uint64

func TestTransferIdempotentReplay(t *testing.T) {
	pool := newTestPool(t, true)
	source := createAccount(t, pool, "10")
	destination := createAccount(t, pool, "0")
	req := request("replay-key", source, destination, "6")

	original, err := Transfer(context.Background(), pool, req)
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	replayed, err := Transfer(context.Background(), pool, req)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if original != replayed {
		t.Fatalf("replay result differs:\noriginal: %#v\nreplayed: %#v", original, replayed)
	}
	assertBalances(t, pool, source, "4", destination, "6")
}

func TestTransferConcurrentDuplicateKey(t *testing.T) {
	pool := newTestPool(t, true)
	source := createAccount(t, pool, "100")
	destination := createAccount(t, pool, "0")
	req := request("duplicate-key", source, destination, "1")

	const callers = 32
	results := make([]TransferResult, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = Transfer(context.Background(), pool, req)
		}(i)
	}
	wg.Wait()
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("caller %d returned a different ledger result", i)
		}
	}
	assertBalances(t, pool, source, "99", destination, "1")
}

func TestTransferIdempotencyKeyPayloadConflict(t *testing.T) {
	pool := newTestPool(t, true)
	source := createAccount(t, pool, "20")
	destination := createAccount(t, pool, "0")
	original, err := Transfer(context.Background(), pool, request("conflict-key", source, destination, "2"))
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	replayed, err := Transfer(context.Background(), pool, request("conflict-key", source, destination, "2.0"))
	if err != nil || original != replayed {
		t.Fatalf("numerically equal replay result=%#v err=%v", replayed, err)
	}
	_, err = Transfer(context.Background(), pool, request("conflict-key", source, destination, "3.0"))
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
	assertBalances(t, pool, source, "18", destination, "2")
}

func TestTransferOpposingConcurrentTransfers(t *testing.T) {
	pool := newTestPool(t, true)
	accountA := createAccount(t, pool, "100")
	accountB := createAccount(t, pool, "100")

	const eachDirection = 40
	errs := make(chan error, eachDirection*2)
	var wg sync.WaitGroup
	for i := range eachDirection {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_, err := Transfer(context.Background(), pool, request(fmt.Sprintf("a-b-%d", i), accountA, accountB, "1"))
			errs <- err
		}(i)
		go func(i int) {
			defer wg.Done()
			_, err := Transfer(context.Background(), pool, request(fmt.Sprintf("b-a-%d", i), accountB, accountA, "1"))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("opposing transfer: %v", err)
		}
	}
	assertTotalAndNonnegative(t, pool, []string{accountA, accountB}, "200")
}

func TestTransferConservesMoneyUnderConcurrency(t *testing.T) {
	pool := newTestPool(t, true)
	accounts := []string{
		createAccount(t, pool, "1000"),
		createAccount(t, pool, "1000"),
		createAccount(t, pool, "1000"),
		createAccount(t, pool, "1000"),
	}

	const transfers = 120
	errs := make(chan error, transfers)
	var wg sync.WaitGroup
	for i := range transfers {
		from := i % len(accounts)
		to := (i + 1 + (i/len(accounts))%3) % len(accounts)
		wg.Add(1)
		go func(i, from, to int) {
			defer wg.Done()
			_, err := Transfer(context.Background(), pool,
				request(fmt.Sprintf("conserve-%d", i), accounts[from], accounts[to], "1.25"))
			errs <- err
		}(i, from, to)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent transfer: %v", err)
		}
	}
	assertTotalAndNonnegative(t, pool, accounts, "4000")
}

func TestTransferInsufficientFundsCanRetrySameKeyAfterFunding(t *testing.T) {
	pool := newTestPool(t, true)
	source := createAccount(t, pool, "1")
	destination := createAccount(t, pool, "0")
	req := request("funded-retry", source, destination, "2")

	_, err := Transfer(context.Background(), pool, req)
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}
	var entries int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM ledger_entries WHERE idempotency_key = $1`, req.IdempotencyKey).Scan(&entries); err != nil {
		t.Fatalf("count ledger entries: %v", err)
	}
	if entries != 0 {
		t.Fatalf("failed transfer left %d ledger entries", entries)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE accounts SET balance = balance + 2 WHERE id = $1::uuid`, source); err != nil {
		t.Fatalf("fund account: %v", err)
	}
	if _, err := Transfer(context.Background(), pool, req); err != nil {
		t.Fatalf("transfer after funding: %v", err)
	}
	assertBalances(t, pool, source, "1", destination, "2")
}

func TestTransferMissingAccount(t *testing.T) {
	pool := newTestPool(t, true)
	source := createAccount(t, pool, "5")
	_, err := Transfer(context.Background(), pool, request(
		"missing-account", source, "00000000-0000-0000-0000-000000000001", "1"))
	if !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}
}

func TestTransferRejectsSelfTransferAndInvalidAmounts(t *testing.T) {
	pool := newTestPool(t, true)
	account := createAccount(t, pool, "5")
	_, err := Transfer(context.Background(), pool, request("self", account, account, "1"))
	if !errors.Is(err, ErrSelfTransfer) {
		t.Fatalf("expected ErrSelfTransfer, got %v", err)
	}

	for _, amount := range []string{
		"0", "0.000", "-1", "+1", " 1", "1 ", "1e2", "NaN", "Infinity",
		"1234567890123456789", "1.1234567890123456789", ".1", "1.", "",
	} {
		t.Run(strconv.Quote(amount), func(t *testing.T) {
			_, err := Transfer(context.Background(), pool, request("invalid-"+amount, account,
				"00000000-0000-0000-0000-000000000002", amount))
			if !errors.Is(err, ErrInvalidAmount) {
				t.Fatalf("expected ErrInvalidAmount, got %v", err)
			}
		})
	}
}

func TestTransferInvalidUUID(t *testing.T) {
	pool := newTestPool(t, true)
	_, err := Transfer(context.Background(), pool, request("bad-uuid", "not-a-uuid",
		"00000000-0000-0000-0000-000000000001", "1"))
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest, got %v", err)
	}
}

func TestMigrateConcurrentCallsOnFreshSchema(t *testing.T) {
	pool := newTestPool(t, false)
	const callers = 12
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- db.Migrate(context.Background(), pool)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate: %v", err)
		}
	}
	var applied int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != 3 {
		t.Fatalf("expected 3 applied migrations, got %d", applied)
	}
}

func TestMigration003BackfillsPopulated002(t *testing.T) {
	pool := newTestPool(t, false)
	ctx := context.Background()
	for _, name := range []string{
		"../db/migrations/000001_create_ledger_tables.up.sql",
		"../db/migrations/000002_prevent_self_transfers.up.sql",
	} {
		contents, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(contents)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	if _, err := pool.Exec(ctx, `
		CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW());
		INSERT INTO schema_migrations (version) VALUES ('000001_create_ledger_tables.up.sql'), ('000002_prevent_self_transfers.up.sql');
		INSERT INTO accounts (user_id, balance) VALUES ('legacy-a', 8), ('legacy-b', 1);
		INSERT INTO ledger_entries (idempotency_key, source_account_id, destination_account_id, amount)
		SELECT 'legacy-key', a.id, b.id, 2 FROM accounts a CROSS JOIN accounts b
		WHERE a.user_id = 'legacy-a' AND b.user_id = 'legacy-b';`); err != nil {
		t.Fatalf("seed populated 000002 schema: %v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("upgrade populated 000002 schema: %v", err)
	}
	var accountKind, entryType string
	if err := pool.QueryRow(ctx, `SELECT kind FROM accounts WHERE user_id = 'legacy-a'`).Scan(&accountKind); err != nil {
		t.Fatalf("read account kind: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT entry_type FROM ledger_entries WHERE idempotency_key = 'legacy-key'`).Scan(&entryType); err != nil {
		t.Fatalf("read entry type: %v", err)
	}
	if accountKind != "customer" || entryType != "customer_transfer" {
		t.Fatalf("backfill account kind=%q entry type=%q", accountKind, entryType)
	}
	var accounts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM accounts`).Scan(&accounts); err != nil {
		t.Fatalf("populated rows lost during upgrade: %v", err)
	}
	if accounts != 2 {
		t.Fatalf("upgrade retained %d accounts, want 2", accounts)
	}
}

func TestMigration003DownRestoresOriginalBalanceConstraint(t *testing.T) {
	pool := newTestPool(t, true)
	downSQL, err := os.ReadFile("../db/migrations/000003_typed_ledger.down.sql")
	if err != nil {
		t.Fatalf("read down migration: %v", err)
	}
	if _, err := pool.Exec(context.Background(), string(downSQL)); err != nil {
		t.Fatalf("run safe down migration: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (user_id, balance) VALUES ('negative-after-down', -1)`); err == nil {
		t.Fatal("down migration did not restore the nonnegative balance constraint")
	}
	var accountKindColumn, entryTypeColumn bool
	if err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'accounts' AND column_name = 'kind'),
		       EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'ledger_entries' AND column_name = 'entry_type')`).Scan(&accountKindColumn, &entryTypeColumn); err != nil {
		t.Fatalf("check down-migrated columns: %v", err)
	}
	if accountKindColumn || entryTypeColumn {
		t.Fatalf("down migration left typed columns: account.kind=%v ledger.entry_type=%v", accountKindColumn, entryTypeColumn)
	}
}

func TestDatabaseEnforcesKindsSignsAndImmutability(t *testing.T) {
	pool := newTestPool(t, true)
	ctx := context.Background()
	customerA := createAccount(t, pool, "10")
	customerB := createAccount(t, pool, "0")
	hotWallet := createSystemAccount(t, pool, "hot_wallet", -1)
	gasExpense := createSystemAccount(t, pool, "gas_expense", 0)

	if _, err := pool.Exec(ctx, `UPDATE accounts SET balance = -1 WHERE id = $1::uuid`, customerA); err == nil {
		t.Fatal("raw SQL allowed a negative customer balance")
	}
	if _, err := pool.Exec(ctx, `UPDATE accounts SET balance = 1 WHERE id = $1::uuid`, hotWallet); err == nil {
		t.Fatal("raw SQL allowed a positive hot-wallet balance")
	}
	if _, err := pool.Exec(ctx, `UPDATE accounts SET kind = 'hot_wallet' WHERE id = $1::uuid`, customerA); err == nil {
		t.Fatal("raw SQL allowed changing an account kind")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO ledger_entries (entry_type, idempotency_key, source_account_id, destination_account_id, amount)
		VALUES ('customer_transfer', 'bad-kind', $1::uuid, $2::uuid, 1)`, customerA, hotWallet); err == nil {
		t.Fatal("raw SQL allowed an invalid entry kind mapping")
	}

	result, err := Transfer(ctx, pool, request("typed-key", customerA, customerB, "1"))
	if err != nil {
		t.Fatalf("customer transfer: %v", err)
	}
	if result.EntryType != "customer_transfer" {
		t.Fatalf("entry type=%q, want customer_transfer", result.EntryType)
	}
	if _, err := Transfer(ctx, pool, request("system-source", hotWallet, customerA, "1")); !errors.Is(err, ErrNonCustomerAccount) {
		t.Fatalf("system source error=%v, want ErrNonCustomerAccount", err)
	}
	if _, err := Transfer(ctx, pool, request("system-destination", customerA, hotWallet, "1")); !errors.Is(err, ErrNonCustomerAccount) {
		t.Fatalf("system destination error=%v, want ErrNonCustomerAccount", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO ledger_entries (entry_type, idempotency_key, source_account_id, destination_account_id, amount)
		VALUES ('fee', 'typed-key', $1::uuid, $2::uuid, 0.1)`, gasExpense, hotWallet); err != nil {
		t.Fatalf("same idempotency key under another entry type: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ledger_entries SET amount = 2 WHERE id = $1::uuid`, result.ID); err == nil {
		t.Fatal("raw SQL allowed changing a ledger entry")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM ledger_entries WHERE id = $1::uuid`, result.ID); err == nil {
		t.Fatal("raw SQL allowed deleting a ledger entry")
	}
	if _, err := pool.Exec(ctx, `TRUNCATE ledger_entries`); err == nil {
		t.Fatal("raw SQL allowed truncating ledger entries")
	}
}

func TestWithRetry(t *testing.T) {
	t.Run("retryable", func(t *testing.T) {
		attempts := 0
		policy := testRetryPolicy(3)
		err := retryWithPolicy(context.Background(), policy, func(context.Context) error {
			attempts++
			if attempts < 3 {
				return &pgconn.PgError{Code: "40001"}
			}
			return nil
		})
		if err != nil || attempts != 3 {
			t.Fatalf("err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("non-retryable", func(t *testing.T) {
		attempts := 0
		wantErr := &pgconn.PgError{Code: "23505"}
		err := retryWithPolicy(context.Background(), testRetryPolicy(4), func(context.Context) error {
			attempts++
			return wantErr
		})
		if !errors.Is(err, wantErr) || attempts != 1 {
			t.Fatalf("err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("attempts exhausted", func(t *testing.T) {
		attempts := 0
		wantErr := &pgconn.PgError{Code: "40P01"}
		err := retryWithPolicy(context.Background(), testRetryPolicy(3), func(context.Context) error {
			attempts++
			return wantErr
		})
		if !errors.Is(err, wantErr) || attempts != 3 {
			t.Fatalf("err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		err := retryWithPolicy(ctx, testRetryPolicy(4), func(context.Context) error {
			attempts++
			cancel()
			return &pgconn.PgError{Code: "40001"}
		})
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("err=%v attempts=%d", err, attempts)
		}
	})
}

func testRetryPolicy(maxAttempts int) retryPolicy {
	return retryPolicy{
		maxAttempts: maxAttempts,
		baseDelay:   time.Nanosecond,
		maxDelay:    time.Nanosecond,
		sleep:       func(context.Context, time.Duration) error { return nil },
		jitter:      func(delay time.Duration) time.Duration { return delay },
	}
}

func newTestPool(t *testing.T, migrate bool) *pgxpool.Pool {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Fatal("TEST_DATABASE_URL must point to a real PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adminPool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	if err := adminPool.Ping(ctx); err != nil {
		adminPool.Close()
		t.Fatalf("ping TEST_DATABASE_URL: %v", err)
	}
	schema := fmt.Sprintf("ledger_test_%d_%d", os.Getpid(), testSchemaSequence.Add(1))
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		adminPool.Close()
		t.Fatalf("create isolated test schema: %v", err)
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		adminPool.Close()
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		adminPool.Close()
		t.Fatalf("open isolated test pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		adminPool.Close()
		t.Fatalf("ping isolated test schema: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if _, err := adminPool.Exec(cleanupCtx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema: %v", err)
		}
		adminPool.Close()
	})
	if migrate {
		if err := db.Migrate(ctx, pool); err != nil {
			t.Fatalf("apply migrations: %v", err)
		}
	}
	return pool
}

func createAccount(t *testing.T, pool *pgxpool.Pool, balance string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `
		INSERT INTO accounts (user_id, balance) VALUES ($1, $2::numeric) RETURNING id::text`,
		"test-user", balance).Scan(&id)
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	return id
}

func createSystemAccount(t *testing.T, pool *pgxpool.Pool, kind string, balance int) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `
		INSERT INTO accounts (user_id, balance, kind, chain_id, asset)
		VALUES ($1, $2, $3, 11155111, 'ETH') RETURNING id::text`,
		"system-"+kind, balance, kind).Scan(&id)
	if err != nil {
		t.Fatalf("create %s account: %v", kind, err)
	}
	return id
}

func request(key, source, destination, amount string) TransferRequest {
	return TransferRequest{
		IdempotencyKey:       key,
		SourceAccountID:      source,
		DestinationAccountID: destination,
		Amount:               amount,
	}
}

func assertBalances(t *testing.T, pool *pgxpool.Pool, source, sourceBalance, destination, destinationBalance string) {
	t.Helper()
	var gotSource, gotDestination string
	if err := pool.QueryRow(context.Background(), `SELECT balance::text FROM accounts WHERE id = $1::uuid`, source).Scan(&gotSource); err != nil {
		t.Fatalf("read source balance: %v", err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT balance::text FROM accounts WHERE id = $1::uuid`, destination).Scan(&gotDestination); err != nil {
		t.Fatalf("read destination balance: %v", err)
	}
	if !sameNumeric(gotSource, sourceBalance) || !sameNumeric(gotDestination, destinationBalance) {
		t.Fatalf("balances source=%s (want %s), destination=%s (want %s)", gotSource, sourceBalance, gotDestination, destinationBalance)
	}
}

func assertTotalAndNonnegative(t *testing.T, pool *pgxpool.Pool, accounts []string, expected string) {
	t.Helper()
	var total string
	if err := pool.QueryRow(context.Background(), `SELECT sum(balance)::text FROM accounts`).Scan(&total); err != nil {
		t.Fatalf("sum balances: %v", err)
	}
	if !sameNumeric(total, expected) {
		t.Fatalf("total balance %s, want %s", total, expected)
	}
	for _, account := range accounts {
		var negative bool
		if err := pool.QueryRow(context.Background(), `SELECT balance < 0 FROM accounts WHERE id = $1::uuid`, account).Scan(&negative); err != nil {
			t.Fatalf("read account %s: %v", account, err)
		}
		if negative {
			t.Fatalf("account %s has a negative balance", account)
		}
	}
}

func sameNumeric(left, right string) bool {
	leftRat, leftOK := new(big.Rat).SetString(strings.TrimSpace(left))
	rightRat, rightOK := new(big.Rat).SetString(strings.TrimSpace(right))
	return leftOK && rightOK && leftRat.Cmp(rightRat) == 0
}
