# Phase 2 design: Sepolia deposits and withdrawals

This is a design only. Phase 2 should start with native Sepolia ETH and one explicitly configured chain. Do not treat testnet ETH as production funds or use this system as production custody. Sepolia's chain ID is `11155111`; the worker must verify `eth_chainId` at startup and before signing or scanning so an endpoint misconfiguration cannot silently switch networks. [Ethereum network reference](https://eips.ethereum.org/EIPS/eip-7876) · [JSON-RPC API](https://ethereum.org/developers/docs/apis/json-rpc/)

## Deposit accounting

### Recommended model: one external account per chain and asset

Keep the paired-transfer accounting model. A deposit posts one transfer from a system external account to the customer's account. The external account is allowed to go negative; customer and other system accounts are not.

For an incoming deposit of 1 ETH, the posting is:

| Account | Change |
| --- | ---: |
| Sepolia ETH external | -1 ETH |
| Customer | +1 ETH |

The external balance represents the ledger's net position against the chain, not a spendable wallet balance. It begins at zero and moves toward zero when a confirmed withdrawal settles. Reconcile it against finalized chain activity and the controlled wallet's on-chain balance; do not use it to determine whether a wallet has enough ETH to pay gas.

The existing `accounts.balance >= 0` check must be replaced with a conditional check. Add an account kind such as `customer`, `external`, and `withdrawal_pending`; require `balance >= 0` unless `kind = 'external'`. Add chain ID and asset identity to system accounts and a partial unique index so there is exactly one external account for each chain/asset pair. A withdrawal pending account remains nonnegative.

Add an entry type and references to the transfer/ledger table. A suitable first set is `customer_transfer`, `deposit`, `withdrawal_reserve`, `withdrawal_settle`, and `withdrawal_release`. Add deposit and withdrawal request tables and nullable foreign keys from ledger entries to those records. Use constraints for local invariants and a database trigger (or a narrowly permissioned posting procedure) for account-kind combinations, since a `CHECK` constraint cannot inspect the kind of another row:

| Entry type | Source kind | Destination kind |
| --- | --- | --- |
| `customer_transfer` | customer | customer |
| `deposit` | external | customer |
| `withdrawal_reserve` | customer | withdrawal_pending |
| `withdrawal_settle` | withdrawal_pending | external |
| `withdrawal_release` | withdrawal_pending | customer |

The public customer transfer operation must only accept customer accounts. Enforce the same rule in the database so a future caller cannot submit a `customer_transfer` from a system account. Only the deposit posting path may debit the external account into a customer account. This keeps an external account from being used as a source for user transfers while still allowing deposits to credit customers.

This is preferable to a deposit-only credit row: a deposit-only row has no balancing account and breaks the ledger's conservation invariant. A separate deposit journal could be made sound, but it would still need a corresponding external/clearing posting to reconcile customer liabilities against chain assets. The external account makes that balancing leg explicit. Its trade-off is that the negative balance is an accounting position and must never be confused with actual wallet liquidity.

### Deposit identity and idempotency

For native ETH, use `(chain_id, transaction_hash, transfer_index)` as the unique event identity. A normal top-level native transfer has one value movement, so define `transfer_index = 0`. Phase 2's first scanner should credit only top-level transaction value sent directly to an assigned address; do not infer internal contract-call value transfers without a trace-capable node and a separate test plan. Store the destination address, amount in wei (or exact 18-place decimal ETH), inclusion block number/hash, transaction index, and observation status as well. Never use a floating-point amount.

If token deposits are added later, identify each event by `(chain_id, transaction_hash, log_index)` and include the token contract address as the asset identity. One transaction can emit multiple transfer logs, so a transaction hash by itself is not enough for tokens. Store and validate the payload on idempotency conflicts just as the Phase 1 transfer path does.

The deposit event row and its ledger posting must be committed in one PostgreSQL transaction. A unique key prevents repeated scans or worker restarts from crediting the same event twice.

## User deposit addresses and key custody

Create an address record per customer and chain, with a unique normalized `(chain_id, address)` constraint and a reference to the customer account. Keep address assignment immutable after the first deposit; address rotation should create a new address record and preserve the old mapping for late deposits.

For the first implementation, generate each secp256k1 private key with an operating-system cryptographic random source inside a dedicated signer process. Envelope-encrypt it immediately with a KMS or HSM managed key, and store only ciphertext, key version, public address, and derivation/creation metadata in the database. The signer should have narrowly scoped decrypt/sign access; the API and scanner should not. Avoid returning private keys from an API. Do not put keys in source control, configuration files, test fixtures, crash dumps, metrics, or logs. Clear temporary key material as soon as the signing operation finishes.

An HD wallet can reduce key-record count and simplify backup, but compromise or loss of the root seed affects every derived address. If chosen later, keep the seed in an HSM/KMS-backed signer and persist the derivation path for each address. Do not commit an HD seed or a development key to the repository.

## Confirmation policy and reorg handling

Use the JSON-RPC `finalized` block tag as the primary deposit credit threshold. Track the number of confirmations as `finalized_height - inclusion_height + 1`, but credit only when the inclusion block is at or below the node's finalized head. Ethereum exposes `safe` and `finalized` tags; finalized blocks are much harder to revert than ordinary head blocks. [JSON-RPC block tags](https://ethereum.org/developers/docs/apis/json-rpc/) · [Ethereum proof-of-stake finality](https://ethereum.org/developers/docs/consensus-mechanisms/pos/)

