# Smart 選路觀測資料

localClash 的獨立 `logs collect` 訂閱 Mihomo controller debug 日誌；同一程序每
30 秒處理新增記錄及清理過期資料。預設保留 10 分鐘診斷明細及一天分鐘摘要，
整體容量上限 **64 MiB**。採集器的 `--external-rewards` 預設為 apply，使用下文的
帶寬交付模型發布選路快照；收集與清理不改 YAML、不重啟 Mihomo。容量不足會在
收集程序內維護並重試，其他儲存／格式錯誤仍明確停止；既有 runtime 繼續運作，
已發布加分沿用原本到期語意，未成功入庫的資料不會冒充新快照。

`storage-layout.json` 版本 2 指向 `bounded/state.db` 小型游標／片段目錄、
`bounded/details/*.db` 不可變分鐘明細片段（事件內容壓縮，索引維持原始時間），以及
`bounded/summaries/<UTC-hour>/*.json.gz` 分鐘摘要。整分鐘清理會在 10 分鐘邊界外
保留最多一個分鐘桶；同一批次全部分片一起折算。摘要保留 bytes、實際採樣時長、
同來源／服務／協定／完整鏈的單窗峰值與時間、無下行時長、事件計數及異常／選路代表
證據，缺片與未知不補零。摘要不參與即時計分，也不能重新分類成另一份服務 mapping。
`logs observations` 的原有明細欄位只描述仍在工作窗內的資料；另以
`minute_summaries` 和 `summary_traffic_gaps` 返回歷史整分鐘資料，部分分鐘篩選仍是整桶。

64 MiB 預算分配為明細 24 MiB、壓縮摘要 32 MiB、狀態與索引 4 MiB、採集緩衝及其
metadata 4 MiB；寫入預留索引／交易空間。容量不足時保留已提交資料並報錯，不提早刪除
仍有效的計分證據，也不靜默縮短一天摘要。摘要先以獨立交易提交正常到期的目錄清理，
再刪除對應檔案、折算舊明細；避免新摘要滿額時，連已到期的檔案也無法回收。
後續折算失敗不回滾已完成的到期回收，刪檔中斷留下的未引用摘要由下輪清理。
明細和摘要整段刪檔釋放磁碟；只有小型
catalog 在必要時縮檔，先嘗試在狀態預算內完成。若新舊 catalog 並存所需空間不足，
會在獨占觀測寫入鎖期間，借用明細與摘要區尚未使用的配額重試一次；不借用 archive
保留空間、不提高總上限，也不提早刪除有效資料。新 catalog 仍須符合原本的狀態上限，
成功後才原子替換；空間仍不足或替換前發生 I/O 錯誤時保留原 catalog 並明確報錯。
`catalog-compaction-status.json` 保存最後一次壓縮的原始錯誤、所需／可用空間、
策略、嘗試次數與最終結果，後續不需壓縮的輪詢不會抹去它；重試成功為
`state: recovered`。`storage-status.json` 記錄最近清理時間、
各層用量、配額和單調遞增的來源時間淘汰水位；`logs storage --json` 也列出狀態、明細、
摘要和封存的各自配額。摘要容量錯誤附上現有用量、新檔預留量及該層上限，區分內部配額
與實體磁碟空間。重啟、重讀、匯入都不能復活水位之前的資料。

常駐採集另外涵蓋啟動、週期入庫及封存刪除前回呼的容量拒絕。失敗交易先退回、
保留來源／游標，立即維護一次並重試；仍不足時依既有觀測間隔等待後再試，
不把程序交給 procd 反覆啟停至停止重試。維護只回收未提交片段及正常到期資料，
不提高配額、不刪除仍有效的證據。`storage-retry-startup.json`、
`storage-retry-ingestion.json`、`storage-retry-retirement.json` 分別保存初次／最近錯誤、
嘗試次數、下次重試時間，以及 `retrying`、`waiting_capacity`、`recovered`、`failed`
或 `cancelled` 狀態；一般成功輪詢不抹除上次恢復記錄。非容量的 I/O、資料損壞、
無法保存重試診斷等錯誤不會被當成可重試容量問題。停止程序可取消等待；
尚未入庫成功的封存不會因此刪除。單次 `logs observe --once` 仍明確回傳容量失敗。

第一次 `logs collect` 自動唯讀遷移舊 `observations.db`：逐分鐘轉換最近一天、只留下
10 分鐘明細，提交新格式後才刪舊庫。遷移中斷或容量不足時舊庫保留，可重試；既有舊庫
在切換前仍佔其原有空間，遷移暫存受新模式預算約束，不複製整份舊庫。

LuCI「進階 → 開發者日誌」提供預設關閉的原始日誌開關；CLI 使用：

```sh
localclash logs storage --json
localclash logs storage --developer-raw true --json
localclash logs storage --developer-raw false --json
```

開啟後整體上限為 **15 GiB**；預設分配為狀態與索引 **64 MiB**、明細 **384 MiB**、
壓縮摘要 **512 MiB**，其餘 **14,400 MiB** 用於原始封存及其 metadata。
既有 `storage-policy.json` 不需改寫即可取得新版配額；一般模式仍維持原有 64 MiB 分配。
自訂較小的一般預算時，開發者模式的結構化資料預算按 16 倍放大、最多 1 GiB，
封存使用總額扣除各層預留後的餘額。完整的 controller debug 資訊沿用既有秘密遮蔽與
結構化 JSON 序列化；不保證 payload 逐位元相同。
最多保存 48 小時（容量或時間先到先清理）。預設模式只保存觀測
標記、Smart 回退診斷及收集狀態作為短期採集緩衝。設定持久保存於 Core 的 `storage-policy.json`，
採集器在既有 30 秒清理週期內套用，不重啟 MCP 或 Mihomo；關閉時先確認必要資料已處理，
再移除額外 raw 片段。即使關閉時採集器未運行，下次啟動也會清理；已清理的 raw 無法復原。
更新後若既有未到期原始封存已超過重新分配的保留額，啟動會明確報錯並保留來源，
不因版本重新分配而直接刪除證據；運行中 raw 模式縮小保留額也有相同保護。
正常的到期清理及新增日誌達到容量上限時的輪替維持原本行為，刪除前仍須先完成入庫。

收集器使用有界佇列背壓，佇列滿時等待寫入，不在本機直接丟棄已接收的記錄；同批收到的
記錄一起寫入，正常停止會先停止來源、排清佇列，再完成最後入庫。觀測入庫等待容量時，
raw 採集仍可繼續；若 archive 淘汰本身也等待入庫，則保留來源並背壓等待。
非容量的儲存失敗仍明確終止收集器，不宣稱已持久化尚未成功寫出的資料。
Mihomo 上游串流仍沒有序號或重播保證，
背壓不能證明上游從未漏送。

整合的 `logs collect` 在容量／時間淘汰（包含啟動時整理）前，會先交易入庫即將刪除的
片段；入庫失敗或封閉片段有未完成尾行時保留來源並報錯。已消費片段可用既有游標唯讀
確認，不需等待長查詢的寫入鎖。觀測讀取與刪檔以 archive 的 `segments.lock` 協調，
避免列出檔案後被輪替刪除；來源記錄不由觀測器移動或截斷。單片段入庫不推進整輪的
`last_poll`。舊事件、gap 與十進位位移游標格式保持相容，不回填已遺失的歷史日誌。

採集器開啟封存時重算區塊用量及最早分鐘，後續按追加與成功刪檔增減用量。
只有到期界線觸及最早分鐘時才掃描片段，時鐘回撥時也檢查較晚加入的舊分鐘。
每輪仍會在讀取鎖內比對每個檔案的大小和游標，只開啟有變動的檔案。
晚到的尾行、截斷與淘汰前入庫沿用原有交易及缺口記錄。
同一分鐘有多個明細分片時，最近訊號和摘要取各自最新的事件時間。
最近下載速率取最後一筆有量測值的事件，時間相同按事件 ID 排序。
同一批流量的路徑按來源 `part_index` 重組，不依賴分片檔名。

LuCI 的 `service_ensure`／`service_start` 及 Core 的路由器部署腳本會在
`localclash-mcp` 內建立獨立的 procd `log_collector` instance，使用現有 Core 的
`logs collect`。服務開機啟動、Core 更新及服務重啟會一併帶起收集器，不啟停 Mihomo。
它把原始 archive 保存至 `<workdir>/.runtime/observations/archive`，外部表仍在
`<workdir>/.runtime/observations/smart`；查詢的 `last_poll.archive_dir` 可讀回來源。
這個整合入口需要支援 `logs collect --observations-dir` 的 Core。
收集器 instance 明確使用 `respawn 3600 5 0`：若 I/O 或其他錯誤仍令收集程序退出，
procd 每 5 秒重新啟動這個 instance，重開檔案、資料庫與日誌串流，不因六次失敗而永久停採。
這層恢復不根據錯誤文字判斷根因，也不把重新啟動當成資料已恢復；錯誤仍輸出到系統日誌，
必須以新封存及已提交觀測核對。其他 instance 的監護設定與 Mihomo 不變；
使用者主動停止服務時仍停止，不自動重新啟用。

