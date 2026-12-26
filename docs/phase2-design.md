# Phase 2 design: Sepolia deposits and withdrawals

This is a design only. Phase 2 should start with native Sepolia ETH and one explicitly configured chain. Do not treat testnet ETH as production funds or use this system as production custody. Sepolia's chain ID is `11155111`; the worker must verify `eth_chainId` at startup and before signing or scanning so an endpoint misconfiguration cannot silently switch networks. [Ethereum network reference](https://eips.ethereum.org/EIPS/eip-7876) · [JSON-RPC API](https://ethereum.org/developers/docs/apis/json-rpc/)

## Deposit accounting

### Custody ledger model

Use paired transfers for all customer and custody accounting. Customer, `withdrawal_pending`, and `platform_capital` balances must remain nonnegative. `deposit_address`, `hot_wallet`, and `gas_expense` balances must remain nonpositive. Negative custody balances represent ETH held on-chain; their magnitude is the controlled asset balance. Every posting conserves the ledger sum at zero. Store ETH balances and ledger amounts as `NUMERIC(36,18)`; convert wei to and from this exact decimal representation only at the RPC boundary.

The `external` account is removed. A finalized customer deposit debits that customer's assigned `deposit_address` custody account and credits the customer's account. Sweeps move custody from `deposit_address` to the hot wallet; withdrawals settle from `withdrawal_pending` to the hot wallet. Fees debit `gas_expense` and credit the wallet that paid them. Operator funding debits the hot wallet and credits `platform_capital`; it can never be classified as a customer deposit.

For an incoming deposit of 1 ETH, the posting is:

| Account | Change |
| --- | ---: |
| Assigned deposit address | -1 ETH |
| Customer | +1 ETH |

Reconcile each custody account against its address's on-chain ETH balance, including pending transactions and dust.

Replace the existing `accounts.balance >= 0` check with conditional sign checks. Add kinds `customer`, `withdrawal_pending`, `platform_capital`, `hot_wallet`, `deposit_address`, and `gas_expense`; the first three are nonnegative and the last three nonpositive. Add chain and asset identity to system accounts, unique hot-wallet, gas-expense, and platform-capital accounts per chain/asset, and one deposit-address account per assigned address. Account kinds and ledger entries are immutable after insertion. Scope ledger idempotency keys by entry type.

Add typed entries and references to the ledger table, plus deposit, sweep, withdrawal, and operator-funding records. Enforce account-kind combinations through a trigger or narrowly permissioned posting procedure:

| Entry type | Source kind | Destination kind |
| --- | --- | --- |
| `customer_transfer` | customer | customer |
| `deposit` | deposit_address | customer |
| `withdrawal_reserve` | customer | withdrawal_pending |
| `withdrawal_settle` | withdrawal_pending | hot_wallet |
| `withdrawal_release` | withdrawal_pending | customer |
| `sweep` | hot_wallet | deposit_address |
| `fee` | gas_expense | hot_wallet or deposit_address |
| `operator_funding` | hot_wallet | platform_capital |

The public customer transfer operation must only accept customer accounts. Only the deposit posting path may debit a `deposit_address` into a customer account.

Do not use a deposit-only credit row: it has no balancing custody debit and breaks conservation. Reconcile each negative custody balance with on-chain ETH and reconcile gas expense with receipt fees.

### Worked native ETH example

Amounts are ETH for readability; implementation stores integer wei. `C` is the customer, `D` the deposit address, `H` the hot wallet, `P` platform capital, and `G` gas expense. Every posting is paired, sums to zero, and negative custody balances match on-chain wallet balances.

