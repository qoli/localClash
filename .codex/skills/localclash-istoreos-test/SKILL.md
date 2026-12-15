---
name: localclash-istoreos-test
description: Select and execute affected localClash and LuCI tests, and record results with evidence for the exact versions tested.
---

# localClash 功能測試

從受測版本的正式入口、實作和測試確認能力範圍。結果保存在該次驗收的證據中；
文件變更只做相關文件檢查，不新增產品實測紀錄。

## 選測與分工

- 主代理按變更選定功能、共享依賴、等價類、必要狀態轉移及獨立外部 oracle。
  沿用時核對原實測版本至候選的累積差異，保留原實測版本；不要求全量或所有功能雙核心重測。
- 功能測試交由子代理，指定 `model: gpt-6.1-terra`、`reasoning_effort: high`。
  主代理提供候選身分、所選契約、授權、環境及證據位置，核對結果並統一回寫；
  子代理不再派代理，無需第三方選測審查。
- 按完整產品能力選測，CLI／MCP／LuCI 不因入口不同重複算作功能。核對 Core／LuCI／Mihomo
  責任；Bug 回歸不能取代完整能力契約。

## 驗收原則

功能驗收以使用者從產品外部可觀察的結果為準，不以產品自己回報的 readiness 代替。
PID、HTTP 200、RPC 成功、task 完成、controller ready、狀態 JSON、配置檔、nft 規則、
lease 或資產存在，都只能解釋結果，不能單獨構成 PASS。

主機端 mock、fake、stub、靜態 grep、單元測試及 CI 可以檢查純函式、錯誤傳遞、格式、
建置及交易邊界，但不得列入 iStoreOS 功能驗收證據，也不得提高原實測版本或結果。
受控外部服務可以提供訂閱、下載、DNS 回應及網路 endpoint；不得替換被驗收的 localClash、
LuCI、rpcd、Mihomo、dnsmasq、procd、fw4、nft、iproute 或產品 helper。

## 測試模型

為所選能力定義本輪可執行的驗收條件，至少包含：

1. 前置產品狀態及由正式入口建立狀態的方法。
2. 使用者操作或真實事件。
3. 與被測元件獨立的結果 oracle，例如另一台 LAN client 的回應、實際出口 endpoint、
   重新開頁後的持久資料，或重啟後重新讀回的產品行為。
4. 功能宣稱包含的狀態轉移，例如首次執行、重複執行、停止、恢復、更新或重啟。
5. 失敗後應保持或恢復的使用者行為。只有功能本身宣稱管理該失敗時才列為必要轉移。

不窮舉所有硬件、網路供應商或配置排列。按產品支援契約劃分等價類，至少採用產品預設、
支援的舊版升級狀態、目前正式使用方式及變更涉及的輸入類別；用狀態轉移及組合覆蓋選例。
新 Bug 的專用回歸只能防止重現，不能取代上述功能契約或被稱為完整驗收。

### 升級狀態的來源

發布候選涉及持久資料、模板、能力快照、配置生成或遷移時，舊版升級是主要驗收路徑，
首次安裝只作補充。必須在同一個 qcow2 先安裝受支援的已發布舊版 binary 及匹配資產，並由
該舊版透過正式入口建立、套用及實際使用 workspace；記錄舊版／候選 binary 與資產 SHA、
升級前狀態 hash 及使用者可觀察基線。停止舊 runtime 後保留完整 workspace，只替換版本
擁有的程式與資產，再由候選正式入口完成刷新、遷移、生成、驗證、套用及讀回。

空白 workspace、由候選新建的狀態、從另一個測試複製的 workspace、直接修改 JSON／YAML，
或以候選程式偽造舊欄位，都沒有舊版狀態來源，只能標為首次安裝或 synthetic regression。
這些結果不得稱為升級、不得填補升級狀態轉移，也不得把受影響功能升格為發布 PASS。

## QEMU 環境

