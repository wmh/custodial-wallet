# Future improvements & known limitations

**English** · [中文](improvements.zh.md)

This is a readable reference implementation, not a production system. The core
flows are complete and tested, but several areas are deliberately simplified.
Each item below notes **what exists today** and **the seam reserved for the
upgrade**, so the project can be hardened incrementally without re-architecting.

> Not professionally security-audited. Do not run as-is with real funds.

## Security

- **Key custody (MPC/TSS + KMS/HSM).** Today private keys are secp256k1, AES-GCM
  encrypted under a single KEK from config (`internal/signer.LocalSigner`,
  `internal/crypto`). The KEK is a single point of compromise. *Seam:* the
  `port.Signer` interface — swap `LocalSigner` for a remote signer that keeps key
  shares in an enclave / KMS and signs via threshold MPC (`tss-lib`). The core
  already signs by digest, which generalizes to MPC.
- **HD wallets.** Each address is an independent random key, so backup/recovery
  means N keys rather than one seed. *Seam:* still inside `Signer.CreateAccount`
  — derive from a master seed (BIP-32/44) and store the path instead of N keys.
- **Key rotation / disaster recovery.** No re-encryption or recovery tooling.
- **API rate limiting.** The integrator API has no per-key rate limiting.
- **Admin API authentication.** The `/internal/v1/*` and `/admin` endpoints have
  no auth and must be bound to localhost / an internal network. Adding a bearer
  token or mTLS plus an operator audit log is an easy hardening step.
- **Live-account secret handling.** Secrets are KEK-encrypted (reversible so the
  server can verify HMACs). For true non-recoverability, move to asymmetric
  request signing (client holds a private key; server stores only the public key).

## Workflow

- **Multi-sig / approval.** Withdrawals are auto-signed by the hot key; there is
  no human/multi-party approval step. *Seam:* `RiskEngine` can already return
  `SignManual`; the withdraw flow leaves such requests pending — wire an approval
  service and a multi-sig signer.
- **Cold-wallet tiering.** All funds are hot. No warm/cold split or threshold-based
  movement to cold storage.
- **Cross-account internal settlement.** Internal (book-only) transfers are limited
  to the same account; a netting layer across accounts would need explicit
  authorization rules.

## Reliability

- **High availability / multiple instances.** Nonce sequencing uses an in-process
  mutex (`internal/withdraw`), and the indexer assumes a single scanner. Running
  multiple instances needs distributed locks / leader election and a shared nonce
  allocator.
- **Versioned migrations.** Schema is created with GORM `AutoMigrate`; there are no
  versioned, reversible migrations. Adopt a migration tool before production.
- **Deeper reorg strategy.** Reorg detection rolls back `reorg_depth` and reverses
  dropped **deposit** credits. The symmetric **withdrawal** case — a settled
  withdrawal whose tx is dropped by a reorg — is not yet reversed; reversing a
  delta-settled withdrawal cleanly is non-trivial. Very deep reorgs and chains with
  probabilistic finality also need finality-aware crediting.
- **Atomic / reliable broadcast.** Today the on-chain tx is broadcast *before* the
  DB record is written, at four sites (`withdraw.signAndBroadcast`, `withdraw.Bump`,
  `concentration.startNativeSweep`, `concentration.sendERC20Sweep`). A crash between
  broadcast and the write orphans the tx (no hash to track), which rescan cannot
  recover, and the funds may already have moved. *Recommended design:* persist the
  **deterministic signed-tx hash** (and the raw signed bytes) *before* broadcasting,
  then let the indexer reconcile by that hash (an outbox / at-least-once broadcast).
  Note this also changes broadcast-error handling: a failed broadcast can no longer
  auto-fail the request (the tx may have propagated) — it becomes a "stuck" item
  resolved by the reconciler / operator. The four sites are flagged in code.
- **Dropped-tx / mempool monitoring & bump ceiling.** Stuck txs are bumped manually
  (+25% per bump) with no automatic mempool monitoring, cancel-tx, or replacement
  detection across the original and bumped hashes. Repeated bumps also have no
  gas-price ceiling — a `max_gas_fee_cap` config is the intended guard.

## Operations & observability

- **Metrics / tracing / structured logs.** Logging is plain `log.Printf`; no
  Prometheus metrics, tracing, or structured logs.
- **Alerting.** No alerts for low `fee`/`hot` wallet gas balance, scanner lag, or
  webhook delivery failures.
- **Gas auto-top-up.** ERC20 concentration needs the fee wallet funded with native
  coin; there is no automatic top-up.
- **Webhook dead-letter / replay.** Failed webhooks are retried 3× then logged; no
  dead-letter queue or manual replay endpoint.

## Chains

- **EVM + Solana ship.** *Seam:* `port.Chain` — add more adapters (BTC/Tron/etc.);
  the `DepositIngestor` HTTP boundary also lets a different-language scanner feed
  deposits without a Go adapter.
- **Per-chain tuning.** Confirmation thresholds and reorg depth are simple config
  values; some chains need finality gadgets or different models (UTXO, account
  abstraction).
- **Solana ATA-rent ledger drift.** When an SPL sweep/withdrawal creates the
  recipient's associated token account, the ~0.002 SOL rent is paid by the fee
  payer but is *not* part of `meta.fee`, so it isn't ledgered — a small one-time
  drift per new (owner, mint) ATA. Fix by reading the fee payer's on-chain SOL
  delta, or by pre-creating hot/sweep ATAs out of band.
- **Solana SPL sender attribution is best-effort.** Deposit `from` is taken from
  the token account whose balance decreased; multi-hop or CPI transfers may not
  resolve a precise sender (it only affects the informational `from`, not credit).
- **Solana reorg path is dead code.** Scanning at `finalized` means the
  parent-hash reorg/`reverseDroppedDeposits` machinery never fires; it's kept for
  the EVM path but could be gated off per chain kind.

## Smaller cleanups

- Read on-chain balances directly when sweeping (currently uses ledger balances;
  `Chain.NativeBalance/TokenBalance` exist and could drive dust-precise sweeps).
- Surface concentration gas accounting per fee wallet (a dedicated fee-balance
  report).
- Pagination on list endpoints (currently capped at 200 rows).