Require at least 64 canonical confirmations as an additional minimum when the event is eligible for credit. At Ethereum's nominal 12-second slot cadence, 64 slots are about 13 minutes; missed slots can make wall-clock time longer. This is a conservative operational floor, not a substitute for checking `finalized`. If an RPC provider cannot serve the finalized tag, keep deposits pending until a provider that can is available rather than silently downgrading to head-only credit. Sepolia uses a permissioned validator set, so this policy is suitable for test workflow design and is not a claim of mainnet-grade economic security. [Ethereum networks](https://ethereum.org/developers/docs/networks/)

Persist every observed block's number, hash, and parent hash, plus each deposit's inclusion block hash. Mark deposits `observed`, `finalized`, or `orphaned`; only `finalized` events may create customer credit. If an unfinalized block is replaced, find the common ancestor, mark its observations orphaned, and scan the replacement branch. A repeated event is harmless because of its unique identity. Do not delete accounting entries to repair an exceptional reorg after credit; freeze affected funds and use an audited compensating entry. A reorg below finalized depth is an incident because an already credited customer may have spent the funds.

### Restart-safe scanner

Do not rely on WebSocket subscriptions as the durable source of truth. Store a per-chain scan cursor with the highest **contiguous fully processed** block number and hash. Fetch blocks (including transactions for native ETH), match recipient addresses, insert observations, and advance the cursor in the same database transaction for each completed range. If a range is incomplete or a request times out, do not advance beyond it.

On startup, compare the stored cursor hash with the canonical block at that height. If it differs, walk stored parent links backward until a canonical ancestor is found, then rescan from the next block. Also rescan a small overlap behind the cursor on every restart; uniqueness makes overlap safe and helps recover from provider indexing delays. Scan sequential ranges from the cursor to the latest/finalized head, applying provider range limits without skipping a block. This makes a restart a continuation of durable work, not a best-effort subscription resume.

## Withdrawals

### Reserve funds before signing

Create an idempotent withdrawal request and reserve the customer's funds in one database transaction by posting `customer -> withdrawal_pending`. Persist an outbox item in that same transaction. The pending account is system-owned and cannot be selected by customer transfers. This prevents an API retry or worker crash from releasing the customer's funds for another transfer while a withdrawal is in flight.

After the on-chain transaction succeeds and reaches the settlement threshold, post `withdrawal_pending -> external`. If the request is cancelled before broadcast, rejected, or definitively fails on-chain, post `withdrawal_pending -> customer`. Never delete the reservation row or ledger postings. Keep the request, outbox, nonce, signed transaction, and state changes tied to one withdrawal ID.

### Durable state and crash points

Persist states such as `queued`, `nonce_assigned`, `signed`, `broadcast`, `included`, `settled`, `release_pending`, and `released`, with the chain ID, destination, amount, nonce, transaction hash(es), block hash, and timestamps. State transitions must be conditional and idempotent.

- Crash after reservation but before signing: the durable outbox item is picked up after restart; funds stay reserved.
- Crash after signing but before broadcast: persist the signed raw transaction before any broadcast attempt. Restart broadcasts those exact bytes.
- Crash after broadcast but before recording success: look up the persisted transaction hash and rebroadcast the same raw bytes if needed. A provider timeout is ambiguous, not proof of failure.
- Reorg after inclusion: keep the withdrawal pending and re-check canonical inclusion. Do not settle it until the chosen finality threshold is reached.
- Reverted transaction: it consumes a nonce and gas but does not transfer the requested ETH. Once the failed receipt is canonical/final under policy, release the reserved customer amount; account for gas separately as an operational expense.

### Nonce management

Maintain one durable nonce allocator row per `(chain_id, sender_address)`. In a database transaction, lock that row, allocate the next nonce, and bind it to exactly one withdrawal. Persist the nonce before asking the signer to sign. Initially serialize broadcasts per sender address; this avoids gaps and simplifies recovery. The node's `latest` and `pending` nonce counts are reconciliation signals, not the application's only source of truth, because provider mempool views can differ.

Store the signed raw transaction and hash before broadcasting. If the RPC response is lost, query by hash and rebroadcast the exact same bytes. A fee replacement must use the same nonce, be recorded as another candidate hash for the same withdrawal, and follow a bounded policy. Never allocate a new nonce just because the previous broadcast timed out. If the chain's latest nonce has advanced past an unresolved withdrawal, stop automatic allocation and reconcile whether that nonce was consumed by this request or another transaction.

## Small implementation order

1. Add account kinds, conditional balance constraints, system-account uniqueness, typed ledger entries, and database-enforced account-kind rules. Test existing transfers and prove customer calls cannot move funds from or to system accounts.
2. Add deposit event and address tables, idempotent deposit posting, and tests for duplicate event identity and numeric amount handling. Keep RPC out of this step by inserting controlled fixture events.
3. Add a read-only Sepolia scanner with chain-ID validation, durable contiguous cursor, block-hash storage, and restart/backfill tests.
4. Add finality gating and reorg simulation tests. Verify observed deposits never credit early and orphaned observations do not create postings.
5. Add customer address generation and encrypted key records behind a signer boundary. Test address uniqueness, encryption/decryption permissions, and prove secrets never appear in logs or API responses.
6. Add withdrawal request idempotency and atomic customer-to-pending reservation with an outbox. Test duplicate requests, insufficient funds, cancellation, and release.
7. Add the durable nonce allocator and signer/broadcaster. Test crashes at each state boundary, ambiguous RPC timeouts, repeated broadcasts, fee replacement, and nonce reconciliation.
8. Add finalized withdrawal settlement, operational reconciliation, alerting/runbooks, and a Sepolia end-to-end test using test funds. Keep mainnet support out of scope until custody, limits, and operational controls receive a separate review.
