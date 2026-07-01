# 架構

[English](architecture.md) · **中文**

延伸閱讀：[README](../README.zh.md)（建置/執行）· [運營手冊](operations.zh.md)（操作指令）· [可優化項](improvements.zh.md)。

---

## 1. 系統定位

一個**託管錢包**：交易所/接入方把資產的「鏈上保管 + 收發」外包給這套系統。
接入方只透過 API 操作，私鑰、簽名、掃鏈、記帳全由系統負責。

三個角色：

- **接入方（Integrator）**：持 `api_key`/`secret` 呼叫 `/api/v1/*`（HMAC 簽章）。
- **運營（Operator）**：用 `/admin` 控制台做維運（建帳號、補掃、查帳）。
- **系統**：API 服務 + 掃鏈服務。

---

## 2. Ports：四個隔離接縫

核心不直接碰底層，而是透過四個介面（`internal/port`）。現在是同進程，未來可換成獨立服務而不動核心流程。

```
        接入方 API (/api/v1, HMAC)          運營控制台 (/admin, 內網)
                    │                                  │
        ┌───────────┴──────────────────────────────────┴──────────┐
        │                 核心服務 (Go, 單進程)                      │
        │   wallet · withdraw · indexer · concentration · ...      │
        └──┬─────────────┬───────────────┬──────────────┬─────────┘
           │             │               │              │
      ┌────▼───┐   ┌─────▼────┐   ┌──────▼──────┐  ┌────▼─────┐
      │ Signer │   │  Chain   │   │DepositIngest│  │RiskEngine│   ← Ports
      ├────────┤   ├──────────┤   ├─────────────┤  ├──────────┤
      │本機金鑰 │   │go-ethereum│  │ in-process  │  │RuleEngine│   ← 現在
      │AES-GCM │   │  (EVM)    │  │ +HTTP ingest│  │（限額）   │
      ├────────┤   ├──────────┤   ├─────────────┤  ├──────────┤
      │tss-lib │   │各鏈adapter│  │ Kafka/異語言│  │速度/SDN/ │   ← 未來
      │MPC+KMS │   │BTC/Tron.. │  │  掃鏈程式   │  │多簽      │
      └────────┘   └──────────┘   └─────────────┘  └──────────┘
                         │
                    ┌────▼────┐  單一 MySQL：accounts, addresses, wallet_keys,
                    │  MySQL  │  coins, balances, deposits, withdrawals,
                    └─────────┘  transactions, ledger_entries, concentrations,
                                 scan_cursors, webhook_deliveries
```

| Port | 職責 | 現在 | 未來 |
|------|------|------|------|
| `Signer` | 金鑰託管 + 簽名 | 本機 secp256k1（EVM）+ ed25519（Solana），AES-GCM 加密存 MySQL | tss-lib MPC + KMS / Nitro Enclave |
| `Chain` | 建交易/廣播/查詢 | go-ethereum（EVM）+ solana-go（Solana） | 更多各鏈 adapter（BTC/Tron…） |
| `DepositIngestor` | 掃鏈→帳本邊界 | in-process + HTTP `/ingest/*` | 異語言掃鏈 / Kafka |
| `RiskEngine` | 放行 + 簽名決策 | `RuleEngine`（各幣限額） | 速度限制、SDN/AML、多簽路由 |

兩個 binary 共用同一服務與 DB：

- **`cmd/api`**：整合方 API + 內部/控制台 API + 提幣編排。
- **`cmd/indexer`**：常駐掃鏈（逐塊掃、確認數、結算、推進歸集、reorg 檢查）。

> **「不同鏈用不同語言掃鏈」如何達成**：掃鏈與帳本之間的邊界是 `DepositIngestor`，以 `POST /internal/v1/ingest/*` + 穩定 JSON 合約實作。Go EVM indexer 走它（in-process），用 Rust/Node 寫的掃鏈程式只要 POST 同樣事件即可入帳，核心不變。

---

## 3. 核心流程

### A. 產生代管地址

