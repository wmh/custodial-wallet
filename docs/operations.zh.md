# 運營手冊

[English](operations.md) · **中文**

本文件說明如何操作：
1. 啟動服務
2. 建立整合方帳號（API 憑證）
3. 產生代管錢包（地址）並查看地址、各錢包
4. 操作鏈上數據更新（掃鏈：重掃區塊／交易、常駐掃鏈、外部掃鏈回報）
5. 提幣（出金）
6. 直接查 DB 檢視各錢包與帳本

所有指令皆以本機 `http://localhost:8080` 為例，鏈為 `SEPOLIA`。

> **最簡單的方式：運營控制台**
> 啟動 API 後開啟 **<http://localhost:8080/admin>**，即可用網頁完成本文件的所有操作
> （建帳號、產生錢包、查地址/餘額/入金、發起提幣、查鏈頭、重掃區塊/交易、外部回報入金），
> 不需手動計算 HMAC。控制台走 `/internal/v1/*` 端點，**正式環境請只綁 localhost / 內網**。
> 下方仍保留 API/CLI 指令，供程式整合與自動化使用。

---

## 0. 啟動服務

```bash
# 一次性：建 schema + seed 幣種（Sepolia 的 ETH/USDC、Solana devnet 的 SOL/USDC）
make migrate

# 啟動 API（:8080）
make run-api

# （可選，另開一個終端）啟動常駐掃鏈
make run-indexer
```

健康檢查：

```bash
curl -s http://localhost:8080/healthz
# {"status":"ok"}
```

---

## 1. 建立整合方帳號（API 憑證）

帳號用於對接方（交易所等）呼叫整合方 API。建立帳號走**內部 API**（無需簽章，正式環境只綁 localhost）。

```bash
curl -s -X POST http://localhost:8080/internal/v1/accounts \
  -H 'content-type: application/json' \
  --data '{"name":"my-exchange"}'
```

可選帶 `"mode"`：`live`（預設）或 `test`；以及 `"callback_url"`（Webhook 回呼網址，見 §1.1）。

回應（`api_secret` 只會出現這一次，請妥善保存）：

```json
{"account_id":1,"api_key":"ak_xxxxxxxx","api_secret":"<64-hex-secret>"}
```

### 帳號模式與 secret 還原

`api_secret` 以 KEK 做 AES-GCM 加密儲存（伺服器需用它驗 HMAC，故可逆），但**還原受帳號模式管制**：

- `mode=live`（預設）：secret **永不可還原**，遺失只能重發/換帳號 → 正式帳號請用此模式。
- `mode=test`：運營可用工具還原 secret，僅供測試/demo。

還原（只放行 `test` 帳號）：

```bash
go run ./cmd/reveal-secret                  # 列出全部；live 帳號顯示「不可還原」
go run ./cmd/reveal-secret --api-key ak_xxx # 指定帳號
```

> 此工具會印出明文 secret，僅限可信運營機器執行。未來接 KMS/HSM 後，正式帳號憑證一般改為「只存雜湊、不可還原」，此工具即不再適用。

把它們存成環境變數，方便後續使用：

```bash
export APIKEY=ak_xxxxxxxx
export SECRET=<64-hex-secret>
```

### 1.1 Webhook 回呼（入金/提幣事件推播）

設定 `callback_url` 後，系統會在事件發生時 **POST 一個 HMAC 簽章的 JSON** 給接入方（不必輪詢）：

```bash
# 建帳號時帶 callback_url，或事後更新：
curl -s -X POST http://localhost:8080/internal/v1/admin/accounts/callback -H 'content-type: application/json' \
  --data '{"account_id":1,"callback_url":"https://exchange/callback"}'
```

- 事件類型：`deposit.confirmed`、`withdrawal.sent`、`withdrawal.confirmed`、`withdrawal.failed`、`withdrawal.internal`。
- 推播 body：`{type, ref_type, ref_id, payload{...}, timestamp}`；header `X-Signature = hex(HMAC_SHA256(api_secret, body))`、`X-Timestamp`。接入方用自己的 secret 驗章。
- 失敗自動重試（最多 3 次、線性退避）；每次嘗試記錄於 `webhook_deliveries`。
- 查投遞紀錄：`GET /internal/v1/admin/webhooks?account_id=`（控制台「帳號」分頁也有）。

---

## 2. 整合方 API 的簽章方式（HMAC）

每個 `/api/v1/*` 請求都需帶三個 header：