| Step | Posting | C | D | withdrawal_pending | H | P | G | Sum | On-chain D | On-chain H |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Start | — | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| Deposit 1.0 | `D -> C` 1.0 | 1.0 | -1.0 | 0 | 0 | 0 | 0 | 0 | 1.0 | 0 |
| Sweep sends 0.99; fee 0.01 | `H -> D` 0.99; `G -> D` 0.01 | 1.0 | 0 | 0 | -0.99 | 0 | -0.01 | 0 | 0 | 0.99 |
| Operator funds 0.50 | `H -> P` 0.50 | 1.0 | 0 | 0 | -1.49 | 0.50 | -0.01 | 0 | 0 | 1.49 |
| Reserve withdrawal 0.40 | `C -> withdrawal_pending` 0.40 | 0.60 | 0 | 0.40 | -1.49 | 0.50 | -0.01 | 0 | 0 | 1.49 |
| Withdraw 0.40; fee 0.02 | `withdrawal_pending -> H` 0.40; `G -> H` 0.02 | 0.60 | 0 | 0 | -1.07 | 0.50 | -0.03 | 0 | 0 | 1.07 |

The customer receives the full 0.40 ETH; platform capital funds the hot wallet's gas. `withdrawal_pending` is shown explicitly and is zero after settlement. If another finalized 0.005 ETH arrives but is below the sweep threshold, post `D -> C` 0.005. Balances then are `C=0.605`, `D=-0.005`, `withdrawal_pending=0`, `H=-1.07`, `P=0.50`, `G=-0.03` (sum zero). The 0.005 remains on-chain at D as accounted dust; it is not credited again when eventually swept, and may remain if it cannot cover its own gas.

### Deposit identity and idempotency

For native ETH, use `(chain_id, transaction_hash, transfer_index)` as the unique event identity. A normal top-level native transfer has one value movement, so define `transfer_index = 0`. Credit a deposit only after a successful receipt is available and its inclusion block is finalized. Phase 2's first scanner should credit only top-level transaction value sent directly to an assigned address; do not infer internal contract-call value transfers without a trace-capable node and a separate test plan. Store the destination address, exact ETH amount, inclusion block number/hash, transaction index, receipt status, and observation status. Convert wei to `NUMERIC(36,18)` exactly at the RPC boundary; never use floating point.

If token deposits are added later, identify each event by `(chain_id, transaction_hash, log_index)` and include the token contract address as the asset identity. One transaction can emit multiple transfer logs, so a transaction hash by itself is not enough for tokens. Store and validate the payload on idempotency conflicts just as the Phase 1 transfer path does.

The deposit event row and its ledger posting must be committed in one PostgreSQL transaction. A unique key prevents repeated scans or worker restarts from crediting the same event twice.

## User deposit addresses, hot wallet, and key custody

Create an address record per customer and chain, with a unique normalized `(chain_id, address)` constraint and a reference to the customer account. Keep address assignment immutable after the first deposit; address rotation should create a new address record and preserve the old mapping for late deposits.

Use one explicitly configured hot wallet address as the withdrawal sender. It is controlled by the same-process signer described below. Customer deposit addresses are separate EOAs and are sweep sources; they are not withdrawal senders. Keep a durable address record and per-address nonce state for every deposit EOA, in addition to the hot-wallet nonce allocator.

For the first implementation, expose a signer interface in the worker process (for example, `Address()`, `SignTransaction(...)`, and `SignMessage(...)` only if later needed). Keep key access behind this interface so storage and transaction code do not handle plaintext keys. Generate each secp256k1 private key with an operating-system cryptographic random source. Encrypt it immediately with AES-256-GCM using a master key loaded at startup from an environment secret or platform secret store; store only ciphertext, nonce, key version, public address, and creation metadata in the database. Validate key length and fail startup if the secret is absent or invalid. Do not put keys in source control, configuration files, test fixtures, crash dumps, metrics, or logs. Clear temporary key material after signing. KMS/HSM backed key management and remote signing are future work, not Phase 2 dependencies.

### Sweep policy and recovery

Sweep finalized deposit value from each assigned deposit address into the hot wallet. A sweep is an internal custody movement and must never create a customer deposit credit. The scanner must classify transactions from controlled addresses as operational transactions before applying deposit matching; only qualifying inbound transfers from uncontrolled senders can produce a deposit event. Persist sweep transaction hashes and address ownership so retries remain idempotent.

