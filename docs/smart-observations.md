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

本階段只保存與查詢資料。時間衰減、地區倍率合成、UDP／TCP 作用範圍與權重套用需另行
決定，不由這份表自動啟用。
