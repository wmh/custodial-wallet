# Architecture

**English** · [中文](architecture.zh.md)

Companion docs: [README](../README.md) (build/run) · [Operations](operations.md)
(step-by-step commands) · [Future improvements](improvements.md).

---

## 1. What it is

A **custodial wallet**: integrators (exchanges or other services) outsource the
on-chain custody and movement of funds to this system. They only talk to an API;
keys, signing, chain scanning, and bookkeeping are handled internally.

Three actors:

- **Integrator** — holds `api_key`/`secret`, calls `/api/v1/*` (HMAC-signed).
- **Operator** — uses the `/admin` console for maintenance (accounts, rescans, audits).
- **System** — the API service + the chain scanner.

---

## 2. Ports: four seams of isolation

The core never touches infrastructure directly; it depends on four interfaces
(`internal/port`). Today they are in-process; each can become a standalone
service without changing the core flows.

```
        Integrator API (/api/v1, HMAC)        Ops console (/admin, internal)
                    │                                  │
        ┌───────────┴──────────────────────────────────┴──────────┐
        │                 Core services (Go, one process)          │
        │   wallet · withdraw · indexer · concentration · ...      │
        └──┬─────────────┬───────────────┬──────────────┬─────────┘
           │             │               │              │
      ┌────▼───┐   ┌─────▼────┐   ┌──────▼──────┐  ┌────▼─────┐
      │ Signer │   │  Chain   │   │DepositIngest│  │RiskEngine│   ← Ports
      ├────────┤   ├──────────┤   ├─────────────┤  ├──────────┤
      │local   │   │go-ethereum│  │ in-process  │  │RuleEngine│   ← today
      │AES-GCM │   │  (EVM)    │  │ +HTTP ingest│  │ (limits) │
      ├────────┤   ├──────────┤   ├─────────────┤  ├──────────┤
      │tss-lib │   │per-chain  │  │ Kafka / any │  │velocity, │   ← future
      │MPC+KMS │   │BTC/Tron.. │  │ language    │  │SDN, multi│
      └────────┘   └──────────┘   └─────────────┘  └──────────┘
                         │
                    ┌────▼────┐  one MySQL DB: accounts, addresses, wallet_keys,
                    │  MySQL  │  coins, balances, deposits, withdrawals,
                    └─────────┘  transactions, ledger_entries, concentrations,
                                 scan_cursors, webhook_deliveries
```

| Port | Responsibility | Today | Future |
|------|----------------|-------|--------|
| `Signer` | key custody + signing | local secp256k1, AES-GCM encrypted in MySQL | tss-lib MPC + KMS / Nitro Enclave |
| `Chain` | build / broadcast / query | go-ethereum (EVM) | per-chain adapters (BTC/Tron/Solana…) |
| `DepositIngestor` | scanner → ledger boundary | in-process + HTTP `/ingest/*` | other-language scanners / Kafka |
| `RiskEngine` | allow + signing decision | `RuleEngine` (per-coin limits) | velocity, SDN/AML, multi-sig routing |

Two binaries share the same services and DB:

- **`cmd/api`** — integrator API + internal/console API + withdrawal orchestration.
- **`cmd/indexer`** — continuous scanner (block-by-block, confirmations, settlement, concentration advance, reorg checks).

> **Different chains, different scanner languages:** the scanner↔ledger boundary
> is `DepositIngestor`, exposed over `POST /internal/v1/ingest/*` with a stable
> JSON contract. The Go EVM indexer uses it in-process; a Rust/Node scanner for
> another chain just POSTs the same events — the core is unchanged.

---

## 3. Core flows

### A. Create a custodial address

```
POST /api/v1/addresses {chain[, type]}
  → wallet.CreateAddress
  → Signer.CreateAccount   — generate secp256k1 key
                           — encrypt private key with the KEK (AES-GCM) → wallet_keys
                           — return the address (derived from the public key)
  → write addresses (owned by this account)
  → return 0x… to the integrator
```

The private key **never leaves the Signer**; callers only get an address.
`type` is `deposit` (per-user), `hot` (funds withdrawals / sweep destination),
or `fee` (funds gas for ERC20 sweeps).

### B. Deposit (scan → credit)

```
indexer (continuous) or operator rescan (block / tx)
  1. fetch the watched address set (all our addresses)
  2. Chain.ScanBlock/ScanTx → native ETH transfers + ERC20 Transfer logs
  3. keep transfers whose `to` ∈ our addresses
  4. skip transfers whose `from` ∈ our addresses (internal movement, not a deposit)
  5. coins maps contract → known coin (USDC…); native → ETH
  6. DepositIngestor.RecordDeposit → deposits(status=detected), unique on chain+tx+log_index
  7. UpdateConfirmations(confs = head - block + 1)
       confs < threshold  → just update the count
       confs ≥ threshold  → status=confirmed + balances.amount += amount   ← credit
```

Crediting happens once, on first reaching the threshold; rescanning never
double-credits.

### C. Withdrawal