觀測資料應放在可承載所選模式的持久分區。可在收集器尚未啟動且目錄不存在時，將
`<workdir>/.runtime/observations` 明確連到該分區的專用目錄；`archive` 與 `smart`
本身保持為實際目錄。服務發現這個連結的目標不可用時會明確報錯，不在根分區另建替代
資料。不要同時啟用另一個手動 `logs collect` 或舊的獨立 collector init 服務。

`logs observe` 也可單獨週期讀取同一 archive；`--once` 可重讀一次。來源游標與事件在
同一 bbolt 交易提交，重啟／重讀按事件 ID 去重。來源最後一行尚未寫完時留待下輪。
儲存目錄為 0700、資料庫為 0600；包含內網來源與目的地，不是可提交的 source。

```sh
localclash logs observe --once --json
localclash logs import-report --input /absolute/path/localclash-runtime-report.txt --json
localclash logs observations --since 2026-12-04T00:00:00+08:00 --until 2026-12-05T00:00:00+08:00 --events --json
```

`observations` 可用 `--group`、`--node`、`--target`、`--network`、`--core-version`
篩選。時間以事件發生時間篩選，since 包含、until 不包含。`original_at` 保留來源時間文字
與小數秒；`received_at` 是原始 collector 收到或報告採集的時間，查詢時不重設新鮮度。
每個群組／節點／版本／目標／協定／地址家族分開彙總，提供最近證據時間與資料年齡。
資料庫以事件 ID 去重、以 UTC 奈秒時間索引查詢；週期寫入不載入全部歷史。`last_poll`
顯示最後成功讀取 archive 的時間，與節點最近事件時間分開，空閒輪詢不刷新節點證據。

新版 Smart 的 `[SmartObservation]` JSON schema 1 提供 `association_opened`、
`first_write`、`first_reply`、`no_reply`、`association_closed`。`flow_id` 在同一
Smart 通道生命週期固定；UDP 的通道建立、實際傳出、回包是三種不同證據。回包僅證明
收到 UDP 資料，不宣告應用請求成功。`no_reply` 是原有觀測門檻當下尚未收到回包，
遲來回包仍記錄為 `first_reply`，不把它當作永久失敗。核心的 winner、冷卻及既有通道
生命週期保持原語意。

舊版 `Denied unanswered UDP exit` 另記為 `cooldown`，保留 duration、upload、until。
它不等於全部嘗試數，不能與 `no_reply` 流量數直接相加。同一通道若已在冷卻中，舊告警
可能被抑制。報告有 `evidence.udp_reply_observations` 時使用其逐筆版本；缺少時保留
版本未知，不用採集當下版本推定更新前日誌。舊 controller payload 缺事件時間時明確以
`time_basis: received` 標示；不得聲稱其具有原始小數秒精度。

controller stream 沒有序號且可能丟事件，斷線、歷史 queue overflow、容量淘汰等 gap 保留。
因此 `attempt_total` 與完整覆蓋仍未知，`coverage_complete` 為 false；有結構化資料時
提供的是 **已觀測** 的通道／傳出／回包／時限內未回包樣本數，不輸出偽精確的失敗率。
沒有新告警不表示恢復；舊事件不自動轉成當前故障。未取得的出口連線指紋留空並列於
`missing`，節點名稱不作為跨訂閱變更的永久身分。

帶寬觀測也使用同一表與輪詢，不依賴 YouTube 名單。新增的 `[SmartThroughput]` JSON 事件為
`throughput_window`、`throughput_signal` 與 `throughput_summary`，涵蓋經 Smart 的非內部 TCP／UDP 連線及
其他端口。每 30 秒對有傳輸活動的窗口記錄 byte 差量與均速，持續平坦但偏慢的長連線也有
速度基線；此週期選擇對齊 collector 的預設輪詢，不另加 timer。signal 記錄持續下載低速
或相對速率下降的實測窗口；summary 在連線關閉時記錄總上傳／
下載 bytes、完整生命週期均速及 tracker 峰值（單位均為 bytes/s），並保留採樣中有下行及
無下行時長。`bandwidth.window_start`、`duration` 及 `at` 描述速率分母；摘要的
`rate_basis: connection_lifetime` 包含停頓，不能與短窗口均速混用。收不到 tracker 就不補
零。峰值的 `peak_rate_basis: tracker_lifetime` 表示 tracker 的整段連線峰值，並非該窗口的
峰值。完全沒有傳輸活動的窗口略過；本階段仍沒有全部下載的速度分布或完整分母。
有下行時長是採樣窗口內 byte counter 有增加的時間，不能當作 socket 真正忙碌時間。
`duration` 依核心單調時鐘量測；校時時仍保留原始牆鐘時間，不以兩個時間戳差改寫速率。
獨立標記讓舊版 UDP-only 收集器忽略帶寬事件，仍可正常收集原有 UDP 事件。

低速窗口沿用核心既有的 16 KiB/s、2.5 秒及最少 16 KiB 下行量；相對下降沿用連續兩個
完整窗口低於該連線參考速率 75% 的算法。只有持續有下行、下載主導的流量建立證據；
無下行窗口重置判定。這些是記錄條件，不是應用所需碼率或可用鏈路容量，也無法由無下行
判定是播放器暫停、伺服器停頓或網路故障。新增觀測不更改既有主動處置資格及選路。

舊 `Observed low throughput`、`Throughput evidence`、`Suspect active connection`、
`Confirmed active degradation` 各保存為獨立 legacy phase。缺 flow_id／協定／版本時
保留未知，不能把幾個 phase 相加當作低速連線數，也不能把舊 evidence 中未填入的零速率
當成實測零。可從原有 bytes/duration 計算窗口均速；原始僅有速率的欄位標記為
`legacy_rounded`。查詢的 `bandwidth` 計數與 UDP 生命週期計數分開；彙總的下載 bytes
只累計已關閉連線的結構化摘要，不重複加總可能重疊的低速窗口。`--events` 可查看每筆
量測及來源時間；同一 flow 的不同時刻低速訊號分開保存，重讀同一訊號則去重。

本階段只保存與查詢資料。下述帶寬建議分在查詢時計算新鮮度；地區倍率合成、Smart 權重
套用與選路處置仍需另行決定，不由這份表自動啟用。

## 主池回退與縮池的離線回放

請從封存副本讀取完整的 `mihomo-*.jsonl` 片段。以下兩個回放命令只輸出分析結果，
不搭建觀測資料庫、不改 Smart 權重或 provider。封存、樣本和逐筆輸出都只供本機診斷。

```sh
localclash logs replay-fallbacks --archive-dir /path/to/archive-copy \
  --since 2026-12-16T21:40:00+08:00 --until 2026-12-16T22:09:00+08:00 --events --json
```

時間按收到日誌的時間篩選，含起點、不含終點。支援分階段診斷的 Smart 在主池
`[Smart] Fallback` 同一行附加 `[SmartFallback]`，備援結束時另記一行。
`request_id` 只關聯本次隧道請求，`handoff` 區分同一請求內的重試，兩者合併配對。
重複階段只計一次，內容衝突則報錯。缺失的主池、備援及封存缺口各自計數。
不加 `--events` 只看匯總。回退標記本身不進入計分。

- `selection`、`members`、`candidates` 描述最後一輪選擇。命中快取可只有一個候選。
- `launches` 是本階段實際發起的次數。`distinct` 是跨輪去重後的排除數，含
  `shared` 繼承的排除項，因此單一出口可能試了多次，跟隨者也可能一次都沒撥號。
- `cache_ref` 只識別一次記憶體快取發布。觸碰續期保留它，重新選中同一出口或重啟程序
  都會換識別。`single_cached_deadlines` 分協定統計單一出口有啟動撥號、主池交付前
  逾時後回退的快取。每組請求與快取只計一次，`publications_across_requests` 是至少
  涉及兩個不同請求的快取數。缺少識別的舊紀錄不納入。
- `connected` 僅表示建立連線或 UDP 關聯。`paired_responses_observed` 另核對備援的
  TCP 成功首次讀取或 UDP 有下行的首次回應。TCP 時序與隧道錯誤警告需要開發者原始日誌。
- 舊版只有 `attempted` 時，協定保留為 `unknown`。沒有請求識別碼的雙重失敗警告
  另列，不按時間猜配，不把缺失的回應當成失敗。

支援逾時重選的 Smart 只在主池使用快取的單一 UDP 出口、交付前撥號逾時且
確定轉往備援時移除該次快取。下次請求重新選擇，仍有可能選中同一出口。
其他請求已發布的新快取、重試成功、取消、固定出口及交付後等待回應都不適用。
評分、健康門檻、當次重試數和期限不變。可用 `cache_ref` 分辨同一發布反覆逾時
及重新選出相同出口兩種情況，並分別核對主池的啟動數和備援首次回應。

縮池比較另需在 Smart 自動池每次更新後盡快從同台路由器讀取一次樣本。
在受限目錄中依更新時間追加，每次更新只留一筆，將結果與同期開發者封存副本放在一起。

```sh
umask 077
localclash-pools sample-automatic --runtime /root/localclash/.runtime/mihomo >> automatic.jsonl
localclash logs replay-pools --archive-dir /path/to/archive-copy \
  --samples automatic.jsonl --health-lag 1s --margin 3s --json
```