```
POST /api/v1/addresses {chain[, type]}
  → wallet.CreateAddress
  → Signer.CreateAccount   — 依鏈類型產私鑰（secp256k1→EVM hex 地址；ed25519→Solana base58 地址）
                           — 私鑰用 KEK 做 AES-GCM 加密 → 存 wallet_keys（含 scheme）
                           — 回傳地址（由公鑰推導）
  → 寫 addresses（歸屬此帳號）
  → 回傳 0x… 給接入方
```

私鑰**永不出 Signer**，外界只拿到地址。`type` 為 `deposit`（用戶）、`hot`（出金/歸集目的地）或 `fee`（ERC20 歸集撥 gas）。

### B. 入金（掃鏈入帳）

```
indexer（常駐）或運營重掃（block / tx）
  1. 取 watched 地址清單（我方所有地址）
  2. Chain.ScanBlock/ScanTx → EVM：原生 ETH + ERC20 Transfer log；
       Solana：由帳戶/代幣餘額 delta 得出原生 SOL + SPL 入帳（掃 finalized）
  3. 篩出 to ∈ 我方地址 的轉帳
  4. 跳過 from ∈ 我方地址 的轉帳（內部移轉，不算入金）
  5. coins 把 合約/mint → 已知幣種（USDC…）；原生 → ETH / SOL
  6. DepositIngestor.RecordDeposit → deposits(status=detected)，以 chain+tx+log_index 去重
  7. UpdateConfirmations(confs = head − block + 1)
       confs < 門檻  → 只更新確認數
       confs ≥ 門檻  → status=confirmed + balances.amount += 金額   ← 入帳
```

入帳只在首次達門檻發生一次，重掃不會重複加錢。

### C. 提幣

```
POST /api/v1/withdrawals {client_withdraw_id, chain, coin, to, amount}
  1. 驗目標地址；以 (account, client_withdraw_id) 做冪等
  2. 選來源地址 + 鎖餘額（可用 = amount − locked）
  3. RiskEngine.Evaluate → 放行 + 簽名方式（各幣單筆/每日限額）
  4. 若 to 是同帳號我方地址 → 內部劃轉（不上鏈）— 見 E
  5. Chain.BuildTransfer → UnsignedTx
       EVM：   nonce / gas / EIP-1559
       Solana：recent blockhash、ATA（收款方 ATA 不存在則自動建）、可選獨立 fee payer
     預檢來源原生幣是否夠付手續費
  6. SignAll：對 UnsignedTx.Signers() 每個地址呼叫 Signer.Sign(addr, UnsignedTx.SigningPayload())
       EVM：   對 tx hash 產一個 65-byte secp256k1 簽章
       Solana：對 message 每個 signer 各產一個 64-byte ed25519 簽章（fee payer + authority）
  7. Chain.Broadcast(sigs) → tx_hash；寫 transactions + withdrawals(status=sent)
       ↓ 之後由 indexer / rescan-tx 結算
  8. confs ≥ 門檻 → withdrawals=confirmed
       fee = gasUsed × effectiveGasPrice（receipt）
       balances(幣):   amount −= 提領額, locked −= 提領額      ← 結算本金
       balances(原生): amount −= fee                          ← 結算手續費
       鏈上 revert → withdrawals=failed、釋放 locked，但 fee 照扣（gas 已燒）
```

`locked` 讓「已送出但未確認」的錢不會被重複動用。**手續費記帳**：本金扣「提領幣」、gas 一律扣「原生幣」；當提領幣就是原生幣時兩者同筆 → 淨扣 `提領額 + fee`。實付 fee 從 receipt 解析、存於 `transactions.gas_used/fee_paid`。

**卡單**（gas 太低）可加速——RBF：同 nonce、+25% gas、重簽重送。**僅限 EVM**——
Solana 無 nonce/RBF，被丟棄的 tx（blockhash 過期）直接重建重送即可。

### D. 歸集（sweeping）

把零散入金掃進該帳號的 `hot` 錢包。

