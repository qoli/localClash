# 通信資格測試 protocol

實作契約位於 `internal/poolprepare/protocol.go`，共用執行流程位於 `runner.go`。
新增通信測試必須實作同一個 `CommunicationTest`，透過 registry 註冊；候選來源、
排程、額度及交付不能再由每個測試各自實作。

## 責任

- localClash 的通信測試判定出口是否符合指定服務要求。目前保留 ChatGPT 地區優先
  與 SMTP STARTTLS；一般 HTTPS／DoH 自動優選池已退役。
- Mihomo 負責候選出口之間的實際選路、網絡品質、失敗回饋與恢復。
- 原始訂閱仍由 localClash 管理。測試輸出是指定分組的候選，不能改寫訂閱或一般分流意圖。

## Smart 與 Meta 投射

線路池只在 Smart 生效。LuCI 啟用線路池時同步啟動更新排程，預設每 15 分鐘
複檢服務資格。切到 Meta 時暫停排程，將模板中的自動選擇、Smart 組與服務資格組
投射為 URL Test。手動選擇、分流目標與明確的 DIRECT 保留，切回 Smart 時沿用原偏好。

支援 `fallback-group` 的 Smart 核心另有一項每分鐘執行的自動選擇工作，與服務通信測試
各自運行。它從 `🌐 全量选择` 的既有健康檢查讀取最近三分鐘內的結果，要求指定 URL 的
最新測量成功。依五分鐘內的成功率、延遲中位數、Smart 權重與名稱排序，同一連線的
別名只佔一個位置。已入選出口比較延遲時享有 10% 緩衝，減少小幅波動引起的更換。

`⚡ 自动选择` 的主要候選最多 200 條。全量組持續檢查所有可選出口，只有主組沒有可用
候選或撥號失敗時才接手。Smart 自行決定每次連線要嘗試的出口數量。未確認核心支援、
停用線路池或使用者已縮小自動組範圍時，維持原候選。自動選擇的健康資料不授予
ChatGPT 或 SMTP 資格。每分鐘發布時只讀取最近完成的 CF 黑名單，先排除命中的出口，
再按原排序補位。黑名單只適用於自動池，保留全量組原有的備援行為。

### 自動池 CF 黑名單

線路池定時更新時（預設每 15 分鐘），透過隔離 Mihomo 測試本輪自動池候選及
健康檢查已恢復的黑名單出口。先測上次 CF 通過的出口，再依 Smart 實際交付紀錄
安排其他候選。最多同時測 4 個出口。每次 GET
`https://204443.xyz/v1/probe` 帶新的 128 位隨機 nonce，限時 5 秒，不跟隨重新導向。
只有 HTTP 200、完整的 JSON 回應（最多 4096 bytes）、`probe` 為 `localclash-cf-v1`
且 nonce 相符才通過。收到 `CF-Mitigated: challenge` 直接列入黑名單，其他失敗
用同一出口重試一次，仍失敗才列入。複測通過後，下一次分鐘發布時解除。
這只驗證測試站當下的 API 通信，其他網站的防護規則與請求特徵可能不同。

只採用 `test_id` 為 `network.smart.bfm.v1` 的結果。舊腳本測試的紀錄不參與排序或排除。
`qualified-pools/automatic-cf.json` 以 Smart 出口 ID 記錄結果，缺少有效 ID 時採用
包含撥號鏈的連線指紋。未測過的出口按原有健康規則參選。預算到期而未完成的出口
保留上次結果。測試執行錯誤或執行中的核心世代改變時保留舊檔。每輪完成後原子更新，
`automatic.json` 的 `cf_excluded` 為本次發布時因黑名單而排除的健康出口數。

## 固定 interface

`CommunicationTest` 提供 `Definition`、`Order`、`Probe`。

- `Definition`：測試身分與版本、候選來源、交付最低數量與不足策略、整輪額度、
  單出口總逾時、通信步驟及其既有重試／fallback 定義。
- `Order`：接收包含歷史和 Mihomo 提示的候選，只能排列完整候選集合。
- `Probe`：透過共用、固定出口的 transport 執行一次出口資格測試，輸出判定及證據。
  出口通信失敗是測試結果；無法提供隔離測試環境等問題是執行錯誤。

`CandidateSource` 提供 `Resolve` 與 `Expand`：先解析上一輪通過的出口，再從指定來源
補充尚未處理的出口。出口身分包含連線設定及 dialer chain 指紋；名稱和 Mihomo runtime
UUID 不作為跨輪永久身分。別名保留，但相同連線只測一次；dialer helper 不算獨立出口。

`ProbeTransport` 提供指定出口的 HTTP client 與 TCP tunnel。共用執行器建立及關閉
隔離 Mihomo session；測試不切換正式環境的共享 selector。

## 歷史只作為重新測試的輸入

歷史記錄保存實際測試時間、結果、耗時與服務屬性。每輪先重新測試歷史成功候選，
再補充其他候選；以既有通信測試成功、測試成本、Mihomo 可用提示及地區提示安排順序。
舊失敗出口仍留在候選中，後續按既有記錄時間輪替。資料未知不等於失敗或通過。

**每個新交付的出口都必須在本輪重新通過通信測試。** 歷史成功、provider 已存在、
通用健康檢查或 Smart 權重都不能直接產生資格。版本不相符的測試歷史不作成功候選。