只保留 iMac 5K 上這一台持久 iStoreOS 路由器 VM，透過正式 LuCI／rpcd／Core
入口操作。宿主沿用 Wi-Fi SSH alias `imac-monterey`，遠端專案根目錄為
`/Users/imac/localClash-test`，VM 磁碟在該處 `.runtime/istoreos-qemu`。
[VM 腳本](../../../scripts/istoreos-test-env.sh)從 Mac Studio 透過 SSH 管理這份環境；
[宿主腳本](../../../scripts/istoreos-qemu-host.sh)在 iMac 執行 QEMU。
宿主執行檔與加速器設定在遠端 `.runtime/istoreos-qemu.env`；以 `status` 和實際程序核對。
Intel iMac 採 HVF、`Haswell,+invtsc,-hypervisor`、2 vCPU／2048 MiB，並沿用
UTM 5.0.9 的 interrupt-remapping IOMMU（不啟用 DMA translation）及 memory lock 預設。
目前 CLI runtime 依賴 iMac 的 `~/Applications/UTM.app`，由
[準備腳本](../../../scripts/istoreos-setup-qemu.sh)建立獨立命令列入口；該 App 是執行依賴，
不屬於可清理的下載或暫存。VM 不需要開啟 UTM GUI。
遠端連線或轉發失敗須明確報錯，不自動在 Mac Studio 建立或啟動另一台 VM。
不建立每輪 clone、
第二台 router、LAN client 或 WAN endpoint VM，也不另存整份 VM 磁碟作快照或驗收證據。
共用 VM 的測試依序執行，避免另一項測試的重置、安裝或停止破壞目前現場。

管理 LAN 固定為 `192.168.101.1/24`，Mac Studio 的 LuCI／SSH 入口仍為
`127.0.0.1:18089`／`12223`，透過 VM 腳本管理的 SSH tunnel 連至 iMac loopback。
`start` 會接通轉發。每次驗收先執行 `wait`，同時確認管理入口和 WireGuard WAN。
只需恢復管理連線時使用 `tunnel`。
MCP／Controller／VNC 同樣只經 loopback 轉發。管理轉發不提供 LAN client、DNS 或 UDP 的資料面。
DNS 專用的 UDP／TCP `15353` 只綁定 iMac loopback，轉發至 guest LAN 的 `53`；
可由 iMac 原生 client 驗證 guest DNS 回應，不能據此宣稱完整 LAN 透明接管已驗收。
iMac 原生 guest SSH 使用宿主 `.runtime/istoreos-qemu/id_ed25519` 的專用管理金鑰，
配合同目錄 `known_hosts`，連 `root@127.0.0.1:12223`；private key 只留 iMac，權限 `0600`。
原生顯式代理 oracle 可由這條 SSH 在 iMac loopback 建立轉發，目的埠從受測 Mihomo
實際 listener 核對。不要繞經 Mac Studio 的雙重反向轉發作為最終 native 資料面。
guest reset 後需重新完成管理授權與 VM 專用 host-key 信任，再執行正向驗收。
重置後若回到韌體預設的 `192.168.100.1`，由 VM serial console 將 `network.lan.ipaddr`
設為 `192.168.101.1`，提交 UCI 並 reload network，再完成以下隔離安裝。

### WireGuard WAN

宿主所在的網絡已有上游 LocalClash 透明代理。guest 的 `eth0` 使用固定 IPv4，
只允許帶 WireGuard 標記的 UDP 到指定端點。預設路由及自動 DNS 只來自
`wg_istore_wan`。兩個 QEMU user backend 都關閉 IPv6，管理端始終限制外連。
上游同名介面須保持 `localclash_bypass`，不得為測試更動正式路由器。

遷移後先比對兩端的 `scripts/istoreos-qemu-host.sh`，確保 iMac 已安裝同版宿主腳本。
保留 iMac 的 `.runtime/istoreos-qemu/wireguard/client.conf`（`0600`），不將它傳回
Mac Studio、不寫入證據、不輸出任何金鑰。首次安裝、重置、更換磁碟或設定、修復時，
在共用 VM 停止後執行以下步驟。完整保留產品 workspace 時無須 reset。

```bash
vm=scripts/istoreos-test-env.sh
"$vm" bootstrap
# 若為全新映像，在隔離模式完成管理 IP、SSH 授權及專用 host-key 信任
"$vm" wan-install
"$vm" stop
"$vm" start
"$vm" wait
```

[安裝腳本](../../../scripts/istoreos-wan-install.sh)只在隔離模式從 iMac 讀取設定，
以 guest UCI 與 fw4 持久化，失敗時保留隔離。平時直接用 `start`、`wait`。
[WAN 檢查](../../../scripts/istoreos-wan-check.sh)比對兩端 peer、握手、路由、
實際防漏規則、公網 DNS、可信 HTTPS 回應及上游 TCP、mangle、DNS 旁路計數增量。
允許接管使用的 `utun` 策略表，未標記 IPv6 必須無法出網。每次網絡狀態轉移後
執行 `"$vm" wan-check`。訂閱同步、更新前檢查會自動重驗。
異常時保留錯誤並停止正向驗收，禁止退回宿主 NAT 或僅以 LuCI 可用判定成功。