```
POST /api/v1/withdrawals {client_withdraw_id, chain, coin, to, amount}
  1. validate the destination address; idempotency on (account, client_withdraw_id)
  2. pick a funded source address + lock the amount (available = amount − locked)
  3. RiskEngine.Evaluate → approve + signing method (per-coin single/daily limits)
  4. if `to` is a same-account address → internal book transfer (no chain tx) — see E
  5. Chain.BuildTransfer → nonce / gas / EIP-1559
     pre-check the source has enough native coin for gas
  6. Signer.SignDigest(from, hash) → 65-byte signature
  7. Chain.Broadcast → tx_hash; write transactions + withdrawals(status=sent)
       ↓ later settled by the indexer / rescan-tx
  8. confs ≥ threshold → withdrawals=confirmed
       fee = gasUsed × effectiveGasPrice (from the receipt)
       balances(coin):   amount −= value, locked −= value      ← settle principal
       balances(native): amount −= fee                          ← settle gas fee
       reverted on-chain → withdrawals=failed, release lock, but still charge fee
```

`locked` keeps "broadcast-but-unconfirmed" funds from being reused. **Fee
accounting:** the principal is debited from the withdrawn coin and gas always
from the native coin; when the coin *is* native, both land on the same balance,
netting to `value + fee`. The actual fee is parsed from the receipt and stored
in `transactions.gas_used/fee_paid`.

**Stuck transactions** (gas too low) can be bumped — replace-by-fee: same nonce,
+25% fees, re-signed and re-broadcast.

### D. Concentration (sweeping)

Move scattered deposits into the account's `hot` wallet.

- **Native** — one step: deposit address pays its own gas and sends `balance − gas`.
- **ERC20 (gas-station, two steps)** — the `fee` wallet sends native gas to the deposit address; once that confirms, the deposit address sweeps the token to the hot wallet.

State machine: `pending → [gas_funding → gas_funded] → sweeping → success`.
The indexer advances it; ledger entries are `concentration_*` and `gas_fund_*`.

### E. Internal transfer (netting)

When a withdrawal's destination is **another address of the same account**, no
on-chain transaction is needed — the balance moves on the books instantly
(`sign_method=internal`, ledger `internal_out`/`internal_in`), with no gas. The
total custody is unchanged.

---

## 4. Reconcile and the audit ledger

Normal rescans are insert-once / settle-once. To correct already-booked entries
after a logic fix, rescan with `reconcile=true`: it takes on-chain truth as
authoritative and applies only the **delta** (`target − already-applied`) — an
idempotent reverse-and-reapply. Deposits update their amount and adjust the
balance; withdrawals back-charge a previously-missed fee without re-debiting the
principal.

**Every** balance mutation (credit, lock, release, debit, fee, reconcile,
reorg, manual correction) goes through one primitive, `store.AddBalance`, which
writes one **`ledger_entries`** row (signed delta, balance-after, reason, the
related deposit/withdrawal, tx). This append-only trail reconstructs balance
history and shows exactly what each rescan changed.

---

## 5. Reorg handling

The continuous scanner stores the hash of each scanned block
(`scan_cursors.last_block_hash`) and checks the next block's parent hash for
continuity. On a mismatch it rolls the cursor back `reorg_depth` blocks and
re-scans the canonical chain. Each tick also re-verifies recently-confirmed
deposits: if a credited tx is no longer on-chain it reverses the credit
(`deposit_reorg` ledger entry, deposit marked failed); if it merely moved to
another block, the recorded block is updated.

---

## 6. Webhooks

If an account sets a `callback_url`, the system POSTs signed events
(`deposit.confirmed`, `withdrawal.sent/confirmed/failed/internal`) to it. The
body is HMAC-SHA256 signed with the account's secret (same scheme as request
signing). Delivery is asynchronous with retries and recorded in
`webhook_deliveries`.

---

## 7. State machines & component map

**Deposit** `deposits.status`

```
detected ──(confs ≥ threshold)──▶ confirmed     ← credited here
        └────(tx dropped by reorg)────▶ failed   ← credit reversed
```

**Withdrawal** `withdrawals.status`

```
pending ─lock/sign/broadcast─▶ sent ─(confs ≥ threshold)─▶ confirmed   ← settle
   │                                                                    └▶ failed (release lock)
   └─ same-account destination ───────────────────────────▶ confirmed (internal, no chain tx)
```

**Balances** `balances`

```
amount        = confirmed, available
locked_amount = reserved by an in-flight withdrawal
spendable     = amount − locked_amount
```

**Action → port → tables**

| Action | Service | Port(s) | Writes |
|--------|---------|---------|--------|
| Create address | wallet | Signer | addresses, wallet_keys |
| Scan & credit deposit | indexer | Chain + DepositIngestor | deposits, balances, ledger_entries |
| Withdraw | withdraw | Risk + Chain + Signer | withdrawals, transactions, balances, ledger_entries |
| Settle / reorg | indexer | Chain | deposits / withdrawals / balances / ledger_entries |
| Concentrate | concentration | Chain + Signer | concentrations, balances, ledger_entries |
| Webhook | webhook | — | webhook_deliveries |

---

## 8. In one sentence

**Integrator gets an address → a user funds it → the scanner credits it once
confirmed → the integrator requests a withdrawal → the system signs and
broadcasts → the scanner settles it.** The three most sensitive parts — keys,
scanning, risk — are isolated behind ports, so each can later be replaced with
MPC/KMS, other-language scanners, or a real risk engine without touching the
core flows.
