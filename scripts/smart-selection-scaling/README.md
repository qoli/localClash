# Smart 候選數量實驗

驗證線路池背後的假設：在其他條件固定時，Smart 可見候選從 50 增至
2000／4000，是否增加選擇耗時，以及增加的絕對成本有多大。

從 localClash checkout 執行：

```sh
python3 scripts/smart-selection-scaling/run.py
```

預設使用 sibling `mihomo-smart-maintenance` 的當前鎖定來源與補丁，透過其
`Scripts/maintain.py replay` 執行兩次嚴格重播，再把實驗測試注入新的 disposable
source snapshot。沒有建立 Git branch／worktree，也不修改維護 pin、補丁、正式
訂閱、runtime 或 `cache.db`。可用 `--help` 調整測量次數、候選數與來源位置。

實驗方法：

- 比較 50、200、500、1000、2000、4000 個唯一候選。候選都是實際 Mihomo HTTP
  adapter；健康狀態與 URL-test RTT 使用固定 fixture，RTT 為 10–499 ms。
  此 RTT 僅參與排序，CPU 測量不會等待這些毫秒數。
- 優先規則讀取目前 `policy-templates/minimal.json` 中 `⚡ 自动选择` 的實際六層規則，按
  `internal/smartpolicy.Compile` 的 escaping 語意編碼。另一組完全不設定優先規則。
- `cold`／`cold_priority` 計時從 `prepareDialSelection` 入口至回傳候選。
  每次都沒有 winner，但 process、priority 與空白 DB 的讀取快取已預熱；這不代表
  process 首次啟動、首次載入訂閱、模型訓練或背景 ranking 所需的時間。
- `warm_head`／`warm_tail` 測量有效 winner 位於列表首／尾的快取命中。
  `warm_priority_head` 固定最高優先 HK winner；`warm_priority_tail` 固定最低優先
  DE winner 位於尾端。沒有到期、故障或新增更高優先出口，避免意外觸發重選。
- CPU 組每個條件預設 7 輪、每輪 200 次，輪內隨機排列條件。每輪前執行 GC，計時
  期間保持一般 GC；不同輪使用不同 group。winner coordinator 清理不計入逐次耗時。
  allocation delta 與標準 Go benchmark 包含清理，欄位明確標示。
- 額外以 counting wrapper 觀察一次名稱／RTT 讀取次數；wrapper 不參與計時。
- `wire_priority_0ms`／`wire_priority_20ms` 執行實際 Smart `DialContext`、HTTP
  CONNECT 競選與 echo payload 往返。所有候選共享一個本機受控 endpoint，分別在
  CONNECT 回覆前等待 0／20 ms；不是 4000 條實際遠端線路。每組預設 7 輪、每輪
  20 次，候選數順序隨機。每次清除 winner，並以回傳 payload 核對成功。
- 預設 `GOMAXPROCS=1`，固定 Go 執行並行度，不能視為特定路由器 CPU 的絕對效能。
  沒有背景 Smart timer、實際遠端 RTT、DNS、模型、訂閱刷新或故障恢復負載。
- 另跑標準 Go benchmark（每組 5 次）和 4000 候選的 Go CPU profile，交叉檢查耗時、
  allocation 與主要呼叫堆疊。這些命令依序執行，不與主測量重疊。

輸出位於 `.runtime/smart-selection-scaling/<UTC run-id>/`：

- `provenance.json`、`config.json`、`replay/report.json`：工具鏈、host、來源／補丁／
  腳本／規則 hash、原 checkout 狀態與兩次重播 tree。
- `samples.jsonl`：逐次原始耗時、成功次數、候選數、額外觀測的操作數。
- `summary.json`、`results.md`：p50／p95／p99、各輪 median 範圍。
- `comparisons.json`：同輪相對 50 候選的 median 差與比例；95% CI 以整輪 bootstrap
  估計，不把同輪的 200 次呼叫當成 200 個獨立重複。
- `benchmarks.log`、`cold-4000.cpu.pprof`、`profile-top.txt`：標準 benchmark 與 profile。
- `*.log` 保留原始命令輸出；失敗不覆寫，重跑請使用新輸出目錄。

這是受控 synthetic 效能實驗，並非 iStoreOS 功能驗收，不能證明池中真實出口的
品質、50 是最優池大小、2000 是特定性能門檻，或特定路由器會有相同毫秒數。
以原始資料判斷假設；不以是否達到預設結論決定測試成功。

## 在正式路由器硬件上重測

使用者授權在正式設備執行效能探測後，從 host 執行：

```sh
python3.14 scripts/smart-selection-scaling/router.py
```

預設目標為目前設備 `root@192.168.6.1`。這會在真實路由器上執行，不是 QEMU。
使用相同的隔離實驗，並保留既有 Smart 服務及正常網路負載。腳本僅在 router
`mktemp` 建立的 `/tmp/localclash-smart-scaling.*` 放置測試 binary、config 與證據，
下載及驗證後刪除該目錄；沒有安裝 binary、替換產品設定或重啟服務。

- 先核對設備型號、CPU、頻率政策、記憶體、kernel、正式程序 PID／啟動時間、
  正式 core 與設定 hash、版本、Go 工具鏈及 build tags。
- 由 maintenance 的 `distribute.py tool` 驗證 checksum 並提取其鎖定的 MetaCubeX
  Go SDK。來源 pin／manifest 及 Go 版本須與當前運行 core 相符，再以
  `linux/arm64`、`CGO_ENABLED=0`、`with_gvisor` 交叉編譯。需要 Python 3.12+；
  本機入口使用已安裝的 Python 3.14。