採樣讀取運行中 controller 的清單、權重與實際成員，以及本機既有的 Cloudflare（CF）
檢測結果。沿用既有健康檢查，不另發探測。樣本保留名稱雜湊、別名分組、穩定出口 ID、
健康和交付摘要及當輪適用的排除標記，不含訂閱定義或黑名單檔案。
名稱雜湊可能被比對，仍需保密。若無法確認出口 ID、成員重複或採樣跨版，先檢查來源。

回放以同一輪實際前次成員比較 15 組方案，池上限從 200 至 64。
首組 200／24 對應主池策略，第二組 200／10 供舊策略對照。前者最多保留 24 個
有近期交付實績的合資格出口，且不超過池上限的六分之一。未滿池時全數合資格出口
都可入池。較小上限只供離線比較，維持健康門檻及未量測出口探索規則。每次換訂閱、
取樣中斷後首筆只作前次成員。需有對應的 provider 更新和下一個邊界，跳過日誌缺口
或過晚的清單。預設依發布前一秒的健康記錄重算，兩端各排除三秒，且僅納入採樣完成後
建立並觀察到首次成功讀取的 TCP 流或首次正下行的 UDP 關聯。權重及交付資料來自採樣，
無法完全還原當時排序。

先核對 `baseline_overlap`、`actual_endpoint_rounds` 及首組 `selected_endpoint_rounds`，
並按 CF 資料來源解讀可比較的輪次。

- `rounds_with_cf_history` 有可用的當輪狀態，依 `cf_excluded` 在保留名額分配前排除出口。
- `rounds_bounded_by_membership` 缺少當輪狀態且主池未滿。以當輪已發布的出口 ID 限定範圍，
  仍須通過重算的健康門檻。晚於該輪發布的 CF 檢測結果不可回填。
- `full_rounds_without_cf_history` 缺少當輪狀態且池已滿，無法據此推斷池外出口是否被排除。

比較方案時優先使用各組 `recorded_pool_deliveries`。其中 `retained`、`excluded_tcp`、
`excluded_udp` 的總和涵蓋當輪實際池內能對上出口的成功交付，包含重算基準漏掉的出口。
原有的 `retained_deliveries` 和同層排除數只計實際池與重算基準的交集。
排除數無法預測替代出口的成功率或延遲。

當合資格出口數量超過池上限，`history_reservations` 累計各輪實際使用的歷史名額。
其中只有在一般排序中落在上限以外的出口才計入 `history_promotions`，兩者相減可得
原本就會入池的名額。`deliveries_on_promoted_exits` 累計這些額外入池出口的成功交付，
未扣除其他出口被擠出的影響。

## 同來源、同服務的短時間合計

`[TrafficSample]` schema 1 由 Mihomo statistic manager 既有約一秒 tick 讀取外部 TCP／UDP tracker，包含 DIRECT；不依賴是否選中 Smart，不計 INNER 或不向 manager 記帳的內部 tracker。核心保留來源 IP、實際 host、協定及完整代理鏈；服務分類只由 LocalClash 執行。各連線的 bytes 差量共用 window sequence、起訖時間與單調時鐘 duration，先合計同一窗口的 bytes 再除以 duration；不相加各流 lifetime peak。新事件不觸發選路、權重、冷卻或關閉。

約一秒的原始窗口每 30 秒封裝成多個 part。`runtime_id`、`batch_sequence`、`part_index`、`part_count` 用於去重及檢查漏資料；tracker 在 tick 前關閉時也保存最後差量。仍有連線但沒有收到下行的窗口保留零，無連線時不補停頓。程序退出前尚未封裝的資料可能遺失；解析度與排程抖動由實際 duration 呈現，無法重建一秒以下的真正瞬時峰值。這些新輸出同樣需要 `logs collect` 的 debug controller 訂閱，無須改 stdout log-level。

`logs observations` 的 `service_bandwidth` 依路由器所見的來源 IP、服務、Mihomo 版本及 runtime 分組。`--events` 提供逐窗口速率、同時連線數與各 host／協定／代理鏈差量；另有已觀測下載／上傳總量、峰值及其時間、最後速率、已觀測時長、無下行時長、最長連續無下行時長。查詢時間按窗口結束時間（since 包含、until 不包含），不按延後封裝／收取時間。單條連線在窗口內曾存在即計入該窗口連線數，不等於窗口結束瞬間的連線數。

```sh
localclash logs observations --source-ip 192.0.2.10 --service figma.com --events --json
```

預設服務以 Public Suffix List 的可註冊主網域分組，例如 `www.figma.com` 與 `static.figma.com` 同屬 `figma.com`；共享託管平台的不同租戶保持分開，僅有目的 IP 時使用 IP。來源缺失或目的地不明的 part 保留原文並列於 `unattributed_traffic_parts`，不把所有未知裝置混成一台。來源 IP 不是永久裝置 ID；NAT、IPv4／IPv6 或 DHCP 改址仍需外部裝置對照。

跨主網域服務可在觀測目錄的 `services.json` 明確指定（只影響觀測查詢）：

```json
[{"name":"Figma","domains":["figma.com","figma.site","figma.app"]}]
```

查詢使用最長網域後綴匹配，重複後綴視為歸屬衝突；結果保留 `service_basis` 和 mapping SHA。不以同一出口 IP、寬泛 GeoSite 規則或同時出現就判定兩個服務相同。變更 mapping 可以重新分類既有原始樣本，不改歷史 byte 差量。

part 不齊、時鐘欄位不一致的 batch 列入 `traffic_gaps`，不輸出該 batch 的合計速率或零速率停頓；漏掉整個 batch 時保留 batch 序號缺口，後續窗口不跨過缺口延續停頓。缺第一／最後整段、程序退出或未啟動 collector 的範圍仍不能證明完整。`--node`、`--group`、`--network` 篩選時只合計選中的代理鏈／協定子集。舊 UDP／30 秒每流事件保留原語意，不拿來填補逐秒合計。

無下行只表示採樣窗口中有被追蹤的連線、沒有新增下載 bytes；使用者暫停、等待伺服器、keep-alive 與真正卡住都可能如此。應用是否成功載入或可操作仍需應用端／使用者的同時段結果，不能由路由器吞吐量直接判定。明細／摘要和 raw 使用各自的保留政策，不能以其保留期宣稱完整覆蓋。

## 高帶寬實績的建議加分

`logs observations` 同時輸出 `bandwidth_rewards` 外部建議表及 `reward_policy`。模型
`positive_bandwidth_v1` 只讀既有持久樣本，在查詢時計算；不寫回資料庫、不產生 Smart
權重，也不改 winner、選路、冷卻或連線。舊表不需遷移；原有 UDP 與帶寬彙總保持原語意。

建議表按服務、TCP／UDP、**完整且有序的代理鏈**、Mihomo 版本與 runtime 分開。先合計
同一來源、同一採樣窗口內，符合該服務／協定／完整鏈的 host 差量，再除以核心實測
duration。不同裝置的峰值不相加，TCP 不繼承 UDP 的實績，`新加坡 via 美國` 的證據也
不分別歸功於每一跳。DIRECT 可以保留實績；INNER 已由核心採樣器排除。同一服務總速率
可能混合協定與出口，因此不直接拿 `service_bandwidth` 的峰值作為個別代理鏈的證據。

每個完整窗口的原始建議分為實測下載 **MB/s**（十進位，1 MB = 1,000,000 bytes），
1 MB/s 對應 1 分。以該窗口實際結束時間計算證據年齡，再取新鮮度折算後最強的一筆：

```text
窗口分 = (download_bytes_per_second / 1,000,000) × 2 ^ (-證據年齡 / 半衰期)
建議加分 = max(該服務／協定／完整鏈各來源窗口的窗口分)
```

半衰期預設 **1 小時**，是供後續觀察調整的初始模型選擇，不是已證實的最佳參數。
`--reward-half-life` 可指定正數 duration，每次結果明列生效值。例如 20 MB/s 的證據在
一小時後提供 10 分；同時若有新取得的 12 MB/s 證據，建議改取該筆 12 分，歷史峰值仍
保留為 20 MB/s。沒有速度門檻、筆數門檻或負分；低速、空閒不會扣分，也不會刷新舊高峰
的證據時間。多筆樣本只增加可檢視的支持資料，不按日誌行數疊加分數。

```sh
localclash logs observations --service figma.com --network tcp --reward-half-life 1h --json
```

每列包含 `recommended_bonus_points`、本次採用證據的 `undecayed_bonus_points`、
`freshness.evidence_age` 與 `freshness.factor`。`supporting_evidence` 保存被採用窗口的
原始小數秒時間、duration、來源 IP、實收 bytes、速率、連線數、host、batch／window
sequence 和原始 `event_ids`；可用 `--events` 查回來源 part。`historical_peak` 單獨
保存未衰減的最高實績，不能把它的時間換成 `last_observed_at`。

`observed_sources`、`observed_source_windows`、`positive_source_windows` 和
`positive_source_duration` 讓使用者檢視支持資料規模；時長是各來源窗口時長的總和，
不是牆鐘經過時間，也不證明整段鏈路飽和。part 不齊或時鐘欄位不一致的 batch 不參與
加分；未來時間的窗口列入 `future_source_windows`，在查詢時間到達前不給分。缺代理鏈
或沒有可用正向證據時維持中立，`supporting_evidence`、`freshness` 為 null。