目標是在相同測試額度下，少花時間測試已知容易失敗的樣本，取得更多本輪合格出口。
是否改善由本輪新鮮通過數、歷史候選重測命中數、擴充命中數與實際耗時驗證。

## Mihomo 候選與提示

- `input` 來源使用本輪訂閱，支援未啟動 runtime 的準備及尚未載入的新訂閱。
- `mihomo` 來源使用 `/proxies`、`/proxies/{name}`，或明確指定的 provider／group 範圍，
  並與 localClash 持有的連線定義對照。它只代表已載入的 runtime。
- 正式 refresh 的歷史候選透過一次 provider 快照批次查核，避免每個歷史出口各做一次
  controller RPC；仍有額度需要擴充時，才讀原始全量候選。API 清單讀取不構成通信測試。
- 提示包括 `alive`、附時間的 `history`、按測試 URL 分開的 `extra`，以及指定 Smart
  分組 `/group/{name}/weights` 的 `Name`、`Rank`、`Weight`。
- 缺少歷史／權重是未知。API 取得時間不等於原測量時間；API 不提供的實測國家不能
  由節點名稱補成實測結果。
- 控制器驗證由共用 client 處理。候選 JSON 必須完整解碼；截斷或讀取失敗不能當空集合。

## 額度與交付

每項通信測試統一使用時間上限，預設為 **10 分鐘**，包含來源讀取、預排序、
等待排程、所有通信步驟及 fallback。單出口總逾時仍受剩餘整輪時間約束。

初次準備與定時複檢都會同時啟動各服務的測試，共用預設 16 個探測名額。
每項測試獨立計時，全部結束後依序套用各自的合格結果。若使用者設定的週期
短於整輪耗時，排程會跳過已錯過的時間點，避免重疊執行。

候選全部測完就提前結束，記錄為 `candidates_exhausted`；同一出口本輪只測一次，
不會為了消耗剩餘時間重跑。時間上限到期則記錄為 `budget_exhausted`，取消未完成測試，
保留已完成的新鮮結果。已開始、完成及取消的出口數量只作為執行統計。

最低交付數量按不同出口計算，是 readiness 門檻，不是容量或停止條件。沒有 50 條截斷。
不足時必須明確定義：`publish_current` 交付本輪通過集合並標記不足、`publish_empty`
清空新交付，或 `fail` 不發布並回報不足。未測、失敗和未完成者不能用來補足數量。

目前 ChatGPT 最低為 1；SMTP 保留原有最低 8 的 readiness 門檻，兩者均使用
`publish_current`。SMTP 與未指定地區的 ChatGPT 空集合仍使用 REJECT。
ChatGPT 保留原有 OAuth、Statsig、IP family 及選用串流要求，單出口總額度為 2 分鐘；
SMTP 維持 10 秒並驗證 STARTTLS 憑證與 TLS 後 EHLO。

增強篩選先連線 `wss://ws.vi-server.org/mirror`，失敗才試 `wss://echo.websocket.org`。
兩者共用每次 16 秒額度，主端點最多 8 秒。單一連線必須完成兩次文字回聲，
備援不能沿用前一次的成功訊息。逐次紀錄包含端點及主端點失敗原因。

美國優先與台灣優先在本輪實測通過數為零時，發布階段分別選取完整可選訂閱中
伺服器 IP 由 `geoip.dat` 判定為 US 或 TW 的所有節點，包含未測及未通過者。
名稱、域名及中繼節點不提供地區證據。此預測不保證實際出口位置或 ChatGPT 可用性。
`selection.stage=geoip_fallback` 和 `fallback_count` 記錄回退，實測通過數仍為零，
不寫入虛假的 Statsig 國別或通過歷史。有任何實測通過時只發布通過者。
無同區匹配時保留相同訂閱修訂與資格版本的既有 provider，首次建立則使用 REJECT。
取消或執行錯誤不發布。

呼叫者取消、測試額度耗盡、單出口逾時、通信不合格及執行環境錯誤分別記錄。
取消／執行錯誤不發布新的 provider，原執行原因保留。

## 入口與證據

`localclash-pools prepare|refresh|schedule` 共用相同執行器，以 `--test-time-budget 10m`
設定時間上限。排程間隔 `--period` 與測試時間上限是不同設定。`prepare` 即使已有同版本
provider，也會重新測試。

歷史和完整逐出口結果保存在 runtime 的
`qualified-pools/communication-tests/<capability>.history.json`／`.run.json`。
結果及排程狀態中的 `communication_test`／`communication_tests` 提供共用執行摘要。
這些都是本機產物，不能加入版本控制。

舊 `network.doh.qualified.v1` 意圖會解析為全部可選出口分組，保留名稱、服務引用及
Smart 地區規則。舊通用探測及 bulk 資格都維持退役。
ChatGPT／SMTP qualification version 已更新，舊檔案不構成本輪通過證據。
Provider 檔案路徑包含 qualification version（`<provider>.qN.yaml`），因為 Mihomo
不會判讀 localClash 的資格 metadata。新契約首次渲染在完成通信測試前只能使用明確
REJECT payload，不能從舊版本檔案恢復成員。