```
X-Api-Key:    <api_key>
X-Timestamp:  <unix 秒，與伺服器時間誤差需在 ±5 分鐘內>
X-Signature:  hex( HMAC_SHA256( secret, MESSAGE ) )
```

其中：

```
MESSAGE = METHOD + "\n" + PATH + "\n" + TIMESTAMP + "\n" + SHA256_hex(BODY)
```

- `PATH` 只取路徑、**不含 query string**（例如簽 `/api/v1/balances`，不簽 `?address=...`）。
- `BODY` 為原始送出的 JSON bytes；GET 無 body 時就是空字串的 SHA256。

### 2.1 純 curl + openssl 簽章函式（可直接複製）

```bash
# 需要先 export APIKEY / SECRET
sign_and_call() {
  local method="$1" fullpath="$2" body="$3"
  local path="${fullpath%%\?*}"                       # 去掉 query string 再簽
  local ts; ts=$(date +%s)
  local bodyhash; bodyhash=$(printf '%s' "$body" | openssl dgst -sha256 -hex | awk '{print $NF}')
  local msg; msg=$(printf '%s\n%s\n%s\n%s' "$method" "$path" "$ts" "$bodyhash")
  local sig; sig=$(printf '%s' "$msg" | openssl dgst -sha256 -hmac "$SECRET" -hex | awk '{print $NF}')
  if [ "$method" = "GET" ]; then
    curl -s -X GET "http://localhost:8080${fullpath}" \
      -H "X-Api-Key: $APIKEY" -H "X-Timestamp: $ts" -H "X-Signature: $sig"
  else
    curl -s -X "$method" "http://localhost:8080${fullpath}" \
      -H 'content-type: application/json' \
      -H "X-Api-Key: $APIKEY" -H "X-Timestamp: $ts" -H "X-Signature: $sig" --data "$body"
  fi
}
```

### 2.2 用內建 smoke 工具（更簡單）

`cmd/smoke` 已內建相同簽章邏輯。參數順序為 `<secret> <apikey>`：

```bash
go run ./cmd/smoke address  $SECRET $APIKEY SEPOLIA
go run ./cmd/smoke deposits $SECRET $APIKEY
go run ./cmd/smoke balances $SECRET $APIKEY <address>
```

---

## 3. 產生代管錢包（地址）與查看

### 3.1 產生一個新的代管入金地址

每呼叫一次就產生一把新私鑰（依鏈類型：EVM 用 secp256k1、`0x…` hex 地址；Solana 用 ed25519、base58 地址），AES-GCM 加密存 DB，回傳對應地址。

```bash
sign_and_call POST /api/v1/addresses '{"chain":"SEPOLIA"}'
```

回應：

```json
{"address":"0xc61726e2a8A1FbF5e98ba49580E7fB00f82FB795","chain":"SEPOLIA","id":3,"type":"deposit"}
```

可選帶 `"type"`：`deposit`（預設，用戶入金地址）、`hot`（營運熱錢包，出金/歸集目的地）或 `fee`（gas 錢包，ERC20 歸集時撥 gas 給 deposit 地址；無 fee 錢包則退回用 hot）。
兩者私鑰保管方式完全相同，差別只在用途標記（`addresses.type`），方便分流管理與報表；控制台「錢包/地址」分頁產生時可選。

- `type=deposit`：一般使用者入金地址。
- `type=hot`：營運熱錢包。

smoke 等價指令：

```bash
go run ./cmd/smoke address $SECRET $APIKEY SEPOLIA
```

### 3.2 列出此帳號的所有地址（各錢包）

```bash
sign_and_call GET /api/v1/addresses ''
```

```json
{"addresses":[{"address":"0xc617...B795","chain":"SEPOLIA","id":3,"type":"deposit"}]}
```

### 3.3 查單一地址餘額

```bash
sign_and_call GET "/api/v1/balances?address=0xc617...B795" ''
```

```json
{"address":"0xc617...B795","balances":[
  {"coin":"ETH","chain":"SEPOLIA","amount":"2.5","amount_base":"2500000000000000000","locked":"0","locked_base":"0"}
]}
```

- `amount`：已確認可用餘額（human 單位）。`amount_base`：最小單位（wei）。
- `locked`：被尚未完成的提幣鎖定的數量。

### 3.4 查入金紀錄

```bash
sign_and_call GET "/api/v1/deposits?coin=ETH" ''
# 也可加 &address=... 或 &status=detected|confirmed
```