- **原生（ETH / SOL）** — 單段：deposit 地址自付手續費，送出 `餘額 − 手續費`。
- **ERC20（gas-station 兩段）** — `fee` 錢包先撥原生 gas 給 deposit 地址；確認後 deposit 地址把 token 掃到 hot。
- **Solana SPL（單段、獨立 fee payer）** — 一筆交易由 deposit 地址（token authority）與 `fee`/hot 錢包（fee payer，兼付 ATA 建立 rent）雙簽，空的 deposit 地址免持有 SOL；手續費從 fee payer 扣。

狀態機：`pending → [gas_funding → gas_funded] → sweeping → success`。indexer 推進（運營對 sweep tx 做 rescan-tx 也會推進）；ledger 記 `concentration_*` 與 `gas_fund_*`。

### E. 內部劃轉（netting）

提幣目標若是**同帳號的另一個我方地址**，就不上鏈——餘額直接在帳本即時劃轉（`sign_method=internal`、ledger `internal_out`/`internal_in`），不花 gas，總託管量不變。

---

## 4. 對帳（reconcile）與稽核帳本

一般重掃是「只進不改」。修正邏輯後要改正舊帳，用 `reconcile=true` 重掃：以鏈上現況為準，只補**差額**（`目標 − 已套用`）——冪等的 reverse+reapply。入金更新金額並調整餘額；提幣補扣先前漏算的手續費而不重複扣本金。

**所有**餘額異動（入帳、鎖定、釋放、扣款、手續費、對帳、reorg、手動沖正）都走單一原語 `store.AddBalance`，每筆寫一列 **`ledger_entries`**（有號 delta、變動後餘額、原因、關聯 deposit/withdrawal、tx），形成 append-only 稽核軌跡。

---

## 5. Reorg 處理

常駐掃鏈會存每塊雜湊（`scan_cursors.last_block_hash`），比對下一塊 parent hash 是否連續。不連續就把游標回退 `reorg_depth` 重掃 canonical 鏈。每輪也重驗最近已確認入金：tx 在鏈上消失就沖正（`deposit_reorg` ledger、deposit 標 failed）；只是換塊就更新記錄的區塊。

---

## 6. Webhook

帳號設了 `callback_url`，系統就會把簽章事件（`deposit.confirmed`、`withdrawal.sent/confirmed/failed/internal`）POST 過去。body 用帳號 secret 做 HMAC-SHA256（與請求簽章同一套）。非同步、含重試、記於 `webhook_deliveries`。

---

## 7. 狀態機與元件對照

**入金** `deposits.status`

```
detected ──(confs ≥ 門檻)──▶ confirmed     ← 此刻入帳
        └────(reorg 丟棄)────▶ failed       ← 沖正
```

**提幣** `withdrawals.status`

```
pending ─鎖/簽/廣播─▶ sent ─(confs ≥ 門檻)─▶ confirmed   ← 結算
   │                                                      └▶ failed（釋放鎖定）
   └─ 同帳號目標 ──────────────────────────▶ confirmed（內部劃轉，不上鏈）
```

**餘額** `balances`

```
amount        = 已確認可用
locked_amount = 被在途提幣鎖住
可動用        = amount − locked_amount
```

**動作 → port → 表**

| 動作 | 服務 | Port | 寫入 |
|------|------|------|------|
| 建地址 | wallet | Signer | addresses, wallet_keys |
| 掃鏈入帳 | indexer | Chain + DepositIngestor | deposits, balances, ledger_entries |
| 提幣 | withdraw | Risk + Chain + Signer | withdrawals, transactions, balances, ledger_entries |
| 結算/reorg | indexer | Chain | deposits / withdrawals / balances / ledger_entries |
| 歸集 | concentration | Chain + Signer | concentrations, balances, ledger_entries |
| Webhook | webhook | — | webhook_deliveries |

---

## 8. 一句話總結

**接入方拿地址 → 用戶充值 → 掃鏈達確認數就入帳 → 接入方發提幣 → 系統取私鑰簽名廣播 → 掃鏈確認後結算。** 私鑰、掃鏈、風控三個最敏感的部分都用 port 隔離，未來可逐一換成 MPC/KMS、異語言掃鏈、規則風控，而不動核心流程。
