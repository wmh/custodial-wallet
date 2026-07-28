# CLAUDE.md — custodial-wallet

Go 託管錢包參考實作。單一 process、單一 MySQL，內部以 ports 切邊界（signing / scanning / risk 未來可拆成獨立服務）。

**這是錢包與私鑰相關的程式碼，改動前先讀懂再動手。**

## 指令

一律走 Makefile，不要自己拼 go 指令：

| 指令 | 用途 |
|---|---|
| `make build` | 編出 `bin/{api,indexer,migrate,smoke}` |
| `make test` | `go test ./...`（18 個 `*_test.go`） |
| `make vet` | `go vet ./...` |
| `make migrate` | 跑 DB migration |
| `make run-api` | migrate 後啟動 API |
| `make run-indexer` | 啟動鏈上掃描器 |
| `make smoke` | 起 API → 跑不需資金的 selftest → 關掉。**改動後最有價值的整合驗證** |
| `make tidy` | `go mod tidy` |

提交前至少跑 `make vet && make test`；動到 API、indexer、withdraw 流程時加跑 `make smoke`。

## 結構

```
cmd/          api, indexer, migrate, smoke, reveal-secret
internal/
  port/       四個介面邊界（signer / chain / risk / store）— 改這裡要想清楚
  chain/      鏈適配器；chainreg/ 註冊表
  signer/     簽章；crypto/ KEK 包裹私鑰
  withdraw/   提幣：風控 → 簽章 → 廣播 → 確認
  indexer/    區塊掃描、reorg 處理；ingest/ 入帳
  concentration/ 歸集（掃幣到熱錢包）
  httpapi/    整合方 API（HMAC 簽章）+ /admin ops console
  store/      GORM model 與查詢
  domain/     核心型別
```

**新增一條鏈 = 加一個 `chains:` 設定項 + 一個 Chain adapter**，其餘系統是 chain-agnostic 的。破壞這個性質前先說明理由。

## 設定

- `config.example.yaml` 是預設值；要客製才複製成 `config.yaml`（存在時優先）
- `${...}` 從環境變數展開，`.env` 會自動載入
- 目前接的都是測試網：`SEPOLIA`、`SOLANA_DEVNET`、`TRON_NILE`
- `WALLET_KEK` 是 32 bytes / 64 hex，用來加密靜態私鑰

## 文件

深入說明在 `docs/`（每份都有中英雙語）：

- `architecture.md` — 分層與 ports 設計
- `operations.md` — 運維流程
- `improvements.md` — 已知缺口與擴充點

**改架構前先讀 `docs/architecture.md`；改完若行為有變，同步更新對應的 `.md` 與 `.zh.md` 兩份。**

## 注意事項

- 目前在 `feat/tron-support` 分支，且 `docs/`、`README`、`config.example.yaml` 有未提交的改動 — 動之前先 `git status` 確認狀態
- README 明載「未經專業資安稽核，不可直接上線」。不要在文件或註解裡把它描述成 production-ready
- 帳務是 append-only 的 `ledger_entries`；**不要用 UPDATE 修改既有分錄**，要更正就補一筆沖銷
- 提幣有冪等性設計（idempotency key + 餘額鎖）。碰 `internal/withdraw/` 時保住這個性質