### 3.5 Solana（devnet）

`SOLANA_DEVNET`（kind `solana`）支援原生 SOL 與 SPL 代幣；控制台/API 操作與上面相同，差異在：

- **啟用**：`.env` 設 `SOLANA_RPC`（如 `https://api.devnet.solana.com`），並保留 `config.yaml` 的 `SOLANA_DEVNET` 條目（見 `config.example.yaml`）。`make migrate` 會 seed `SOL`（9 位）與 devnet `USDC`（SPL mint）。
- **地址**是 base58 ed25519 公鑰（非 `0x…`）。用 devnet 水龍頭充值：`solana airdrop 2 <位址> --url devnet` 或 <https://faucet.solana.com>；devnet USDC 到 <https://faucet.circle.com>（選 Solana devnet）。
- **手續費**：出款/付費地址需有 SOL。提幣建議走已充值的 `hot`；`fee`（或 `hot`）錢包另負擔 SPL 歸集手續費 + ATA rent。
- **SPL 轉帳**：收款方 ATA 不存在時**自動建立**（rent 由 fee payer 付）。
- **確認數**：以 `finalized` commitment 掃描，入金即掃即入帳（`confirmations: 1`），延遲約 15–30 秒。
- **無 RBF**：Solana 不支援 `bump`（無 nonce）；被丟棄的 tx（blockhash 過期）重送一筆新的即可。
- **瀏覽器**：控制台連到 Solscan 並帶 `?cluster=devnet`（可由該鏈的 `explorer` 設定調整）。

---

## 4. 操作鏈上數據更新（掃鏈）

系統用「掃鏈」把鏈上事件轉成帳本資料：偵測入金 → 記錄 `deposits` → 累積確認數 → 達門檻（Sepolia 預設 3）後入帳到 `balances`；同時追蹤提幣交易的確認狀態。

掃鏈相關 API 屬**內部 API**（無需簽章）。

### 4.1 查目前鏈頭高度

```bash
curl -s "http://localhost:8080/internal/v1/head?chain=SEPOLIA"
# {"chain":"SEPOLIA","head":11149224}
```

### 4.2 重掃單一區塊

用於補掃某個區塊內、打到我方地址的入金。

```bash
curl -s -X POST http://localhost:8080/internal/v1/rescan/block \
  -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","number":11149212}'
# {"block":11149212,"chain":"SEPOLIA","status":"ok"}
```

smoke 等價：`go run ./cmd/smoke rescan-block SEPOLIA 11149212`

### 4.3 重掃單一交易

最常用：交易所收到「某筆 tx 入金/出金」時，指定該 tx 立即入帳或更新確認狀態。
此操作同時處理兩件事：
- 若該 tx 有打到我方地址 → 記錄／更新入金。
- 若該 tx 是我方某筆提幣 → 更新該提幣的確認狀態（達門檻則結算）。

```bash
curl -s -X POST http://localhost:8080/internal/v1/rescan/tx \
  -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","tx_hash":"0xe43248efdf7e0c6dbdbab813c27077d22da6b53eac44caa334f49bc9e3119191"}'
# {"chain":"SEPOLIA","status":"ok","tx_hash":"0xe432..."}
```

smoke 等價：`go run ./cmd/smoke rescan-tx SEPOLIA 0xe432...`

> 冪等：同一筆 tx 重掃多次不會重複入帳（`deposits` 以 `chain+tx_hash+log_index` 唯一鍵去重，且入帳只在首次達門檻時發生）。

### 4.3.1 重新對帳 reconcile（修正已入帳的舊資料）

一般重掃是「只進不改」：已入帳/已結算的資料不會被動到。若**修正了解析或記帳邏輯**（例如先前漏算手續費、金額解析錯誤），要把舊帳改正，帶 `"reconcile": true`：

```bash
curl -s -X POST http://localhost:8080/internal/v1/rescan/tx \
  -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","tx_hash":"0x...","reconcile":true}'
# 區塊版同理：/internal/v1/rescan/block 帶 "reconcile":true
```

做法是**冪等的 delta 對帳**：以鏈上現況為準，計算「目標 − 已套用」的差額並只補差額（等同「先反轉舊額、再套用新額」，但重跑安全、不會重複套用）。
- 入金：更新 `deposits.amount` 為鏈上正確值，餘額補上差額；若已不足確認數（reorg）則反向沖銷。
- 提幣：補扣先前漏算的手續費等，不會重複扣本金。

