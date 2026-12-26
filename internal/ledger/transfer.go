// Package ledger implements atomic, idempotent account transfers.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalidRequest      = errors.New("invalid transfer request")
	ErrInvalidAmount       = errors.New("invalid transfer amount")
	ErrSelfTransfer        = errors.New("source and destination accounts must differ")
	ErrAccountNotFound     = errors.New("account not found")
	ErrNonCustomerAccount  = errors.New("transfers require customer accounts")
	ErrInsufficientFunds   = errors.New("insufficient funds")
	ErrIdempotencyConflict = errors.New("idempotency key already used with a different payload")
)

// TransferRequest describes a transfer. Amount must be a plain positive
// decimal string with at most 18 integer and 18 fractional digits.
type TransferRequest struct {
	IdempotencyKey       string
	SourceAccountID      string
	DestinationAccountID string
	Amount               string
}

// TransferResult is the persisted ledger entry returned for both a new
// transfer and an idempotent replay.
type TransferResult struct {
	ID                   string
	IdempotencyKey       string
	EntryType            string
	SourceAccountID      string
	DestinationAccountID string
	Amount               string
	CreatedAt            time.Time
}

// Transfer atomically moves funds between two accounts. A repeated
// idempotency key with the same payload returns the original ledger entry.
func Transfer(ctx context.Context, pool *pgxpool.Pool, req TransferRequest) (TransferResult, error) {
	if pool == nil || strings.TrimSpace(req.IdempotencyKey) == "" {
		return TransferResult{}, ErrInvalidRequest
	}
	sourceID, ok := canonicalUUID(req.SourceAccountID)
	if !ok {
		return TransferResult{}, fmt.Errorf("source account ID: %w", ErrInvalidRequest)
	}
	destinationID, ok := canonicalUUID(req.DestinationAccountID)
	if !ok {
		return TransferResult{}, fmt.Errorf("destination account ID: %w", ErrInvalidRequest)
	}
	if sourceID == destinationID {
		return TransferResult{}, ErrSelfTransfer
	}
	if !validAmount(req.Amount) {
		return TransferResult{}, ErrInvalidAmount
	}

	canonicalReq := TransferRequest{
		IdempotencyKey:       req.IdempotencyKey,
		SourceAccountID:      sourceID,
		DestinationAccountID: destinationID,
		Amount:               req.Amount,
	}
	var result TransferResult
	err := withRetry(ctx, func(ctx context.Context) error {
		var err error
		result, err = transferAttempt(ctx, pool, canonicalReq)
		return err
	})
	if err != nil {
		return TransferResult{}, err
	}
	return result, nil
}