The sweep amount comes only from the finalized, ledger-recorded custody balance, never from the latest on-chain balance. Reconcile custody against the finalized block state, excluding pending transactions. Each deposit address sends its own sweep transaction and pays gas from its native ETH balance. Calculate the amount as `max(0, abs(finalized ledger balance) - estimated gas - safety buffer)`. Keep one locked durable nonce allocator per `(chain_id, address)` for every deposit address, plus one for the hot wallet. Persist nonce assignment, signed raw transaction, hash, and state before broadcast. On restart, rebroadcast the same bytes or reconcile the known hash; never allocate a replacement nonce because an RPC call timed out. A fee replacement uses the same nonce. Serialize each address's broadcasts independently, so one deposit address cannot create nonce gaps for another. If balance cannot cover gas and leave a positive sweep amount, leave it as accounted dust; do not top it up.

Track states such as `sweep_nonce_assigned`, `sweep_signed`, `sweep_broadcast`, `sweep_included`, `swept`, and `reconcile_required`. A crash after signing resumes with the persisted bytes. If chain nonce state has advanced past an unresolved operation, stop allocation for that address and reconcile before continuing. Reconcile actual fee from the receipt and preserve residual dust in the address account. Keep sweeps excluded from deposit posting even when they appear in scanner ranges.

## Gas accounting

Use explicit system accounts per chain and asset: `hot_wallet` (withdrawal sender and sweep destination), `deposit_address` (one controlled source account per assigned address), `platform_capital` (operator funding), and `gas_expense` (recognized chain fees). Customer accounts remain separate. Custody balances are negative and their magnitude must match on-chain ETH held by that address.

Record each withdrawal's full principal through reserve and settle/release entries; customers receive the full requested amount and platform capital pays gas. On success, settle `withdrawal_pending -> hot_wallet`; record actual fees as `gas_expense -> hot_wallet`. On a reverted finalized withdrawal, release principal and record the actual fee the same way. A fee replacement charges only the final mined transaction's fee.

Reject a withdrawal whose destination matches any address controlled by this system, including customer deposit addresses and the hot wallet. Before signing, check finalized hot-wallet liquidity against the withdrawal amount plus estimated gas and all other in-flight withdrawals and their gas reserves. Do not sign if the available finalized balance cannot cover the aggregate obligation.

The deposit address pays its own sweep gas. Record the sweep as `hot_wallet -> deposit_address` and its fee as `gas_expense -> deposit_address`. Operator funding is `hot_wallet -> platform_capital`, never a customer deposit. There are no gas top-ups or gas_funding accounts.

Keep gas accounting in wei and record transaction hash, sender, nonce, receipt status, gas used, effective gas price, and fee. Use separate balanced postings for principal movement and gas expense. Reconciliation must compare custody account balances with controlled on-chain balances and explain operator funding, sweeps, withdrawals, fees, and dust.

An HD wallet can reduce key-record count and simplify backup, but compromise or loss of the root seed affects every derived address. If chosen later, keep the seed in an HSM/KMS-backed signer and persist the derivation path for each address. Do not commit an HD seed or a development key to the repository.

## Confirmation policy and reorg handling

Use the JSON-RPC `finalized` block tag as the primary deposit credit threshold. Track the number of confirmations as `finalized_height - inclusion_height + 1`, but credit only when the inclusion block is at or below the node's finalized head. Ethereum exposes `safe` and `finalized` tags; finalized blocks are much harder to revert than ordinary head blocks. [JSON-RPC block tags](https://ethereum.org/developers/docs/apis/json-rpc/) · [Ethereum proof-of-stake finality](https://ethereum.org/developers/docs/consensus-mechanisms/pos/)