鏈名稱仍缺配置指紋，`chain_identity_basis: reported_chain_within_runtime` 與
`missing: [chain_configuration_fingerprint]` 明示這項限制：runtime 隔離不等於證明
同名節點配置永遠不變，也不能把分數轉移到改名／換訂閱後的出口。服務 mapping SHA
同樣保留以便對照分類變更。實績表示這條鏈在當時至少傳送了這些資料，不能由此保證
應用成功、可用容量上限或目前需求。v1 建議分供歷史對照。

## 有期限的外部加分與週期發布

`logs rewards --json` 使用 `positive_bandwidth_v2`，保留在觀察模式及輸出的 `rows` 欄位。`bandwidth_rows` 顯示 apply 模式使用的計算結果，`relative_rows` 保留舊公式供對照。實際發布仍需 controller 確認。
原有 `logs observations` 的 `positive_bandwidth_v1` 欄位保留作相容及對照，並不套用到 Smart。

```sh
localclash logs rewards --output-dir .runtime/observations/smart --json
localclash logs collect --config .runtime/mihomo/config.yaml --external-rewards observe
```

先合計同來源、服務、TCP／UDP、地址家族及完整有序代理鏈的並行連線，再計算：

```text
原始分 = 單窗 MB/s + 同來源、同結束時間的十個連續完整窗口平均 MB/s
有效分 = 原始分 × 2^(-證據年齡 / 20 分鐘)
```

十窗平均使用合計 bytes／實測 duration，不取各窗口速率的算術平均。
不足十窗或中間缺批時，只保留單窗證據，持續項為 null；不以零填缺口。
取仍有效且未被撤銷的最強證據，不按日誌數累加。證據於原始窗口結束後 **33 分鐘**到期；
小流量、心跳、查詢、快取命中與補到的舊 part 都不能延長原期限。這些是已選定的起始模型參數，
不是已證實的最佳預測模型。來源 IP 仍不是永久裝置識別；上述服務、協定與完整鏈的取證統計彼此隔離，apply 出口權重的取用另見下節。

新核心的 TrafficSample 增加 `configuration_id` 及地址家族。配置重載或 provider 節點輸入替換
建立新配置世代，既有 tracker 保留進入路由時的世代；不能只靠同名節點沿用舊分。
遠端 DNS 的目的地地址家族若不可得，核心明示 `unknown`；這項取證量測限制保留於 missing，出口取分不要求新請求具有相同地址家族。
舊樣本缺少欄位（空字串）時仍可查詢原資料及速率，但新模型標為 `scope_unknown`，不發布正向加分。
DIRECT／REJECT／INNER 不作代理節點獎勵。新資料庫索引採相容新增，不改舊事件／cursor 格式。

LuCI「进阶 → Smart 选路」管理持久開關，預設啟用。Core 將選擇保存在受管 Mihomo 工作目錄的
`smart-external-rewards-applied.json`，由 LocalClash 讀取。開關透過既有
`GET /smart/external-rewards`、`PUT /smart/external-rewards` 控制快照的 apply／observe 模式，
不要求額外的 Mihomo policy 介面。切換時立即發布空的對應模式快照，不掃描歷史資料或捏造實績；
下一輪採集發布補回目前有效的證據。重複設定同一個已生效模式不替換原有實績。
停用後，新連線略過外部加分及輪試，採集與觀察快照發布繼續。控制器離線時仍保存設定，
待採集與發布恢復後生效。LuCI 分別顯示保存設定與實際快照狀態，並週期讀回。

`localclash logs reward-policy --json` 回報持久設定 `configured`、核心讀回的 `applied`
與快照版本。核心無法讀回或未確認發布時 `applied` 為 null；尚未收到 apply 快照時為 false，
不代表使用者關閉設定。單筆選路回執的 `applied` 表示該次選路有使用外部加分。
曾發布的附加 policy 開關版本由既有摘要的 `snapshot_mode` 識別，必要時同步其額外閘門；
原本的 Smart 不探測也不依賴該介面，不因此提示更新。

採集器預設 `--external-rewards apply`。未保存開關前，`observe` 使用只觀察的 v2 快照；
保存過開關後，每次發布都以該持久設定決定模式，重啟採集器也不會蓋回設定。
`off` 停止背景發布，先前證據依原始期限失效。開關操作與背景發布共用跨程序鎖，
避免舊模式的在途發布覆蓋已完成的切換。舊核心僅支援 v2 時，apply 發布狀態為 unsupported，採集繼續。
常駐發布器每輪（預設 30 秒）從記憶體窗口讀取採樣和撤銷紀錄，只有完整且時鐘一致的批次可以得分。
沒有新記錄仍計算衰減與清除到期項。HTTP 發布與 archive／觀測寫入分開，控制器失敗不停止原始採集。
發布通知可以合併為最新完整快照，撤銷事件仍逐筆處理。

新 Smart 提供沿用 controller 認證的介面：

```text
GET /smart/external-rewards?summary=true
PUT /smart/external-rewards
```

GET 回傳 runtime、配置身份、支援模型、現行模式、revision、撤銷及接收狀態；不帶 summary 可查各項
當下有效分。PUT 必須帶相同身份、`base_revision`、下一個 revision、計算時間與完整 entries，
整份驗證後原子替換。v2 快照只能使用 observe，relative_bandwidth_v1 才能使用 apply。
舊 revision、舊 runtime／配置、未來時間、重複範圍、非有限分數或延長證據期限均拒收。
每筆使用一個已觀測的精確 host matcher，以便某個目的地失效不撤掉同服務其他 host 的資格；
模型與服務分類只由 LocalClash 計算。

核心在取用時計算已發布分數剩餘衰減並檢查原證據期限，發布停止也不會永久保留舊加分。
observe 快照只提供觀測資料，對應連線回執的 `applied` 為 false。
`[SmartExternalReward]` 紀錄實際完整 tracker 鏈對上的分數與資格，`winner_recheck` 明示
`not_executed_observe_mode`，不能解讀為已發生重評或已修復 winner 黏住。

核心已發生的 TCP 快取信任失效、UDP 無回包門檻及白名單下載確認劣化，另外撤銷能精確關聯的
來源／host／協定／地址家族／群組及節點之帶寬證據，保留原有處置及失敗記帳語意。
晚回包解除待驗證 hold，但不恢復失效前的峰值；新的單窗可先恢復小額證據，十窗項的全部窗口
也必須在失效之後。這些撤銷／恢復事件另存索引，晚到的舊事件不能蓋回較新的狀態。
沒有配置世代或無法唯一關聯的 legacy 記錄保持缺口，不擴大成整個節點的扣分。

發布器將最近結果保存為觀測目錄下的 `external-rewards-status.json`（0600），包含 accepted revision、
目標身份、條目數、最近成功時間或錯誤。舊核心回覆 404 時明示 unsupported，繼續保存日誌，
不以改 YAML 或寬泛倍率當替代。資料封裝與採集各約 30 秒，這不是秒級反應或延遲上限保證。
絕對 MB/s 建議分供 observe 模式使用。apply 模式使用下節的帶寬交付實績。

## 參與選路的帶寬加分

常駐採集器在獨立的 64 MiB 記憶體預算內保留 33 分鐘的評分輸入，另保留一個採樣批次供跨批取證。
同批相同序號的採樣共用時鐘，計數仍分開。記憶體預算只計保留的資料，另有計分時的暫存開銷。
斷線或超額時清空舊證據，重啟後重新累積。磁碟明細的 10 分鐘期限只影響離線查詢範圍。
localClash 與 Mihomo Smart 必須使用一致的半衰期和到期時間，混用舊版時核心會拒絕不符的非空快照。

Host 是裁判出口品質的取證依據，出口權重不要求請求 Host 與取證 Host 相同。
沿用既有權重 API 與 `relative_bandwidth_v1` 快照，來源、Host、地址家族及
完整鏈繼續保留在證據中，供評分與精確撤銷。新連線在原分流合資格的候選中按出口
及協定取分，不匹配評分的 Host、來源、地址家族或上層網站群組；不同 Host 的多份
證據取該出口當下最佳有效分，不累加，不刷新原時效。

LocalClash 將請求與取證分開顯示：selected 回執的 destination／source_ip 屬本次請求，
關聯 decision_evidence 的 Hosts／來源與速率屬評分證據。跨 Host 使用權重時，服務
篩選依本次請求的 Host，不把證據服務改成請求服務。

### 發布算法 bandwidth_delivery_v1

LocalClash 的 `scoring_model` 標示計分算法。`model: relative_bandwidth_v1` 仍是
Mihomo 接受的 apply 快照格式。兩者的版本獨立，Mihomo 不讀取本機稽核欄位。

1. 只採信內建帶寬角色 Host 的下行窗口。相同來源、服務、配置世代、協定、地址家族、
   有序代理鏈和精確 Host 才合計。每筆發布證據只對應一個 Host，撤銷時可精確比對。
   查詢及離線用的角色、需求及回應旁表不會改變正式權重。