### 原生 LAN 用戶端

管理轉發接 `eth1`，獨立測試埠 `eth2` 經私有 Unix socket 連到 iMac 的
[原生測試用戶端](../../../scripts/istoreos-lan-probe/)。兩個埠分別接入同一個
`br-lan`。勿用 QEMU hub 混接管理 slirp，否則會向用戶端的 TCP 連線插入額外回包。
用戶端以 `192.168.101.50` 經 `192.168.101.1` 送出乙太網路封包，只接受 guest
LAN MAC 的回應。它不使用 macOS 預設路由、DNS 或顯式代理。一次執行一項。

在 Mac Studio 選定本輪 `run_id`，若 iMac 的 Go 不在 PATH，將
`LOCALCLASH_ISTOREOS_GO` 設為已核對的 iMac Go 執行檔絕對路徑。以下建置與探測皆在 iMac 執行。

```bash
vm=scripts/istoreos-test-env.sh
scripts/istoreos-lan-probe/build.sh "$run_id"
probe=".runtime/istoreos-acceptance/$run_id/lan-client/probe"
"$vm" host-exec "$probe" -probe control
"$vm" host-exec "$probe" -probe dns -transport udp
"$vm" host-exec "$probe" -probe dns -transport tcp
"$vm" host-exec "$probe" -probe gstatic -hold 3s
"$vm" host-exec "$probe" -probe trace
```

以 `control` 檢查可直出的可信 HTTPS 內容，`gstatic` 驗證 HTTPS 204，
`trace` 比對出口雜湊。搭配 `-hold` 時另從 controller 核對同一來源 IP、來源埠、
連線類型及群組。對照停止、啟用、恢復結果。TCP／UDP 的 DNS 回應僅證明該 DNS 路徑。
一般 UDP 轉交或其他不具備獨立 oracle 的契約仍記為 `NOT_RUN`。
其他受控 endpoint 使用 iMac 原生程序或既有實體設備，確認真實請求與回應。
禁止借用 `10.0.2.2` 或管理轉發繞過防漏規則。

### 真實產品現場

共用 VM 的產品狀態與輸入是驗收現場。首次安裝、舊版升級、一鍵更新、訂閱刷新、runtime、
接管及 DNS 驗收必須在這台 VM 內建立與正式路由器相同的現場：

1. 真實訂閱以正式路由器的 `/root/localclash/localclash-subscriptions.json` 為唯一來源；使用
   [real-scene 腳本](../../../scripts/istoreos-real-scene.sh)在 router 端經正式 `subscription get` 讀取，
   僅轉成既有 `uris` 輸入合約後串流到 VM SSH。host 不落盤、不輸出內容，再由 VM 內正式
   `subscription set` 及 `subscription refresh` 入口建立狀態。若 router 中任何 source 無法無損
   匯出為 URI，整次同步明確失敗，禁止只取可匯出部分。
2. 首次準備或重置共用 VM 後重新執行 `subscription-sync`。來源不存在、VM 無法刷新或結果
   沒有有效節點時明確失敗；腳本會記錄不含秘密的配置 SHA 證明，之後配置若被替換即失效。
   正向驗收不得改用 fixture、cache、手寫 URI 或候選程式生成的輸入。
3. 一鍵更新前執行 `assert-update-ready`，要求真實訂閱已刷新、Mihomo 正在運行、takeover
   `effective=true`，且 router DNS path 為 `mihomo`。缺少任何一項時，該狀態轉移記 `NOT_RUN`。
4. fixture 只可用於明列的負向輸入、受控故障或獨立 WAN endpoint，不得支持正向功能 PASS，
   也不得取代正式路由器訂閱或運行中的產品狀態。

標準使用順序：

```bash
scripts/istoreos-test-env.sh start
scripts/istoreos-test-env.sh wait
scripts/istoreos-real-scene.sh subscription-sync
# 透過正式 LuCI 初始化／啟動 runtime／套用 takeover
scripts/istoreos-real-scene.sh assert-update-ready
# 從 LuCI 頁面執行一鍵更新，並在全部狀態轉移持續執行外部 oracle
```