Credit only when the inclusion block is at or below the RPC `finalized` head. The finalized tag is the single credit threshold; do not add a separate 64-confirmation rule. If an RPC provider cannot serve the finalized tag, keep deposits pending until a provider that can is available rather than silently downgrading to head-only credit. Sepolia uses a permissioned validator set, so this policy is suitable for test workflow design and is not a claim of mainnet-grade economic security. [Ethereum networks](https://ethereum.org/developers/docs/networks/)

Persist every observed block's number, hash, and parent hash, plus each deposit's inclusion block hash. Mark deposits `observed`, `finalized`, or `orphaned`; only `finalized` events may create customer credit. If an unfinalized block is replaced, find the common ancestor, mark its observations orphaned, and scan the replacement branch. A repeated event is harmless because of its unique identity. Do not delete accounting entries to repair an exceptional reorg after credit; freeze affected funds and use an audited compensating entry. A reorg below finalized depth is an incident because an already credited customer may have spent the funds.

### Restart-safe scanner

Do not rely on WebSocket subscriptions as the durable source of truth. Store a per-chain scan cursor with the highest **contiguous fully processed** block number and hash. Fetch blocks (including transactions for native ETH), match recipient addresses, insert observations, and advance the cursor in the same database transaction for each completed range. If a range is incomplete or a request times out, do not advance beyond it.

On startup, compare the stored cursor hash with the canonical block at that height. If it differs, walk stored parent links backward until a canonical ancestor is found, then rescan from the next block. Also rescan a small overlap behind the cursor on every restart; uniqueness makes overlap safe and helps recover from provider indexing delays. Scan sequential ranges from the cursor to the latest/finalized head, applying provider range limits without skipping a block. This makes a restart a continuation of durable work, not a best-effort subscription resume.

## Withdrawals

### Reserve funds before signing

Create an idempotent withdrawal request and reserve the customer's funds in one database transaction by posting `customer -> withdrawal_pending`. Persist an outbox item in that same transaction. The pending account is system-owned and cannot be selected by customer transfers. This prevents an API retry or worker crash from releasing the customer's funds for another transfer while a withdrawal is in flight.

After the on-chain transaction succeeds and reaches the settlement threshold, post `withdrawal_pending -> hot_wallet`. The customer receives the full withdrawal amount; gas is a separate platform expense. If the request is cancelled before broadcast, rejected, or definitively fails on-chain, post `withdrawal_pending -> customer`. Never delete the reservation row or ledger postings. Keep the request, outbox, nonce, signed transaction, and state changes tied to one withdrawal ID.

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

1. Add customer, withdrawal_pending, platform_capital, deposit_address, hot_wallet, and gas_expense kinds; enforce their sign constraints, uniqueness, typed entry mappings, and database account-kind rules.
2. Add deposit event and address tables, idempotent `deposit_address -> customer` posting, and duplicate identity/numeric amount coverage. Keep RPC out of this step with controlled fixture events.
3. Add a read-only Sepolia scanner with chain-ID validation, durable contiguous cursor, block-hash storage, and restart/backfill tests.
4. Add finalized-tag-only credit gating and reorg handling. Verify observations remain uncredited until finalized and orphaned observations do not create postings.
5. Add the in-process signer interface, AES-GCM encrypted key records, and configured hot-wallet address. Keep KMS/HSM integration as future work.
6. Add operator funding through `hot_wallet -> platform_capital` and reconcile funding against hot-wallet chain balance; ensure it cannot invoke deposit crediting.
7. Add withdrawal idempotency, atomic customer-to-pending reservation, outbox, hot-wallet nonce allocation, finalized settlement, and separate platform gas expense postings.
8. Add deposit-address nonce allocators and restart-safe self-funded sweeps. Prove sweeps cannot create deposit credits; reconcile actual fees and residual dust. Finish with operational reconciliation, alerting/runbooks, and a Sepolia end-to-end test using test funds. Keep mainnet support out of scope until custody, limits, and operational controls receive a separate review.