2. 對 1、5、10 個連續有正向交付的窗口分別給 0.20、0.45、0.65 的可信度。
   時間分母取實測 duration、牆鐘跨度與窗口數乘一秒三者中的最大值。
   持續窗的計分速率 v 取整段平均與各窗正規化速率的中位數較小者（偶數取下中位數），
   避免一個尖峰加數個微量心跳被當成持續高速。保留實測平均和計分速率供核對。
   實收至少 1,000,000 bytes 且 v 超過 1 MB/s 才有絕對分。
   `絕對分 = 0.60 × min(1, ln(v) / ln(20)) × 可信度`。單次下載即可得分，窗口不累加。
3. 相對比較限定同來源、服務、精確 Host、協定、已知且相同的地址家族、上層代理鏈和窗數。
   每個出口先選最高計分速率，取實收量與時間都在兩倍內的最強對手。
   地址家族未知仍可獨立得分。有可比的合格出口時，按對手速度 u 試算 `絕對分 × (1 + 0.15 × max(0, (v−u)/(v+u)))`。
   時間取雙方最早的正向 tick，與獨立證據各自衰減後擇高，沒有對手仍保留獨立證據。
4. 從證據時間起 20 分鐘半衰、33 分鐘到期。發布時有效分低於 0.02 則連同原始分一起歸零，
   原本的輪試資格及手動固定語意保留。門檻只在產生快照時檢查，核心會在兩次發布間
   繼續衰減，讀回值可能暫時低於 2%。缺乏下載需求的證據不會扣分。已確認的同範圍撤銷
   使舊證據失效，恢復須有新交付。沒有把歷史峰值重發為新實績。

### 請求用途與倍率 request_purpose_v1

只有控制器宣告 `supports_request_policy=true` 時，localClash 才在 apply 快照中附上
`request_policy`。核心驗證整份快照後原子替換，ACK 的 `request_policy_version`
必須與發布版本相符。舊核心不接收新欄位，沒有規則的快照保留全額加分。
支援與否、實際接收的策略版本、持久開關和單次選線的 `applied` 各自獨立。

核心先按請求範圍及短期重用情況調整各份證據，再依出口與協定選出最高有效分，最後套用用途倍率。
候選權重為 `原生權重 × (1 + 有效加分 × 用途倍率)`。例如出口加分 8%，
下載使用 8%，一般請求使用 4%，通訊使用 2%。發布的 2% 門檻只在縮放前檢查。
原生候選資格、輪試預算、手動固定、撤銷及到期時間均維持原義。

| 內建請求用途 | 保留的加分 | 匹配依據 |
|---|---:|---|
| 下載、影片 | 100% | 明確封裝檔或媒體 Host，以及 GitHub 群組內的 Azure Blob |
| 通訊、延遲敏感 | 25% | 明確控制通道、API 及 Telegram API／Web 等規則 |
| 一般或用途未知 | 50% | 其餘目的地，含只有 IP 的請求 |

規則來自 localClash 內建表。精確域名優先，再取最長的整段域名後綴。
相同域名與匹配方式下優先採用符合的群組限定，由 Smart 往外找最近的群組。
這些提示不會擴大頻寬取證名單，離線輸入也不會寫進正式快照。

成功回執上的 `request_purpose`、`request_factor`、`request_policy_version` 對應當次請求。
`effective_points` 已包含倍率。比較同批候選的 `unweighted_first`、`full_reward_first`
及 `weighted_first` 可分別核對原生排序、已調整範圍及重用但未縮放用途的排序和實際倍率排序。
若降權讓原生路徑接手，額外的 `external_reward_observed` 以
`winner_recheck=request_policy_native` 記錄撥號前的變化，鏈中只有群組。
這類紀錄沒有選中出口，回放時單列於 `request_policy_native_by_purpose`。

### 未分類證據的重用

核心支援 `supports_evidence_scope` 時，未分類證據在同來源且同主機、僅同主機、
僅同來源、皆不相同四種情況下，範圍倍率依序為 1、0.75、0.5、0。
已分類頻寬證據用於 `general`，且已知來源和主機都不同時，範圍倍率為 0.25。

協商 `supports_bandwidth_proof_id` 後，Core 在快照附上 `bandwidth_proof_id`。
同一份證據跨 revision 延續計數。同一來源對同一目的主機的 `general` 請求，
若已在過去 30 秒使用該份跨主機未分類證據至少三次，這次額外乘 0.5。
例如原本 8% 的加分先乘範圍 0.5、重用 0.5、用途 0.5，最後加分 1%。
只有普通首選建立通道或成功交由替補時才計次。輪試、單純查詢及交回原生選路均不計。
程序最多保留 4096 筆，換配置或停用時清除。缺少證據 ID 時沿用原先倍率。

`selection_comparison.preferred_evidence.reuse` 記錄同一證據的先前使用次數、
同來源與用途對同一目的的次數和實際折扣。`weights` 提供同一優先層的候選數、
原生前兩名差距 `native_lead`、原生第一名和加分勝者的原生權重差 `native_gap`，
以及兩者在另一種排序中的名次。`before_repeat_first` 保留套用途倍率但不打重用折扣的首位。
`displaced_evidence` 可用來辨識同一出口改用另一份證據。折扣讓原生路徑接手時，
`repeat_native_handoffs` 單列撥號前觀測，可能與用途降權接手重疊。

### 舊相對公式與選路邊界

`logs rewards` 的 `relative_rows` 按同一來源、服務、協定、地址家族及同一組上層代理鏈比較不同末端出口。每個出口取最近兩段由不同連線交付的下載。TrafficSample 的 first_download_flow、last_download_flow 是程序內遞增序號，只計實際交付下行的連線。同一連線跨窗口只算一份樣本。多工應用的下載操作可能與連線邊界不同。

四段下載均有連續十個正下行窗口時，比較各段最近十窗實收速率。短下載比較各段峰值，四段的傳輸量須在兩倍範圍內。慢側最快值為 B、快側最慢值為 A，只有 A 大於 B 才給原始加分 (A−B)/(A+B)。若有多個可比出口，使用最小優勢。這是交付實績的比較，需求受限仍可能影響量測。

有效加分採 20 分鐘半衰期，從比較所用最舊速率樣本起計，33 分鐘到期。當兩者區間重疊或新樣本顯示優勢消失，舊公式對照分歸零。核心已確認的同範圍劣化立即停用該證據。外部得分只乘在合資格候選的原生權重上，倍率為 1 + 有效加分；試用與加分選擇只服務當次新請求。

Smart 在 apply 快照有效期間，出口模式依來源、用途、協定與地址家族共用輪試次數，主池交接備援時同一請求不重複計次。舊模式依 Smart 群組及協定計數。沒有下載樣本的服務也可試用，每十個新請求給一個健康替代出口優先撥號的機會。已有一份獨立下載的候選可取得一次確認，其他機會依試用次序輪替。已手動固定的 Smart 群組維持人工選擇。TCP 首選失敗時立即開放原生候選，普通加分等待上限為剩餘撥號時間的一半，UDP 沿用封包通道候選重試。`external_reward_selected` 記錄成功建立通道的出口與 alternative_trial、relative_advantage 或 preferred_dial_fallback，實際交付量由 TrafficSample 核對。debug 日誌的 `Relative request` 帶有該範圍的新請求序號與快照 revision，`Relative trial` 和 `Relative trial choice` 可核對輪試當時的合資格出口數、原出口與替代出口。

TCP 輪試取剩餘撥號時間一半與先行上限的較小值。兩種等待基準分開學習，
各自使用最近 30 分鐘至多 16 筆完整的首選交付或 `preferred_race_lost`。
提前競速、明確傳輸錯誤和取消都不回填基準。開放替補時首選仍可勝出，原撥號期限不變。

啟用撥號失敗回退的主池先取得一半總預算。若首選原定可先行 1200 至 1250 ms，
支援此機制的 Smart 在出口模式下以已驗證出口 ID 跨服務累積結果。
最近一次完整競速落敗且落敗佔至少一半時，下一次同類輪試將其他候選的啟動時間
提早到 1000 ms。同一筆落敗在並行排程中只能使用一次。接著恢復原定等待時間
取得完整樣本。這個 30 分鐘的觀察窗口獨立於評分有效期。

其他輪試沿用 2000 ms 基準。出口模式依來源、用途、協定、地址家族與出口 ID 區隔，
舊模式依同一配置、Smart 群組及節點區隔。只有完整兩秒先行預算的結果才可加入。
至少 8 筆後，首選競速落敗率達 40% 時降至 1750 ms，達 60% 時降至 1500 ms。
連續三次符合條件的縮短排程有結果後，下一次恢復原上限重測。

`selection_comparison.tcp_trial_wait` 記錄基準筆數、落敗數、是否重測、上限和排程等待時間。
主池新增 `baseline_ms` 表示原定先行時間。缺少這個欄位的舊紀錄即使等待時間相近，
也不追認為主池基準。`exploration.tcp.tcp_trial_wait_by_cap_ms` 按上限匯總選路耗時、
受預算限制的筆數、符合學習條件的筆數（`baseline_eligible`）、原定先行時間
（`primary_baseline_ms`）與排程提早量（`scheduled_advance_ms`）。
回執無法證明資料已寫入歷史，排程提早量也無法推算實際節省的連線時間。

預設自動選擇的地區倍率自香港起依序為 1.05、1.04、1.03、1.02、1.01、1.00。模板以 policy-priority-sort-only 告知 Smart 僅用地區做排序，其他含顯式分層偏好的群組使用自己的設定。