`scripts/istoreos-test-env.sh reset` 會替換共用 VM 的整個 writable overlay；需要乾淨系統時才
使用，並由上述 router source 重建真實訂閱。升級及其他需要先前狀態的轉移應保留同一份
workspace。重置前先保存必要的原始證據、版本與 hash 到該輪驗收目錄；保留報告及日誌，
不為每次 attempt 留存可開機磁碟。測後停止共用 VM、清理該輪暫存資料並記錄留下的產品
狀態，保留 VM 供下輪使用；不修改正式路由器訂閱，也不把秘密寫入版控證據。
Mac Studio 的 guest SSH 使用本機 `.runtime/istoreos-qemu/known_hosts` 的 VM 專用信任記錄；
reset 只移除 VM 專用記錄，
不得修改使用者的全域 `known_hosts`。正式路由器 SSH 仍使用使用者既有的嚴格信任設定。

網路功能在正常、停止、恢復及所選故障轉移後都要重新跑相同資料面 oracle。內部狀態、
log、counter、packet capture 只用於解釋外部成功或失敗。若外部 oracle 沒有執行，該資料面
結果就是 NOT_RUN；若 oracle 失敗，即使內部狀態全部顯示正常仍是 FAIL。

驗收前先在同一共用 VM 破壞一項必要路徑，確認 oracle 確實會失敗，再恢復候選進行正式
操作。這是測試敏感度檢查，不得把破壞後的預期失敗冒充產品負向能力 PASS。

## 執行

1. 比較候選與基準，列出受影響功能、共享依賴及必要交互，從受測版本確認適用狀態轉移。
2. 記錄 Core／LuCI commit、package 與 dependency SHA、iStoreOS image、Mihomo flavor／SHA、
   QEMU 拓撲、輸入等價類、正式入口、oracle、狀態轉移及沿用理由。
3. 若涉及持久狀態相容性，先按「升級狀態的來源」建立並保存舊版可用基線；沒有可驗證的
   舊版來源時，升級結果記為 ERROR 或 NOT_RUN，不得改用空白環境補位。
4. 從正式入口建立前置狀態並執行使用者流程；UI 能力走真 UI。每次狀態轉移後先判斷外部
   結果，再收集任務、runtime、接管、配置及日誌證據作解釋。
5. 保留首次失敗。診斷及修復不得改寫該 attempt；修復後用相同 oracle 重走原流程。
   環境問題只影響真正依賴它的測試，其他功能繼續。
6. 在本輪報告記下實測功能、狀態轉移、等價類、結果及證據。沿用維持原版本；局部通過不能
   升格整項 PASS。若本輪重現同一能力失敗，報告必須反映該失敗。

## 結果與發布

- PASS：正式產品入口及全部本輪必要狀態轉移均通過獨立外部 oracle。
- FAIL：正常產品操作或外部 oracle 違反契約；內部 readiness 不能覆蓋此結果。
- PARTIAL：同一功能只有部分明列契約取得有效結果，其餘逐項記 FAIL、ERROR 或 NOT_RUN。
- ERROR：測試基礎設施無法提供原計畫所需條件，且沒有取得產品結果。
- NOT_RUN：必要 oracle 或狀態轉移未執行。

原始證據及本輪報告全部放在 iMac 的
`/Users/imac/localClash-test/.runtime/istoreos-acceptance/<run-id>/`。
Mac Studio 空間緊張，不在本機建立驗收目錄、暫存下載、截圖或先落盤再上傳。
從本機執行的命令可將 stdout/stderr 直接串流至 VM 腳本的 `evidence <run-id> <相對檔名>`；
追加使用 `evidence-append`，讀回使用 `evidence-cat`，定位使用 `evidence-path`。
保留來源命令的退出碼（shell pipeline 啟用 `pipefail`）。需下載、產生檔案或執行 native
oracle 時優先使用 `host-exec` 在 iMac 直接完成，截圖亦直接串流至遠端證據入口。
宿主軟體、加速器、網路拓撲與受測版本都記在該輪證據中。
沿用歷史結果前核對入口、版本、斷言與原始證據，缺證據的範圍標為未驗證。
發布摘要（沿用 G99 名稱）列出候選、實測與沿用契約、首次失敗、修復回驗、NOT_RUN、
剩餘風險及證據入口。CI、建置、資產校驗及 mock 測試永遠不能替代 QEMU 功能驗收；
公開發布仍需使用者另行授權。
