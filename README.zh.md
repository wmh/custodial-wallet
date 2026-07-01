# 託管錢包 Custodial Wallet

[English](README.md) · **中文**

一個精簡、可擴展、能從頭讀到尾的**託管錢包**。接入方（交易所或其他服務）透過 API
取得託管地址、接收入金（掃鏈把金額記入帳本）、發起提幣（風控 → 簽名 → 廣播 → 確認）。
內建兩個鏈 adapter——**EVM**（以太坊 **Sepolia**、原生 ETH + ERC20）與 **Solana**
（**devnet**、原生 SOL + SPL 代幣）——運營控制台、append-only 帳本稽核、入金歸集、
內部劃轉、reorg 處理，以及簽章 webhook 回呼。

> **定位**：參考實作。單一程序、單一 MySQL，但用介面（ports）把最可能拆成獨立服務的部分
> ——簽名、掃鏈、風控——隔開，未來可替換而不動核心。**未經專業安全稽核，請勿原樣上生產。**
> 已知缺口與擴展點見 [可優化項](docs/improvements.zh.md)。

## 功能

- **帳號與 API** — HMAC 簽章的整合方 API；每帳號獨立 API key。
- **入金** — 常駐掃鏈 + 隨選重掃（單塊／單 tx）；原生 + 代幣（ERC20／SPL）；確認數、冪等入帳、可「對帳」更正舊資料。
- **提幣** — 冪等、鎖餘額、地址驗證、單筆/每日限額、自動簽、廣播、手續費入帳。EVM 卡單可加速（RBF）。
- **內部劃轉** — 提到同帳號的我方地址時純記帳即時完成（不上鏈、不花 gas）。
- **歸集** — 把入金掃進 hot 錢包；原生單段，ERC20 兩段式 gas-station（用獨立 `fee` 錢包撥 gas），Solana SPL 單筆交易由 `fee`/hot 錢包當獨立 fee payer（空的充值地址免持有 SOL）。
- **Reorg 處理** — 區塊雜湊連續性偵測、回退、沖正被丟棄的入金。
- **Webhook** — 簽章的 `deposit.confirmed` / `withdrawal.*` 回呼，含重試與投遞稽核。
- **帳本稽核** — 每筆餘額變動都是 append-only `ledger_entries`；附手動沖正工具。
- **運營控制台** — `/admin` 單頁後台（English / 繁體中文）。

## 架構

核心依賴四個 **port**（`internal/port`），各有現行 in-process 實作與未來替換：

| Port | 現在 | 未來替換 |
|------|------|----------|
| `Signer` | `signer.LocalSigner` — secp256k1（EVM）+ ed25519（Solana）金鑰，AES-GCM 加密存 MySQL | 獨立 signer：`tss-lib` MPC + AWS KMS / Nitro Enclave |
| `Chain` | `chain/evm`（go-ethereum）+ `chain/solana`（solana-go） | 更多各鏈 adapter（BTC/Tron…） |
| `DepositIngestor` | `ingest.Service` + 內部 HTTP `/ingest/*` | 任意語言掃鏈程式 POST 同格式；之後 Kafka |
| `RiskEngine` | `risk.RuleEngine` — 各幣限額 | 速度限制、SDN/AML、多簽路由 |

兩個 binary 共用同一物件圖（於 `internal/app` 接線）：

- `cmd/api` — 整合方 API（HMAC）+ 內部/運營 API + 運營控制台。
- `cmd/indexer` — 常駐掃鏈；並推進歸集狀態機與 reorg 檢查。

完整設計與流程見 [docs/architecture.zh.md](docs/architecture.zh.md)。

## 快速上手

### 前置需求

- Go 1.24+
- MySQL 8（資料庫名 `custodial_wallet`）

### 設定

```bash
cp .env.example .env      # 設 DB_PASSWORD、WALLET_KEK（openssl rand -hex 32）、SEPOLIA_RPC、SOLANA_RPC
make migrate              # 建表 + seed 幣種（Sepolia 的 ETH/USDC、Solana devnet 的 SOL/USDC）
```

設定在 `config.yaml`（缺則用 `config.example.yaml`）；`${ENV}` 由 `.env` 展開。
**切勿提交 `.env`**——內含 DB 密碼與金鑰加密金鑰（KEK），上線前請輪替。

### 執行

```bash
make run-api        # 服務於 :8080（控制台 http://localhost:8080/admin）
make run-indexer    # 對所有設定的鏈常駐掃描
```

### 第一筆入金與提幣

`make smoke` 會起 API 並跑免資金自我測試（建帳號、產地址、HMAC 驗簽、live Sepolia 區塊重掃）。
完整含資金流程（需從水龍頭取得 Sepolia ETH）：

```bash
go run ./cmd/smoke account                              # -> api_key, api_secret
go run ./cmd/smoke address <secret> <apikey> SEPOLIA    # -> 地址 A
# 從 Sepolia 水龍頭打款到 A，然後：
go run ./cmd/smoke rescan-tx SEPOLIA <funding_tx_hash>  # 偵測 + 入帳
go run ./cmd/smoke balances <secret> <apikey> A
go run ./cmd/smoke withdraw <secret> <apikey> SEPOLIA ETH <dest> 0.001 wd-1
go run ./cmd/smoke rescan-tx SEPOLIA <withdraw_tx_hash> # 確認
```

### 運營控制台

`GET /admin` 提供單頁後台：建帳號、產錢包、查餘額/入金/帳本、發起提幣、執行歸集、
鏈上操作（重掃、reorg）、管理幣種、檢視 webhook。它呼叫的 `/internal/v1/*` 端點（建帳號、
調整餘額、提幣、幣種設定）——**這些完全無認證；請只綁 localhost / 內網，切勿對外公開。**
UI 會自動偵測瀏覽器語系（English / 繁體中文）並可手動切換。

## API

整合方 API（`/api/v1`，HMAC 簽章）：

| Method | Path | Body / Query |
|--------|------|--------------|
| POST | `/addresses` | `{chain[, type]}` |
| GET  | `/addresses` | — |
| POST | `/withdrawals` | `{client_withdraw_id, chain, coin, to, amount[, from]}` |
| GET  | `/withdrawals/:id` | — |
| GET  | `/deposits` | `?coin&address&status` |
| GET  | `/balances` | `?address` |

### 請求簽章

```
X-Api-Key:    <api_key>
X-Timestamp:  <unix 秒>                 # ±5 分鐘窗口（防重放）
X-Signature:  hex(HMAC_SHA256(secret, METHOD\nPATH\nTIMESTAMP\nSHA256(body)))
```

`cmd/smoke` 與 `internal/httpapi.Sign` 即此實作。Webhook 回呼用同樣方式簽章（伺服器 → 接入方）。

## 文件

- [架構](docs/architecture.zh.md) — 設計、ports、狀態機、帳本模型。
- [運營手冊](docs/operations.zh.md) — 每個 admin/API 操作的逐步說明。
- [可優化項](docs/improvements.zh.md) — 已知缺口與預留的擴展點。

## 授權

[MIT](LICENSE)