新版 `external_reward_selected` 的 `selection_comparison` 可逐筆核對加分影響。`unweighted_first` 與 `weighted_first` 使用同一批合資格候選與相同的同分順序，`rank_changed` 表示加分改變了分數排名第一名。`preferred_node` 為這次優先撥號的出口，`chains[0]` 為成功建立通道的出口，`trial` 標出輪試。

對一般加分成功的回執，若同次原生快取可直接沿用且快取範圍一致，`native_preference_change` 以 `changed` 或 `unchanged` 表示相對於 `cached_node` 的首選變化。`unknown` 表示缺少可沿用的原生首選，例如快取過期或這次加分推進了快取世代。當時原生競速的實際勝者無法由排名推定。輪試及首選撥號後改走其他出口記為 `not_applicable`。統計普通加分的影響時，應同時列出已知變更、相同及未知筆數。舊回執缺少整個比較欄位，歸入未知。

## 決策證據與離線公式比較

Core 在 apply 快照取得 controller 正確身份與 revision 確認後，產生獨立的
`[LocalClashRewardDecision]` JSON。每個 entry／對手各為一個 part，記錄來源、服務、
協定、地址家族、完整鏈、對手鏈、雙方各兩段實測 MB/s、四個樣本時間、
下載連線序號與樣本雜湊，以及可比性與不比較原因。`decision_id`、`part_index`、
`part_count` 可檢查缺片；同一條鏈的多個 host 不重複算作多個對手。
`in_snapshot` 區分實際發佈條目與未合資格的診斷列。未確認或拒收的快照不記為已發布。
新版以 `scoring_model` 區別正式分數和舊比較資料。有合格帶寬證據時，
`bandwidth` 單獨保存窗口數、實收量、時間、速率、可信度、相對增幅、事件 ID 和發布門檻。
完整稽核保存在本機。支援證據 ID 的 Mihomo 另收取同一份證據的識別碼。
無對手的正分和跌破門檻的證據也會保存。
缺乏合格證據時，保留舊比較可供解釋零分，以及退出有證據狀態的轉移；持續沒有證據的中性列不逐輪複製。
發布狀態的 `decision_entries_without_comparisons` 記錄該輪未輸出的列數。

`change.reasons` 記錄時間衰減、交付證據更新、新獨立交付、比較集合改變、
比較證據到期、資格改變及同範圍撤銷等輸入變化。四段最舊時間可能屬於本出口，
不直接把到期歸因到對手。新獨立交付須新段的起始 producer 序號晚於先前最新段的
完整 producer 範圍，並有較後的段起點；同段加入連線不算另一段，另分本出口與對手。
重啟或其他發布者推進 revision 後，
前一比較歷史明示未知。`increase_without_new_independent_delivery` 只在有足夠前後資料時標記；
同一連線也可能交付新資料，這項標記不單獨證明錯誤或應用變慢。對手到期造成的分數回升，
不能當成新增高帶寬實績。

決策紀錄與 controller 日誌共用有界佇列、結構化遮蔽、正常停止排空與既有保留配額。
一般模式的明細仍只保留約 10 分鐘；一天分鐘摘要保存首末代表，不能還原每組完整比較。
需要較長時間完整回放時，使用原有開發者日誌模式的 archive，或及時保存離線副本，
不由此功能自動開啟開發者模式或提高容量上限。
`logs observations --events` 對實際 selected 回執以 runtime／配置／版本、
revision／entry_id 精確關聯 `external_reward.decision_evidence`；缺片、舊版無紀錄或身份不合時保留未知。
只有實際在該快照內、時間不晚於回執的 entry 才能關聯；fallback 回執關聯的是成功建立通道的
出口，不是失敗首選的證據。

每次採集器 publisher 確認 ACK 後另有一則 `[LocalClashRewardSnapshot]`，
包含 identity／base revision／revision／AsOf、accepted entry 數、預期完整決策與 part 數、
決策 ID 集合雜湊、實際快照內有稽核的 entry 數及刻意略過的當期中性 entry 數。
零比較也記摘要，能發現整個 entry 的全部 parts 遺失；不把退出狀態或未發佈診斷列混入 accepted entries 分解。
`snapshot_applied_at_ack` 僅表示 ACK 回應的快照狀態，與持久開關及單筆請求 `applied` 各自獨立；
舊資料或假設重建沒有 ACK 時為 null。`publication_basis` 明列確認發佈或重建。
摘要本身遺失、UI／其他 publisher 推進 revision 等情況仍是未知覆蓋，不能由未見摘要推斷零決策。

```sh
localclash logs observations --events --service figma.com --json
localclash logs replay-rewards --archive-dir /path/to/offline-archive-copy --events --json
```

含 `bandwidth_delivery_v1` 的決策依速率、可信度、相對增幅、原始時鐘和門檻重算。
該算法沒有四段衰減順序之分，兩種順序欄位呈現相同值。
舊紀錄在每份紀錄的原始快照時間，比較「先取最小原始優勢再衰減」與候選
「每個對手先衰減再取最小有效優勢」，從四段速率重算；候選結果只在輸出中顯示。
`current_matches_logged`、`reconstruction_mismatches` 可檢查是否重現原分，
並列出完整／缺片紀錄數、多對手決策數、變分筆數及最大差值。
顯式重建的 `skipped_uncompared_entries` 另計沒有比較而省略的診斷列；它不是漏收的請求數，
原始 recorded 日誌無法推知此數時為 null。
`observed_current_rank_changed` 只描述原回執；缺完整原生候選權重及資格，
其中只計普通 `relative_advantage`；`observed_rank_changed_all` 另外包含輪試／fallback。
`candidate_winner_changes` 為 null，不能把變分、排名翻轉或離線試算當作應用效益。

`logs replay-rewards` 的 `request_impact.by_purpose` 固定歷史成功出口，依當前內建規則試算。
只統計去重後的普通加分回執，排除輪試和撥號後改走其他出口的情況。
舊回執按全額計算，新回執先還原原有倍率，避免重複縮放。倍率資料無法還原時列為
`unusable_receipts`。`recorded_full_rank_changes` 僅涵蓋有全額首名可比較的回執，
沒有比較紀錄時無法推算新排名。

`selection_outcomes` 分別統計選線後 30、60 秒內，身份、來源、目的地、協定與有序鏈
相同的完整流量窗口。先驗證整批分片，再依配置分組。僅納入完整落在區間內且時長
0.9 至 1.1 秒的樣本，同範圍下一次實套即截斷，避免重複累計。同一時刻無法分辨
歸屬的區間不計入。兩個時距各自統計，不能相加。以 `--events` 檢視逐筆覆蓋、
截斷及已知日誌缺口。沒有可用窗口時總量為 null，只有觀測到零傳輸才標記零。
同範圍可能同時有其他連線，下載量無法單獨歸因到該次選線。
回放回讀起點之前一個 lifetime，供區間內請求關聯仍有效的舊快照；
`lookback_only` 列不混入區間內快照的變分計數。`complete_audit_snapshots`／
`incomplete_audit_snapshots` 以實際見到的摘要對帳，沒有摘要的完整 entry 另列，
不能宣稱整個觀測期間的所有發布都已覆蓋。

`selection_groups` 重用已分配的流量窗口，分別列出全部普通加分成功回執和改選子集。
`by_proof` 以已確認套用、稽核完整的快照關聯獨立證據，缺資料的回執計入
`ungrouped_receipts`。`by_request` 按同一流量範圍合併相鄰不足 30 秒的回執，
遇日誌缺口另起一組。每組在每個時距只計一次，部分回執未知的組別另計
`mixed_known_and_unknown`。兩個角度的流量不可相加。使用 `--events` 可查看每份
證據的請求分組與回退數。回退時僅記錄原首選的使用，替補流量不歸入該證據。
`ordinary_dials` 的 `rank_influence` 匯總可比較的候選權重、折扣及首位變化。
舊回執缺少這些觀測時不推斷替代排名或實際收益。

舊封存沒有決策證據時，預設只回報缺口，不自動換算。明確要求重建舊相對公式時才使用下列命令。

```sh
localclash logs replay-rewards --archive-dir /path/to/offline-archive-copy \
  --output-dir /path/to/service-mapping-dir \
  --reconstruct --since 2026-12-09T13:05:00+08:00 --until 2026-12-09T14:00:00+08:00 \
  --events --json
```

`--reconstruct` 必須指定採集時段，以 since 起每 30 秒建立假設快照，只使用該時點已收到、
完整且來源窗口未來時間合法的 TrafficSample 批次與已收到的撤銷。輸出
`input_mode: reconstructed_30s_receipt_clock`；原發布時鐘、入庫 cut、當時 controller 身份及
服務映射若無紀錄，不能聲稱已重建真實歷史決策。服務分類使用所指定目錄的 services.json，
沒有檔案時沿用可註冊網域分類。命令只讀離線副本，不啟動 bootstrap、
不寫資料庫／游標／政策、不連 controller，不改 applied 或選路。