控制台「鏈上操作」分頁的重掃區塊/交易各有「重新對帳 reconcile」勾選框。

### 4.3.2 Reorg（鏈重組）處理

常駐掃鏈會**主動偵測 reorg**：用 `scan_cursors.last_block_hash` 比對下一塊的 parent hash，不連續即判定重組 → 把游標回退 `reorg_depth`（預設 6）重新掃描 canonical 鏈。同時每輪會**重驗最近已確認的入金**：
- 該筆 tx 在鏈上消失（被丟棄）→ 反向沖正已入帳金額、deposit 標 failed、ledger 記 `deposit_reorg`。
- 該筆 tx 換到別的區塊 → 更新 `block_number`（確認數重算）。

### 4.4 常駐掃鏈（不間斷）

`cmd/indexer` 從 `scan_cursors` 記錄的最後高度逐塊往前掃，並持續更新未達門檻的入金與已送出提幣的確認數。

```bash
make run-indexer
# [indexer] SEPOLIA loop start (poll=4s batch=5 confs=3)
```

游標初始化規則：若 `config` 的 `start_block > 0` 從該高度起；否則從目前鏈頭起（只掃新區塊）。

### 4.5 外部（異語言）掃鏈程式回報入口

若某條鏈改用其他語言/程式掃鏈，只要 POST 標準化事件到下列入口，即可走同一條入帳路徑（未來可換成 Kafka，核心不變）。

回報一筆入金：

```bash
curl -s -X POST http://localhost:8080/internal/v1/ingest/deposit \
  -H 'content-type: application/json' \
  --data '{
    "chain":"SEPOLIA","coin":"ETH","block_number":11149212,
    "tx_hash":"0xabc...","log_index":0,
    "from":"0xSender...","to":"0xOurAddress...",
    "amount_base":"2500000000000000000","confirmations":12
  }'
```

更新某筆入金的確認數（達門檻會自動入帳）：

```bash
curl -s -X POST http://localhost:8080/internal/v1/ingest/confirmation \
  -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","tx_hash":"0xabc...","log_index":0,"confirmations":20}'
```

---

## 5. 提幣（出金）

流程：冪等檢查（`client_withdraw_id`）→ 選來源地址並鎖餘額 → 風控（限額檢查、自動簽）→ 取私鑰簽名 → 廣播 → 之後由掃鏈累積確認數結算。

```bash
sign_and_call POST /api/v1/withdrawals '{
  "client_withdraw_id":"wd-1",
  "chain":"SEPOLIA","coin":"ETH",
  "to":"0xDestination...","amount":"0.001"
}'
```

- **地址驗證 + 限額風控**：提幣會先驗 `to` 地址格式（非法直接拒）；並依 `coins.max_withdraw`（單筆）與 `coins.max_withdraw_daily`（每日／帳號）限額（0=不限）；廣播前還會用鏈上餘額預檢 from 是否有足夠原生幣付 gas。
- 可選 `"from":"0x..."` 指定來源地址（需屬本帳號）；省略則自動挑一個餘額足夠的自有地址。
- 回應含 `status`（`sent`/`failed`/…）與 `tx_hash`。
- 廣播後，用 `rescan/tx` 或常駐掃鏈把它推進到 `confirmed`：

```bash
curl -s -X POST http://localhost:8080/internal/v1/rescan/tx \
  -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","tx_hash":"<withdraw_tx_hash>"}'
```

查提幣狀態（回應含掃鏈解析的 `fee_paid`/`fee_paid_base`、`gas_used`、`block_number`、`confirmations`、`tx_status`）：

```bash
sign_and_call GET /api/v1/withdrawals/1 ''
```

控制台「提幣」分頁也會顯示手續費、區塊、確認數等欄位。

**卡單 / 加速（RBF）**：gas 出太低會卡在 `sent`。查卡單（廣播後逾 25 區塊未確認）與加速（同 nonce、+25% gas 重送）：

```bash
curl -s "http://localhost:8080/internal/v1/admin/withdrawals/stuck?chain=SEPOLIA"
curl -s -X POST http://localhost:8080/internal/v1/admin/withdrawals/bump -H 'content-type: application/json' \
  --data '{"account_id":1,"withdrawal_id":5}'
```

控制台「提幣」分頁有「卡單 / 加速」區塊。

### 5.05 內部劃轉（同帳號 user→user，純記帳不上鏈）