func transferAttempt(ctx context.Context, pool *pgxpool.Pool, req TransferRequest) (TransferResult, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return TransferResult{}, mapAccountError(err)
	}
	defer tx.Rollback(ctx)

	firstID, secondID := req.SourceAccountID, req.DestinationAccountID
	if secondID < firstID {
		firstID, secondID = secondID, firstID
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, balance::text, kind
		FROM accounts
		WHERE id IN ($1::uuid, $2::uuid)
		ORDER BY id
		FOR NO KEY UPDATE`, firstID, secondID)
	if err != nil {
		return TransferResult{}, mapAccountError(err)
	}
	balances := make(map[string]string, 2)
	kinds := make(map[string]string, 2)
	for rows.Next() {
		var id, balance, kind string
		if err := rows.Scan(&id, &balance, &kind); err != nil {
			rows.Close()
			return TransferResult{}, err
		}
		balances[id] = balance
		kinds[id] = kind
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return TransferResult{}, rowsErr
	}
	sourceBalance, sourceFound := balances[req.SourceAccountID]
	_, destinationFound := balances[req.DestinationAccountID]
	if !sourceFound || !destinationFound {
		return TransferResult{}, ErrAccountNotFound
	}
	if kinds[req.SourceAccountID] != "customer" || kinds[req.DestinationAccountID] != "customer" {
		return TransferResult{}, ErrNonCustomerAccount
	}

	result, replay, err := claimOrReplay(ctx, tx, req)
	if err != nil {
		return TransferResult{}, mapAccountError(err)
	}
	if replay {
		if err := tx.Commit(ctx); err != nil {
			return TransferResult{}, mapAccountError(err)
		}
		return result, nil
	}
	if !decimalAtLeast(sourceBalance, req.Amount) {
		return TransferResult{}, ErrInsufficientFunds
	}

	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance - $1::numeric WHERE id = $2::uuid`, req.Amount, req.SourceAccountID); err != nil {
		return TransferResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance + $1::numeric WHERE id = $2::uuid`, req.Amount, req.DestinationAccountID); err != nil {
		return TransferResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return TransferResult{}, err
	}
	return result, nil
}

func claimOrReplay(ctx context.Context, tx pgx.Tx, req TransferRequest) (TransferResult, bool, error) {
	result, err := scanResult(tx.QueryRow(ctx, `
		INSERT INTO ledger_entries (entry_type, idempotency_key, source_account_id, destination_account_id, amount)
		VALUES ('customer_transfer', $1, $2::uuid, $3::uuid, $4::numeric)
		ON CONFLICT (entry_type, idempotency_key) DO NOTHING
		RETURNING id::text, idempotency_key, entry_type, source_account_id::text,
		          destination_account_id::text, amount::text, created_at`,
		req.IdempotencyKey, req.SourceAccountID, req.DestinationAccountID, req.Amount))
	if err == nil {
		return result, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return TransferResult{}, false, err
	}

	// Under READ COMMITTED this statement gets a fresh snapshot after the
	// conflicting insert has committed.
	result, err = scanResult(tx.QueryRow(ctx, `
		SELECT id::text, idempotency_key, entry_type, source_account_id::text,
		       destination_account_id::text, amount::text, created_at
		FROM ledger_entries
		WHERE entry_type = 'customer_transfer'
		  AND idempotency_key = $1
		  AND source_account_id = $2::uuid
		  AND destination_account_id = $3::uuid
		  AND amount = $4::numeric`,
		req.IdempotencyKey, req.SourceAccountID, req.DestinationAccountID, req.Amount))
	if errors.Is(err, pgx.ErrNoRows) {
		return TransferResult{}, false, ErrIdempotencyConflict
	}
	return result, true, err
}

func scanResult(row pgx.Row) (TransferResult, error) {
	var result TransferResult
	err := row.Scan(
		&result.ID,
		&result.IdempotencyKey,
		&result.EntryType,
		&result.SourceAccountID,
		&result.DestinationAccountID,
		&result.Amount,
		&result.CreatedAt,
	)
	return result, err
}

func mapAccountError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return fmt.Errorf("%w: %v", ErrAccountNotFound, err)
	}
	return err
}

func validAmount(amount string) bool {
	if amount == "" {
		return false
	}
	parts := strings.Split(amount, ".")
	if len(parts) > 2 || len(parts[0]) == 0 || len(parts[0]) > 18 {
		return false
	}
	for _, digit := range parts[0] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	if len(parts) == 2 {
		if len(parts[1]) == 0 || len(parts[1]) > 18 {
			return false
		}
		for _, digit := range parts[1] {
			if digit < '0' || digit > '9' {
				return false
			}
		}
	}
	for _, digit := range amount {
		if digit >= '1' && digit <= '9' {
			return true
		}
	}
	return false
}

func canonicalUUID(value string) (string, bool) {
	if len(value) != 36 {
		return "", false
	}
	for i, char := range value {
		switch i {
		case 8, 13, 18, 23:
			if char != '-' {
				return "", false
			}
		default:
			if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
				return "", false
			}
		}
	}
	return strings.ToLower(value), true
}

func decimalAtLeast(left, right string) bool {
	leftRat, ok := new(big.Rat).SetString(left)
	if !ok {
		return false
	}
	rightRat, ok := new(big.Rat).SetString(right)
	return ok && leftRat.Cmp(rightRat) >= 0
}