評估改公式時，先對同 scope／同樣本識別碼去重（不含 host／revision／快照時鐘），
再分出「至少兩個可比對手」「所有原始優勢為正」「各組證據年齡不同」以及
「決定最小值的對手與分數確實改變」的證據組。去重不等於統計獨立。
零優勢對手或同齡證據使兩式必然同分，不能把這類重複快照當成比較公式優劣的樣本。
只有正式稽核能關聯普通新請求，並取得後續獨立交付或同工作量任務結果後，
才評估選路效益；不足時保持現行評分，累積下一輪觀測。

## Host 角色、交付實績與影子負分

`logs observations` 的 `shadow_quality` 是既有保留日誌的查詢視圖，不寫入 Smart。
它固定標示 `mode: shadow_only`、`publishes_to_smart: false`，沒有另外的 applied 開關。
現行 `relative_bandwidth_v1`、publisher 的 PUT、持久 applied 設定及選路不變。
查詢只讀角色／需求旁表，不替收集器新增背景程序或提高保留配額。

角色表分開保留用途提示與三種評分能力。預設 `capability-host-hints-v2` 有 22 個候選：
帶寬 11 個（發布／下載資產、Figma／Apple 資產及媒體 Host）、通信穩定性 8 個
（ChatGPT／Discord／Slack gateway、Tailscale control、Apple push、Gmail IMAP）、
回應效率 3 個（GitHub API、Apple 登入 Host）。確切清單以 `defaultHostRoles` 為準。
命中不證明每個請求需要大量資料或應當回應；未知 Host 的實際交付仍保留，沒有評分資格。
可在觀測目錄放入 `host-roles.json`；此檔**完整取代**內建提示，不與內建規則隱式合併。
`rules: []` 明確表示全部未知，無效設定會報錯。角色與服務映射各自保留版本／SHA：

```json
{
  "schema_version": 1,
  "version": "my-observation-roles-v1",
  "rules": [
    {"id":"release-assets","host":"release-assets.githubusercontent.com","match":"exact","role":"artifact_download","scoring_roles":["bandwidth_capability"],"reason":"候選發布資產；實際物件大小另行核對"},
    {"id":"gateway","host":"gateway.discord.gg","match":"exact","role":"control","scoring_roles":["communication_stability"],"reason":"只採信可配對的預期回應"},
    {"id":"github-api","host":"api.github.com","match":"exact","role":"control","scoring_roles":["response_efficiency"],"reason":"需要可比健康參照與網路時序"}
  ]
}
```

支援 `artifact_download`、`media_segment`、`startup_asset`、`control`、`mixed`、`unknown`。
這些是舊欄位 `role` 的用途提示，**不是評分角色**。`scoring_roles` 僅接受
`bandwidth_capability`、`communication_stability`、`response_efficiency`，可複選。
舊表未填 `scoring_roles` 時，前三種資產／媒體提示對應帶寬能力，其餘保持無評分資格；
明確填 `[]` 表示只觀測，序列化再讀取也不會恢復預設角色。
比對優先採較長的 Host，相同 Host 的 exact 優先於 suffix。完整網域邊界匹配，
不支援任意正規表示式或 URL/path，不由這份表修改分流。

交付視圖依來源 IP、服務、角色、TCP/UDP、地址家族、完整有序鏈、runtime／配置／版本分開。
同一 tick 的相同範圍多 Host／連線先加 bytes，實測 duration 只計一次；不同角色不混成同一任務。
並列 1、5、10 個連續 producer ticks 的實際 bytes／duration／bytes-per-second，這些是
觀測尺度，不是經過校準的速度門檻。保留零下載窗，不補未知窗口，也不跨已知 gap。
短資產只有一兩個窗口時，較長尺度為未知，不能因很快結束便視為低品質。

每個尺度保留 `historical_best`、按原始交付時間衰減的 `fresh_best`、原始 event IDs、
Host、批次完整後的可用時間與新鮮度。沿用現行 20 分鐘半衰、33 分鐘到期作為影子基準；
年齡保守地從該示範最早的正下載 tick 起算，與固定觀測窗尾分開；
尾端零流量或少量心跳不能延長原高吞吐的證據期限。已收到的同範圍撤銷可令舊實績失去 fresh 資格，
歷史原文仍保留；重新驗證不使撤銷前的舊實績復活，必須有新的交付。
`second_disjoint_producer_demo` 只表示非重疊窗口及不相交的 producer 範圍，
不能當作第二個獨立應用任務；任一正下載 cell 缺 producer 身分時保持未知。
不同採樣相位可能讓同一個 7,225-byte 傳輸呈現一窗 7,225 或兩窗 4,215＋3,010，
因此不能把這種每秒峰值差異直接解釋成出口容量差距。

需求旁表 `delivery-demands.json` 由應用、端點或可核對的操作者觀測提供，
本功能不從加密流量猜測 task、Content-Length、Range、快取或剩餘需求，也不主動發起測速。
`expected_basis` 可以是 `application`、`endpoint`、`operator_goal`；
`demand_basis`、`deadline_demand_basis` 與 `path_basis` 需要 `application`、`endpoint` 或 `operator_observation`，
均須附 `reference`。設定一個交付目標本身不等於證明當時存在需求。
以下是**外部證據輸入格式示例**，不是已採集的真實任務：

```json
{
  "schema_version": 1,
  "records": [{
    "schema_version": 1,
    "reporter": "application-monitor",
    "task_id": "download-42",
    "scope": {
      "runtime_id": "observed-runtime-id",
      "configuration_id": "observed-configuration-id",
      "core_version": "observed-smart-version",
      "source_ip": "192.0.2.10",
      "service": "githubusercontent.com",
      "network": "tcp",
      "address_family": "ipv4",
      "chains": ["observed-exit", "observed-exit-group", "observed-service-group"]
    },
    "host": "release-assets.githubusercontent.com",
    "started_at": "2026-12-10T17:00:00+08:00",
    "deadline": "2026-12-10T17:02:00+08:00",
    "observed_at": "2026-12-10T17:02:01+08:00",
    "received_at": "2026-12-10T17:02:02+08:00",
    "expected_content_bytes": 100000000,
    "expected_basis": {"kind":"endpoint","reference":"object-42-size"},
    "demand_basis": {"kind":"application","reference":"download-42-not-paused-or-cancelled"},
    "deadline_demand_basis": {"kind":"application","reference":"download-42-still-needs-content-at-deadline"},
    "demand_at_deadline": "confirmed_active",
    "content_bytes_by_deadline": 20000000,
    "progress_basis": {"kind":"application_content","reference":"download-42-deduplicated-progress"},
    "path_attribution": "single_path_confirmed",
    "path_basis": {"kind":"application","reference":"download-42-path"}
  }]
}
```

`progress_basis` 可為 `application_content`、`endpoint_content`、`verified_content`；
router tracker bytes、重試或重複 Range 的累計量不能替代去重內容進度。
只有有依據的原始需求／內容目標、同單位的期限前進度與附帶該次依據的期限需求，才計算
`outcome_deficit_fraction = max(0, expected - delivered) / expected`。
已核對提前完成的任務，即使期限時已不需資料，也是真實的零缺口觀測；
取消、暫停或只知道 `not_required` 不等於成功。
影子負分為缺口比例的負值，再依**原期限**衰減；這是交付缺口單位，不是 Smart 權重。
目前 Smart 非負獎勵接口沒有承接這些負值。

保留 reporter＋source IP＋task ID 的所有可見原始回報；同任務更新不重複扣分，
不能改動既知目標、deadline、已確認的期限進度及已證歸屬。後續回報可只補
`completed_at`、`final_content_bytes`、`retry_count`，原期限欠交付仍保留，
晚收或晚完成也不延長負面證據期限。跨鏈重試而不能歸屬時用
`path_attribution: unknown`，任務結果仍可知，但不替最後一條鏈記負分。
回報 references 使用不含憑據的證據 ID，資料檔透過完整 JSON 原子替換更新。

`penalties` 分別列出可判定、目標達成、欠交付、未知、過期的任務數。
`fresh_mean_shadow_penalty_fraction` 是仍有效且可判定的**實際觀測任務數**作分母，
不除以新鮮度總和，避免單一失敗的衰減被約掉；新任務成功可以改善近期均值。
沒有有效任務時為 null，未知或過期任務不填健康的零，也不虛構完整失敗率。
成功證據較早到期可能使均值變負，變分原因會標出分母因到期改變，不能稱為新劣化。

```sh
localclash logs observations --output-dir /path/to/observations --events --json
localclash logs replay-quality --archive-dir /path/to/immutable-archive-copy \
  --inputs-dir /path/to/copied-inputs \
  --since 2026-12-10T16:35:00+08:00 --until 2026-12-10T16:54:00+08:00 --events --json
```

回放以 30 秒 receipt clock 加上最終 until 評估點產生影子 frames；輸入嚴格
`received_at < until`，每個 frame 只能看到當時已收到且 source time 未來合法的完整批次。
流量批次以來源窗口或事件時間落入 `[since−5分30秒, until)` 選取，再納入該批次所有已收到的 parts，
不按 receipt 下界切斷批次；超出此來源回看範圍才晚到的舊批次不冒充區間實績。
採集 gap 依 receipt 使用相同回看下界與排他的 until，保留原始 count 與事件 ID。
開始前仍有效的實績與任務有 lookback 標示，從不同時間起算不會憑空清空舊證據。
查詢期間的交付實績不因新鮮度到期而移除；相同範圍的最後一幀與觀測查詢保留相同歷史最佳值。
`changes` 保存新證據、晚到／改選實績、衰減、撤銷、到期、任務完成及分母變動原因。
`recorded_relative_reference` 僅是原有記錄式回放，與新影子量綱不同，不相加；
來源、服務與協定過濾只影響新影子輸出，該參照仍涵蓋完整指定時段。
`candidate_winner_changes` 保持 null。沒有新日誌仍不能證明恢復。
命令不寫入資料庫／游標／政策、不 bootstrap、不連 controller、不改 applied。
回放使用指定目錄的角色、服務與需求證據版本，不能宣稱是歷史上實際使用的角色設定。