若提幣的目標地址 `to` 是**同一帳號的另一個我方地址**，系統不會上鏈，而是直接在帳本上劃轉：
來源 `-amount` + 釋放鎖定、目標 `+amount`，**即時完成、不花 gas**。回應 `sign_method=internal`、`status=confirmed`、`tx_hash` 為空；ledger 記 `internal_out`/`internal_in`。總託管量不變。
（目標若是我方但**不同帳號**或外部地址，仍走正常鏈上提幣。）

### 5.0 歸集（Concentration：deposit → hot 錢包）

把零散在各 deposit 地址的資金掃進「該帳號該鏈的 `type=hot` 地址」（需先建一個 hot 地址）。
原生幣單段直接掃；**ERC20 為 gas-station 兩段式**：hot 錢包先撥 ETH 給 deposit 地址當 gas → deposit 地址再把 token 掃回 hot（需 hot 錢包有 ETH）。確認後才記帳，全程寫 `ledger_entries`。

```bash
# 歸集單一 deposit 地址（address 省略＝掃該帳號全部達門檻的 deposit 地址）
curl -s -X POST http://localhost:8080/internal/v1/admin/concentration -H 'content-type: application/json' \
  --data '{"account_id":1,"chain":"SEPOLIA","coin":"ETH","address":"0x...deposit"}'

# 手動推進狀態機（未跑 indexer 時；跑 indexer 會自動推進兩段式並在確認後記帳）
curl -s -X POST http://localhost:8080/internal/v1/admin/concentration/advance -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA"}'

# 查歸集紀錄
curl -s "http://localhost:8080/internal/v1/admin/concentrations?account_id=1"
```

- 狀態：原生 `pending→sweeping→success`；ERC20 `pending→gas_funding→gas_funded→sweeping→success`。
- 門檻：`coins.min_concentration`（base units）以下不掃（避免 dust）。
- 帳務（皆有號 delta、確認後才動）：`concentration_out`(deposit−本金)、`concentration_in`(hot+本金)、`concentration_fee`(deposit−gas)；ERC20 另有 `gas_fund_out/in/fee`。
- 控制台「歸集」分頁有對應表單與列表（狀態、兩段 tx 外連 explorer）。

### 5.1 手動沖正 / 調整（reconcile 救不了的錯帳）

「鏈上是對的、只是記錯（金額/手續費）」用 §4.3.1 的 reconcile。但「不該入帳/入錯帳號/重複/phantom」這類**鏈上推導不出正確值**的錯誤，用手動沖正（餘額不會被扣成負數，全程寫 `ledger_entries`）：

```bash
# 作廢一筆錯誤入金（自動沖回其已入帳金額，並把 deposit 標為 voided）
curl -s -X POST http://localhost:8080/internal/v1/admin/adjust -H 'content-type: application/json' \
  --data '{"void_deposit_id":123,"operator":"alice","note":"入錯帳號"}'

# 對餘額補一筆有號 delta（base 單位，負數為扣款）
curl -s -X POST http://localhost:8080/internal/v1/admin/adjust -H 'content-type: application/json' \
  --data '{"address":"0x...","chain":"SEPOLIA","coin":"ETH","delta_amount":"-500000000000000000","operator":"alice","note":"沖正"}'
```

控制台「沖正 / 調整」分頁有對應表單（需填操作者、會二次確認）。

smoke 等價：

```bash
go run ./cmd/smoke withdraw $SECRET $APIKEY SEPOLIA ETH 0xDest... 0.001 wd-1
```

---

## 5.5 幣種 / 代幣管理（新增 ERC20）

新增一個 ERC20 代幣只要加一列 `coins`（chain + 合約地址 + decimals）；掃鏈即自動偵測該合約轉入監控地址的入金，**不必改 code**。後台「幣種」分頁，或 API：

```bash
curl -s -X POST http://localhost:8080/internal/v1/admin/coins -H 'content-type: application/json' \
  --data '{"chain":"SEPOLIA","symbol":"DAI","contract_address":"0x...","decimals":18,"min_concentration":"0"}'
curl -s "http://localhost:8080/internal/v1/admin/coins?chain=SEPOLIA"
```

- **decimals 要正確**（影響金額換算）；合約地址大小寫不敏感。原生幣合約地址留空。
- 可一併設 `max_withdraw`/`max_withdraw_daily`（出金限額，base，0=不限），由風控強制。
- 對帳：`GET /internal/v1/admin/onchain-balance?chain=&address=&coin=` 讀鏈上即時餘額與帳本對照（控制台「餘額」分頁有按鈕）。
- token 能出金/歸集的前提是 from 地址有 ETH 當 gas（歸集用 gas-station；出金通常由有 ETH 的 hot 出）。