- 預設另加入 2377 候選，這是 2026-12-03 從正式訂閱安全摘要讀到的規模；它仍是
  controlled candidate fixture，沒有匯出正式訂閱或對 2377 條實際出口發出探測。
  重跑時用 `--sizes` 明確指定要比較的集合。
- 預設依序執行 `--parallelism auto 1`：`auto` 不設定 `GOMAXPROCS`，使用同一
  Go runtime 在設備上實際偵測的並行度；`1` 為額外控制組。每輪原始輸出記錄
  OS／架構／Go 版本／NumCPU／GOMAXPROCS。
- 每個 native run 先記錄 10 秒基線，再順序執行逐次測量、benchmark、profile，
  最後記錄 5 秒恢復期。每秒收集全機各 CPU counter、頻率、溫度、memory／PSI，
  以及正式 Mihomo 和測試程序的 CPU／RSS。觀測器本身也是少量額外負載。
- 每個條件區塊記錄開始／結束的 router Unix 時間，可對齊 telemetry。
  原始檔案與個別原生測試結果分別保留在 `native-auto`、`native-1`。
- 測後讀回相同正式 PID／程序啟動時間、core／config hash 及 boot ID；任何變動
  都保留證據並停止，不把它當作受控的穩定現場。

輸出位於 `.runtime/smart-selection-scaling/router-<UTC run-id>/`。
這能量到設備在該負載下的實際時間，仍不代表正式 Smart 程序的所有流量、模型、
歷史 DB、出口協議與遠端網路狀態都已重現，也不作產品功能驗收。

## 持續失敗與放大

```sh
python3.14 scripts/smart-selection-scaling/failure.py
```

這是後續獨立實驗，不能以先前全成功的耗時結果代替。使用正式 R5C、相同鎖定
來源／Go 版本／`with_gvisor`，比較 50 與 2377 候選，預設每個情境 3 輪。

- 走實際 `NewSmart`、`CompatibleProvider`、`HealthCheck`、HTTP adapter、connection
  tracker 與私有 Smart DB。呼叫產品的 `applyHostFailLimit` 建立成熟 group 的狀態。
  優先規則維持自動選擇的六層規則；所有節點命名為同層 HK，固定 RTT facts 按 index
  排序，使壞候選確實排在前端。沒有替換正式 binary、正式 DB 或正式路由。
- 同一 episode 的 Smart／失敗記錄／winner 不重置。一般連續呼叫 20 次，每次返回後
  100 ms 再試，應用 deadline 為 500 ms；另以 4 次、6 秒 caller deadline 觀察 Smart
  內部原有的 5 秒逾時。這是明確指定的 caller 重試模型，不是宣稱所有 App 都如此。
- 受控 endpoint 對健康檢查目標持續回 204，對真正的應用目標分別注入 CONNECT 503、
  CONNECT 無回覆、CONNECT 成功後不回 payload。這模擬健康探測綠燈、特定目標失敗的
  條件；沒有把健康檢查本身失效與此情況混在一起。
- 包含全部目標失敗、已快取 winner 單獨失效而其他候選正常、前 50 個目標失敗但第 51
  個可用的情況。最後一項以直接 CONNECT＋payload oracle 驗證池外候選確實可用。
- 另測 16 個同時 caller、連續 3 波，分成同 target 與 16 個不同 target。burst 的
  endpoint 在回 503 前等待 100 ms，以提供實際重疊窗口。記錄競選合併與失敗放大，
  不以 caller 數直接假設重試／連線數。
- 每個 episode 最後移除故障並再做一次資料面 oracle；恢復成功與失敗都記錄，
  不把恢復失敗刪掉或當成基礎設施錯誤。caller 重試不等於 Smart 內部自動重試。
- `requests.jsonl` 記錄每次 caller 的耗時、成功／失敗、實際代理嘗試數、winner 前後值、
  host exclusion 與 flood suppression；`episodes.jsonl` 彙整各輪的競選數、真正的
  健康檢查 CONNECT 數與節點覆蓋。計數不包含末尾 recovery caller。
- 原始 episode 的 `followers` 是匹配既有 follower log 的行數；失敗 follower 從 wait
  返回時沒有那條成功 log，因此不能用此欄當全部 waiter 數。失敗合併的主要證據使用
  caller、leader、實際 Dial 與逐 caller error；不從缺 log 推論沒有等待。
- `events.jsonl` 觀察既有 Smart log stream 與實際 DialContext 結果，沒有改動 production
  選擇邏輯；每秒另有與前一實驗相同的 router／正式程序／測試程序資源 trace。

這份測試使用 TLS 目的埠 443 的 Smart 語意，但不重播真實 TLS 應用、WAN、模型或
UDP；loopback 端點是故障 oracle。產物放在 `.runtime/smart-selection-scaling/failures-*`。
首次失敗、私有 snapshot 與輸入 bytes 都保留；使用新的輸出目錄重跑。

責任診斷對照另執行：

```sh
python3.14 scripts/smart-selection-scaling/failure.py --diagnostic
```

診斷模式保留相同端點、成員、實際產品程式與重試 cadence，另外在測試 overlay 中明確
介入兩個私有狀態：`cached_connect_stall_invalidate` 在一次失敗後刪除該測試 group 的
winner；`prefix50_resetflood` 在每個 caller 前重設該測試 group 的 flood count／flag。
這是隔離可執行檔中的因果對照，不是正式核心修復、推薦配置或已接受的策略變更。
prefix 案例在兩個模式都跑 40 次；cached timeout 案例均跑 20 次。原始 normal variant
也在同一份 executable／隨機 episode 順序下重跑，避免把不同 source／負載窗口當成因果。