### 三種能力的影子加減分

`shadow_quality.capability_scoring` 將證據換算成可比較的候選分數，模型
`capability_roles_v1` 固定 `offline_shadow_only`、`publishes_to_smart: false`。
它不是 Smart API payload，沒有新 publisher 或 applied 開關。三種能力的證據分別計時，
最終以 runtime／configuration／Mihomo 版本、TCP/UDP 及完整有序鏈為 key；Host、來源 IP、
服務與地址家族留在 `evidence_scope`，不成為權重消費者的 Host 條件。

首輪參數全部標記 `provisional_uncalibrated`，只供回放比較：

| 評分角色 | 正向實績 | 負向證據與限制 |
| --- | --- | --- |
| 帶寬能力 | 至少實收 1,000,000 bytes；`60 × clamp(ln(v/1 MB/s)/ln(20), 0, 1) × q`，低於 1 MB/s 為零 | 已核對需求、內容目標、期限及同單位去重進度，才以 `−60 × 欠交比例` 保存 Host／路徑限定的負分 |
| 通信穩定性 | 同 Host、請求種類及取證範圍，至少三份可配對預期回應，發送時間相隔至少 30 秒，上限 10 分 | 有預期回應、該請求期限及故障歸因，才保存至多 −10 分；空閒及連線年齡不算成功或失敗 |
| 回應效率 | 至少兩個不同 request ID；相同 Host、協定、請求種類與可比大小，對健康網路參照的改善比例乘 5，取較保守的改善值 | 同樣的可比與歸因條件下，惡化比例乘 −5，最低 −5；缺配對或未排除伺服器處理時間則未知 |

速度使用十進位 MB/s。帶寬各保留 1／5／10 tick 實績，以實際 duration 與「tick 數 × 1 秒」
的較大值正規化，避免極短尾窗放大。單次交付 `q=0.5`；不相交 producer、重疊視窗、
日誌條數、來源增多都不能提高 q。只有兩份已驗證、不同 task ID 的實際內容交付，
才另試算 `q=1`，使用兩者較低速率及較早證據時間，並與單次候選取最大而非相加。
單一大型持續傳輸仍可得到帶寬分，不要求十窗齊備，也不把持續傳輸切成十次任務。
來源 duration 可含單調時鐘，序列化 start／at 只有牆鐘；候選容許兩者相差
`max(1ms, duration 的 0.1%)`，取 duration、牆鐘跨度與 tick 秒數的較大者作分母。
超出容差的時鐘跳動保持未知，不因正常奈秒差異淘汰真實實績。

每份證據 20 分鐘半衰、33 分鐘到期；log 流量用示範最早的正下載 tick，僅有完整任務回報時
保守使用任務開始，回應系列使用最早請求發送時間。新快照、晚收回報、小流量及其他角色
不能替舊帶寬實績續命。DIRECT／REJECT／router loopback 不得替代理出口提供獎懲。
`positive_points` 取三角色最強仍有效的正分，不累加；已確認出口層級的 `negative_points`
也取最大，不按重試或不同日誌重複扣。`net_points=max(0, positive_points-negative_points)`，
`hypothetical_multiplier=1+net_points/100`。目前 Smart 只接受非負獎勵，沒有寫入這些值。

僅能確認某 Host 在該路徑上的故障時，負分保留在角色／證據中，撤銷該 Host 對應的舊實績，
**不從其他健康 Host 的實績扣分**。`exit_confirmed` 需有獨立故障依據，才凍結該出口所有舊實績
並做出口層級扣分。失效以證據開始時間判斷，逾時後才到達的舊回包、負分到期均不能令
舊實績復活；恢復須有故障之後的新交付／完整回應系列。此規則只做影子計算。

輸出保留每份採信／未採信證據的來源、實收、速率、信心、正負原分與衰減後分、
事件／任務 ID、失效依據及原因。`evidence_candidates_considered` 是實際評估數。
`observed_judges` 保留未分配評分角色的 Host 提示、取證範圍及
各角色的無資格／缺配對原因；未知 Host 不會被誤報為速度門檻淘汰。
為避免每幀重複保存所有滾動窗，`evidence` 展示各狀態／種類／範圍代表與被選證據，原始視窗仍在
交付實績及來源 events。`changes` 的 `capability_score` 保留變分前後與新證據、衰減、到期、
故障撤銷等原因。無新證據保持未知，不把零獎勵說成已驗證的低品質。

### 回應證據旁表與離線比較

既有 UDP lifecycle 日誌缺可證明應用回應正確性的配對與完整鏈，TCP counters 也看不到 TLS
中的 Ping/Pong 或任務需求。因此不從 counters 自動填造回應分。可選本機旁表
`response-evidence.json` 與 `delivery-demands.json` 同樣只作離線／查詢輸入，
**不是新 Mihomo 日誌協定，也不啟動新採集程序**。缺檔時通信／回應分保持未知。
檔案格式為 `{"schema_version":1,"records":[...]}`，每份 record 包含：

- `schema_version:1`、`reporter`、`request_id`、既有 `scope`、`host`、`request_class`、`payload_bytes`。
- `sent_at`、`deadline`、可選 `reply_at`、`observed_at`、`received_at`，保留來源與接收時鐘。
- `expected_basis`、`pair_basis`、`path_basis` 為 `{kind,reference}`；kind 接受
  `application`、`endpoint`、`verified_protocol`，缺依據就不採信。
- `failure_scope` 為 `unknown`、`host_on_path` 或 `exit_confirmed`；後兩者另需
  `failure_basis`，同一故障可用 `fault_id` 去重，不能僅憑使用某出口便宣告出口故障。
- 回應效率另需 `timing_basis`，以及 `healthy_reference` 的 `host`、`network`、
  `request_class`、`payload_bytes`、`latency`、`at`、`basis`；兩個 timing basis 只接受附 reference 的
  `application_network`／`endpoint_network`／`verified_network`，表示已排除伺服器處理等待。
  參照不得晚於發送或超過五分鐘；大小比候選限制為兩倍，零大小只能互比。

同 reporter＋來源＋request ID 只算一次，可補逾時後的回包，不能重寫原請求種類、路徑、
已知 reply 或 deadline；未知欄位、衝突及錯誤時鐘明確報錯。所有 basis reference
使用不含憑據的可查證 ID。此旁表不證明全體請求分母，沒有全域成功率。

`logs replay-quality` 現在另輸出 `capability_score_comparison`：逐筆原完整決策時間，
只使用該時已收到的證據，把原記錄獎勵與候選淨分換成同一個 0–100 分尺度比較。
這是不同公式的數值差異，不是已知的出口容量或應用改善。無對應輸入則候選為 null，
不補零；`--events` 顯示逐筆原因、決策及評分 frames。
`candidate_winner_changes` 仍為 null，沒有原候選全集、原生權重和競速結果就不猜 winner。

### 比較帶寬評分與歷史能力

`logs replay-quality` 的 `bandwidth_score_comparison` 每 30 秒及區間終點，對相同
runtime、配置、核心版本、協定和有序代理鏈取各模型最高分。舊相對公式重新由流量計算，
另對照三角色影子分、新版帶寬分與三種歷史半衰期。各項使用 0 到 1 的加分比例。
`last` 提供最後一幀，加上 `--events` 可查看逐幀輸出。該命令使用指定的離線角色表，
要對照正式發布的取證資格，請使用內建預設。無有效輸入時為 null，合格觀測未達標為 0。

離線模型 `bandwidth_tiered_decay_v1` 將 1、5、10 個正向窗口分別套用 120、150、
180 秒半衰期，維持 33 分鐘硬到期及原始證據時鐘。正式模型固定 20 分鐘。
兩者的 `relative_bonus_coverage` 分開計算新鮮證據、同範圍同級別的其他出口、
可比較對手和帶來淨加分的對手。一份證據跨多個時鐘會重複計入，獲加成時
`evidence.peer` 可核對對手的範圍、速率及時鐘。

歷史試算最多回讀兩小時的絕對交付實績，取原始絕對分的 25%，分別用 15、30、60 分鐘
半衰期從原始證據時計算，與有效的短期分擇高。不延長對手加成，已確認的同範圍劣化
會撤回舊證據。歷史分、需求與回應旁表的故障判斷只供回放，不會進入 PUT。

`publication_thresholds` 列出各模型在 0%、0.5%、1%、2% 門檻下的正分保留數。
計數單位是「同一出口鏈在一個回放時間點」，同一份證據可跨幀出現。
未錄到舊決策的正分另列，避免只看舊算法曾比較的出口。這些統計無法證明實際
winner 改變或下載完成時間改善。
