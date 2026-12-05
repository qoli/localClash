# Smart 選路觀測資料

localClash 的獨立 `logs collect` 收集 Mihomo controller 原有 debug 日誌；同一程序每
30 秒讀取已封存的新增記錄，寫入 `.runtime/observations/smart/observations.db`。
這是觀測資料，不是權重規則；不選點、不改配置、不重啟 Mihomo。磁碟寫入失敗會明確
停止收集程序，既有 runtime 繼續運作。原始 archive 原有 48 小時／32 MiB 政策不變；
觀測表不跟隨原始 archive 到期刪除，保存跨日歷史，部署者需管理其磁碟空間。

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

controller stream 沒有序號且可能丟事件，斷線、queue overflow、容量淘汰等 gap 保留。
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

本階段只保存與查詢資料。時間衰減、地區倍率合成、UDP／TCP 作用範圍與權重套用需另行
決定，不由這份表自動啟用。
