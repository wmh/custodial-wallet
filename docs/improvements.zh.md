# 可優化項與已知限制

[English](improvements.md) · **中文**

這是一個可讀的參考實作，不是生產系統。核心流程完整且有測試，但有幾處刻意簡化。
以下每項都註明**現況**與**已預留的升級接縫**，可逐步硬化而不必重構。

> 未經專業安全稽核，請勿原樣用於真實資金。

## 安全

- **金鑰保管（MPC/TSS + KMS/HSM）。** 現在私鑰為 secp256k1，用 config 來的單一 KEK 做
  AES-GCM 加密（`internal/signer.LocalSigner`、`internal/crypto`）。KEK 是單點風險。
  *接縫*：`port.Signer` 介面——把 `LocalSigner` 換成把金鑰分片放在 enclave/KMS、用門檻 MPC
  （`tss-lib`）簽名的遠端 signer。核心已是「對 digest 簽名」，可一般化到 MPC。
- **HD 錢包。** 每個地址是獨立隨機 key，備份/災備是 N 把 key 而非單一 seed。
  *接縫*：仍在 `Signer.CreateAccount` 內——改用主 seed（BIP-32/44）衍生並存路徑。
- **金鑰輪替 / 災備。** 無重加密或復原工具。
- **API 限流。** 整合方 API 無 per-key 限流。
- **Admin API 認證。** `/internal/v1/*` 與 `/admin` 無認證，須綁 localhost/內網。
  加 bearer token 或 mTLS 並附 operator 稽核日誌是易做的硬化。
- **正式帳號 secret。** secret 為 KEK 可逆加密（伺服器需驗 HMAC）。要真正不可還原，
  改用非對稱請求簽章（接入方持私鑰、伺服器只存公鑰）。

## 流程

- **多簽 / 審批。** 提幣由熱錢包自動簽，無人工/多方審批。
  *接縫*：`RiskEngine` 已可回 `SignManual`，提幣流程會把這類請求留在 pending——接上審批服務與多簽 signer 即可。
- **冷錢包分層。** 全為熱錢包，無溫/冷分層或按門檻移入冷儲存。
- **跨帳號內部結算。** 內部劃轉目前限同帳號；跨帳號 netting 需明確授權規則。

## 可靠性

- **高可用 / 多實例。** nonce 用同進程 mutex（`internal/withdraw`），indexer 假設單一掃描器。
  多實例需分散式鎖/leader 選舉與共享 nonce 配置。
- **版本化 migration。** 目前用 GORM `AutoMigrate`，無版本化、可回滾的 migration。上生產前應導入 migration 工具。
- **更深的 reorg 策略。** reorg 偵測會回退 `reorg_depth` 並沖正被丟棄的**入金**。對稱的**提款**情況——已結算提款的 tx 被 reorg 丟棄——尚未反轉（反轉 delta 結算非平凡）。極深 reorg 與機率性最終性的鏈也需要 finality-aware 入帳。
- **原子 / 可靠廣播。** 目前鏈上交易在寫 DB 記錄「之前」就廣播，共 4 處（`withdraw.signAndBroadcast`、`withdraw.Bump`、`concentration.startNativeSweep`、`concentration.sendERC20Sweep`）。若在廣播與寫入之間崩潰會孤兒化交易（無 hash 可追蹤），rescan 無法補救、且資金可能已移動。*建議設計*：廣播前先持久化「已簽交易的確定性 hash（與 raw 已簽 bytes）」→ 廣播 → 由 indexer 依該 hash 對帳（outbox / 至少一次廣播）。注意這也會改變廣播錯誤處理：廣播失敗不能再自動退款（交易可能已送達），改為「卡單」由對帳器/運營處理。4 處已在程式碼標註。
- **dropped-tx / mempool 監控與 bump 上限。** 卡單目前手動加速（每次 +25%），無自動 mempool 監控、cancel-tx，或同時追蹤原始與加速後兩個 hash；連續 bump 也無 gas 上限——建議加 `max_gas_fee_cap` 設定。

## 運維與可觀測性

- **metrics / tracing / 結構化日誌。** 目前是 `log.Printf`，無 Prometheus、tracing、結構化日誌。
- **告警。** 無 fee/hot 錢包 gas 低餘額、掃鏈延遲、webhook 投遞失敗的告警。
- **gas 自動補水。** ERC20 歸集需 fee 錢包有原生幣，無自動補水。
- **webhook 死信 / 重送。** 失敗重試 3 次後僅記錄，無死信佇列或手動重送端點。

## 多鏈

- **已附 EVM + Solana。** *接縫*：`port.Chain`——再加 BTC/Tron 等 adapter；
  `DepositIngestor` 的 HTTP 邊界也讓異語言掃鏈程式不必寫 Go adapter 就能回報入金。
- **各鏈調校。** 確認門檻與 reorg 深度只是簡單 config；有些鏈需要 finality gadget 或不同模型（UTXO、帳戶抽象）。
- **Solana ATA rent 帳本微差。** SPL 歸集/提幣若需替收款方建立 ATA，~0.002 SOL rent 由 fee payer 付，但不在 `meta.fee` 內、故未入帳——每組新的 (owner, mint) ATA 有一次性微差。可改讀 fee payer 的鏈上 SOL delta，或預先建好 hot/sweep 的 ATA。
- **Solana SPL 付款方歸屬為 best-effort。** 入金 `from` 取自餘額減少的 token account；多跳或 CPI 轉帳可能無法精確判斷付款方（只影響資訊性的 `from`，不影響入帳）。
- **Solana reorg 路徑為死碼。** 因掃 `finalized`，parent-hash reorg／`reverseDroppedDeposits` 機制不會觸發；為 EVM 保留，未來可依鏈類型關閉。

## 較小的整理

- 歸集時直接讀鏈上餘額（目前用帳本餘額；`Chain.NativeBalance/TokenBalance` 已有，可做 dust 精準歸集）。
- 各 fee 錢包的歸集 gas 帳獨立報表。
- list 端點分頁（目前上限 200 列）。