> **內部轉帳不計為入金**：掃鏈記入金時若交易 `from` 是我方任一地址（撥 gas、歸集 sweep、內部 rebalance），判定為內部移轉、**不記為客戶入金**（避免與 concentration/withdraw 重複記帳）。這也是未來「同帳號 user→user 純記帳、不上鏈」的基礎。

---

## 6. 直接查 DB 檢視各錢包與帳本

連線：`mysql -h127.0.0.1 -P3306 -uuser1 -p custodial_wallet`

| 資料表 | 用途 |
|--------|------|
| `addresses` | 各代管地址（account_id、chain、address、type） |
| `wallet_keys` | 各地址的加密私鑰（signer 私有，public_key、enc_priv_key） |
| `balances` | 各地址各幣餘額（amount、locked_amount，最小單位） |
| `deposits` | 入金紀錄（block_number、tx_hash、confirmations、status） |
| `withdrawals` | 提幣單（status、sign_method、tx_hash、error_reason） |
| `transactions` | 提幣對應的鏈上交易（nonce、gas、block_number、confirmations） |
| `scan_cursors` | 各鏈最後掃描高度 |
| `coins` | 幣種設定（contract_address、decimals） |
| `ledger_entries` | 每筆餘額異動的 append-only 稽核（有號 delta、變動後餘額、原因、關聯 deposit/withdrawal、tx） |
| `concentrations` | 歸集紀錄（from deposit、to hot、狀態機、gas_fund_tx/sweep_tx） |

每一次入帳/扣款/鎖定/手續費/對帳都會寫一筆 `ledger_entries`，是還原帳本歷史與核對「每次重掃改了什麼」的依據。控制台「餘額」分頁查地址後會一併列出其異動明細。

```sql
-- 某地址的異動明細
SELECT reason, coin, delta_amount, amount_after, ref_type, ref_id, tx_hash, created_at
FROM ledger_entries WHERE address = '0x...' ORDER BY id DESC;
```

常用查詢：

```sql
-- 某帳號的所有錢包/地址
SELECT id, chain, address, type FROM addresses WHERE account_id = 1;

-- 各地址各幣餘額（最小單位）
SELECT address, chain, coin, amount, locked_amount FROM balances;

-- 入金狀態
SELECT block_number, tx_hash, coin, amount, confirmations, status
FROM deposits ORDER BY id DESC LIMIT 20;

-- 提幣狀態
SELECT id, client_withdraw_id, coin, amount, status, tx_hash FROM withdrawals ORDER BY id DESC;

-- 掃鏈游標
SELECT chain, last_scanned_block, updated_at FROM scan_cursors;
```

---

## 7. 一條龍範例（含真實 Sepolia 入金）

```bash
# 1) 建帳號
ACC=$(curl -s -X POST http://localhost:8080/internal/v1/accounts -H 'content-type: application/json' --data '{"name":"demo"}')
export APIKEY=$(echo "$ACC" | python3 -c "import sys,json;print(json.load(sys.stdin)['api_key'])")
export SECRET=$(echo "$ACC" | python3 -c "import sys,json;print(json.load(sys.stdin)['api_secret'])")

# 2) 產生入金地址 A
sign_and_call POST /api/v1/addresses '{"chain":"SEPOLIA"}'

# 3) 從 Sepolia 水龍頭把 ETH 打到 A，取得 funding_tx_hash 後重掃該交易
curl -s -X POST http://localhost:8080/internal/v1/rescan/tx \
  -H 'content-type: application/json' --data '{"chain":"SEPOLIA","tx_hash":"<funding_tx_hash>"}'

# 4) 確認入帳
sign_and_call GET "/api/v1/balances?address=A" ''

# 5) 提幣並確認
sign_and_call POST /api/v1/withdrawals '{"client_withdraw_id":"wd-1","chain":"SEPOLIA","coin":"ETH","to":"0xDest...","amount":"0.001"}'
curl -s -X POST http://localhost:8080/internal/v1/rescan/tx \
  -H 'content-type: application/json' --data '{"chain":"SEPOLIA","tx_hash":"<withdraw_tx_hash>"}'
sign_and_call GET /api/v1/withdrawals/1 ''
```
