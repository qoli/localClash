# P2.1 持續影子探索

這是獨立的 LocalClash 實驗程序。預設關閉，沒有開機啟動、正式路由回寫、主池發佈或雙路競爭。使用者的連線不等待探測，也不會被轉到候選出口。探測仍會使用主機 CPU、記憶體、儲存空間及網絡資源。

## 手動運行

在已由 LocalClash 管理 Smart 核心的主機上，使用包含此原型的 `localclash-pools`。需要有效的自動選擇主池、僅限本機的控制器和帶 EndpointID 的即時 TrafficSample。先建立獨立的 `shadow.json`。以下範例只授權 GitHub 主站，數值為原型預設值。

```json
{
  "enabled": true,
  "validate_predictions": false,
  "hosts": ["github.com"],
  "daily_bytes": 26214400,
  "interval_seconds": 30,
  "concurrency": 1
}
```

從 LocalClash 工作目錄啟動，由獨立終端持續運行。用 Ctrl-C 或 SIGTERM 停止。

```sh
localclash-pools shadow-run --follow --runtime "$PWD/.runtime/mihomo" --policy "$PWD/shadow.json"
```

在另一個終端讀取本地 JSON。報告命令不會連線或觸發探測。

```sh
localclash-pools shadow-report --runtime "$PWD/.runtime/mihomo"
```

同一個 runtime 只運行一份政策。加上 `--follow` 時，Smart 核心或設定版本變動、控制器斷線或 90 秒未收到日誌幀會重新讀取執行狀態、驗證核心並重訂閱。重試間隔由 1 秒逐步延長至最多 60 秒。每次重連都需新需求，清除待測配對及舊推薦，保留品質與預算。未加此選項時遇到串流中斷會退出。政策檔變動或撤銷會停止本程序。請先停掉外部監管服務再更改政策。

## 需求與探測

只讀取自動選擇鏈上有實際傳輸的 TCP 窗口。每個 Host 的需求從最後活躍窗口起維持 10 分鐘，期間按預算抽樣。忽略歷史檔、手動選路、無 EndpointID、零傳輸、過期及未授權的事件。沒有需求時不讀取出口快照、不啟動探測核心。

Host 必須逐一列入政策，不接受萬用字元、任意 URL 或重新導向。每個 Host 只允許一個內建的 HTTPS 公開資源。

| Host | 資源 | 成功條件 |
| --- | --- | --- |
| github.com | octocat/Hello-World 的 Git upload-pack 服務公告 | HTTP 200、正確媒體類型、Git v2 開頭和結束標記 |
| raw.githubusercontent.com | git/git 固定提交的 COPYING | HTTP 200、SHA-256 符合固定內容 |

每批使用相同 Smart 執行檔另開隔離程序，經固定出口建立新 TLS 連線，驗證服務端憑證。只傳送內建 GET，不讀取私人 URL、Cookie 或授權標頭，不解密使用者流量。探測 Host 不代表原始請求的路徑、埠或業務。出口和目的站會看到這次獨立連線。

候選來自當前自動池及全量池快照。以 EndpointID 與別名去重，排除已封鎖出口、依賴前置代理的定義與不支援的協定。池外出口另需健康訊號。先確認到期的首測，再輪替池內外候選，優先探索沒有資料的出口，定期重試過期出口。每個 Host 每批最多一條，沒有遍歷整個出口與目的地組合的任務。

## 成本與時效

- 每批間隔可設 10 至 600 秒。調度每 5 秒檢查，並發上限可設 1 或 2，兩個 Host 各有需求時才可能同時探測。
- 每次連線與傳輸限時 5 秒，正文最多 32 KiB。每日 UTC 預算可設 64 KiB 至 1 GiB。先按每次 64 KiB 預扣，完成後退回未用額度。中途異常退出保留預扣。
- `charged_bytes` 計算 CONNECT 後讀寫的 TLS 位元組，包含交握和失敗時已傳輸的資料。代理封裝、重傳、在途資料、DNS 和核心啟動成本另計，不能視為 WAN 帳單上限。
- 同一出口與 Host 至少相隔 200 秒的兩次成功，且兩次都在最近 15 分鐘內，才可按平均完整耗時排序。單次失敗冷卻 15 分鐘，HTTP 429 暫停整個 Host 一小時。停止需求、預算不足或間隔太長時可能無法取得兩次樣本。

## 讀取結果

每個 Host 的 `quality_by_endpoint` 保留每個 EndpointID 最近兩次量測，包含當時池別、結果、CONNECT、TLS、首位元組、完整耗時和流量。CONNECT 時間是本機代理回應時間，可能早於遠端建立連線。每次更新及讀取報告時濾掉超過七天的品質與比較記錄。

`recommendations.main` 限於主池，`recommendations.across` 在池內外一同排名。兩者都依最近一次快照計算，附有效期限。`comparisons` 保留最近 128 筆有效流量樣本，使用第一個活躍窗口開始時已產生且未過期的推薦。延遲抵達的事件可回查之前的推薦，沒有證據時記為 `unknown`。

`comparison_summary` 分別統計兩種推薦與實際 EndpointID 的一致、分歧、未知及池外推薦次數。比較分母是流量樣本，同一長連線可能出現多次。這些資料可用來判斷推薦覆蓋率和分歧頻率。沒有觀察到換線後同一請求的結果，不能從分歧或下載量推斷換線收益。

狀態檔位於解析後的 runtime 路徑加上 `-shadow-traffic/state.json`，例如 `.runtime/mihomo-shadow-traffic/state.json`，權限為 0600。狀態不存來源 IP、節點名稱或訂閱憑證。私有臨時探測目錄內的代理設定含連線憑證，正常退出時清理。請勿分享該目錄。刪除狀態也會清除預算紀錄。原型使用本機 JSON 快照，持續部署前還需量測路由器的寫入量及資源開銷。

## 持續觀察和預測驗證

在政策中明確開啟 `"validate_predictions": true` 才會進行配對驗證。從最近兩分鐘內的真實樣本，取當時已產生的跨池推薦與 Smart 實際出口。兩者不同且仍能探測時，事先固定出口、預測值和隨機先後順序。兩次獨立請求各佔一個正常排程時段，同一 Host 每隔至少三分鐘且至少五個批次間隔才可開始下一組。遇到需求過期、預算不足、限流、候選消失或重連可能無法配對。驗證樣本不加入排名，失敗仍執行冷卻。這只測量同一公開資源後續的服務能力，無法還原私人請求或消除兩次量測間的網絡變化。

與狀態檔同層的 `history/YYYY-MM-DD.jsonl` 使用 UTC 日期，保留當日及前七日，每日切換或啟動時清理。完整歷史由啟用新版起累積，不回填舊快照。依次保存預扣、探測、比較、排名、連線、心跳與缺口。缺少結果的預扣可能是中斷或仍在執行。設備斷電可能留下不完整的最後一行。歷史包含出口識別碼和需求時間，請限制存取。

透過 SSH 依日期串流 JSONL，使用本機工具產生彙總。範例起點需改為實際觀察時間。

```sh
set -o pipefail
ssh "$router" 'cat /root/localclash/.runtime/mihomo-shadow-traffic/history/*.jsonl' |
  python3 scripts/shadow-observation.py --start 2026-12-19T16:00:00+08:00 --hours 48
```

心跳間隔超過 100 秒或明確斷線時分段，以最長時段檢查連續性。配對節省時間為 Smart 出口耗時減推薦出口耗時，僅計雙方都成功的樣本。另外列出單方成功、雙方失敗、未完成及證據不足的配對。報告中的 TLS 用量只包含有結果的探測，預算以狀態檔為準。
