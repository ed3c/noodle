# Goal Host

這份文件描述目前 source 的 CLI 與狀態，不證明既有 Host 已部署這個版本。

## Goal 與 Host 選擇

每個 Goal 可保留原生 Host selection。CLI 以原 Goal 檔案的 canonical path 與 bytes 摘要綁定 selection，再由原 Host owner 產生 Host 身分、profile、端點與續行資料。
正常 Soodles 任務保留語義 Goal、task 與授權；原 Host／control owner 產生執行所需的綁定資料。這些 CLI 不是另一份任務規格或 admission 授權。

```sh
noodle host template --profile /absolute/installed/profile.json
noodle host ensure --goal-file /absolute/original/goal.json
```

`template` 保存已安裝 profile 及其相依來源摘要。新 Host 使用該 template；來源變更會被拒絕。
`ensure --profile /absolute/profile.json` 可明確選擇 template override。已有 selection 時，不同 override 會被拒絕。
`ensure` 由呼叫的 Noodle binary 準備或讀回原 Goal Host。它依該 Goal 的 selection 核對 Host 世代、執行檔與 admission 政策。
`ensure` 初次準備隔離 profile 並啟動 Host。後續呼叫讀回原 selection；建立效果未知時返回 `unknown`，不重播啟動。

```sh
noodle host ensure --goal-file /absolute/original/goal.json \
  --new-host --request-file /absolute/original/new-host-operation.json
```

`--new-host` 與 `--request-file` 必須一起提供。CLI 保存原 operation 來源。重送相同 operation 只讀回或續行原選擇。
同一 Goal 的新 operation 可準備獨立 Host，並依新 Host 的資源政策入場。上一個 Host 正在退役時，CLI 核對本機保存的原退役紀錄與世代。原 Host 仍在等待退出、歸還租約或回收磁碟時，新 operation 也可派發。
舊 runtime、Git 提交、租約與磁碟回收仍由原 `host retire-completed` 核對。退出或結算證據不足時，原退役保留待讀回狀態。
如果上一個 Host 仍在建立中，原 operation 與資源預留的綁定完整時，明確指定的新 operation 可用獨立預留建立另一個 Host。缺少綁定證據時，CLI 保留原建立狀態。原 profile 讀回有效時，正常 `ensure` 可在原 Host 明確 blocked，或原程序及群組已確認不存在後，為後續新工作選擇替代 Host。
此 selection 不遷移已綁定或執行中的 request。原 request、未知效果與 native execution custody 仍屬原 owner，需原讀回。

## Worker 名額與隔離

每個 Goal Host 最多有 9 個 worker。同一 Host 的 rolling generations 合計共用 9 個名額；不同 Host 各有自己的帳本。
OpenShell gateway resident 另列 allocation，不扣 worker 名額。名額用完時，原佇列留在同一 Host 等待；capacity 不構成 Host fault。
CPU 忙碌率、實體 RAM 與 memory pressure 供觀察。Goal 準備與 worker admission 若使用全機資源帳本，仍須通過原 Swap 使用量、換出速率與磁碟檢查。未解決的 ownership、quota 寫入與歸還仍會阻擋 admission。

原 profile materializer 為每個 Host 建立獨立 gateway 設定、loopback 端點、mTLS／JWT／加密 key、client 設定、SQLite、VM state 與 custody 路徑。
payload 與 route spec 保留原來源。materializer 只準備本機檔案，不執行模型 credential provisioning；隔離設定不代表 gateway、VM 或模型憑證已可使用。
`status=ready` 只表示已讀回選定 Host 的 admission 身分與政策；`runtime_readiness=not_observed` 保留原生 runtime 與 credential readiness 的證據缺口。

## 沿用登入與憑證續供

新 Goal profile 的 `credential_source` 保留原登入 gateway、workspace 與 operator mTLS 來源。materializer 不複製 OAuth refresh grant。從另一個 Goal profile 建立替代 Host 時，來源仍指向原登入 gateway。
這個登入服務是明確的共用依賴。任務 gateway、SQLite、VM 與 custody 維持各 Host 隔離。
下文 Source 指原登入 gateway；Target 指各任務的 gateway。

worker 使用前，原 Gateway owner 只取得該 route 所需 provider 的 runtime credential，並配送到任務 gateway 的 external `stable_placeholder` provider。它不另建 refresh owner。
原 profile 的 `env_vars` 是 credential aliases。配送按公開 expiry 與實際 refresh owner 選取可供應的 key；已過期且不能續期的 alias 不會阻擋同群可用的 alias。Required 群保留任一 alias 可用的原語義，optional 群可為空。合法空選集不呼叫 credential getter，仍透過原 Update API 同步來源刪除的 config、credential 與 expiry。
當次未選取不等於來源已刪除。若 Source 仍保有該 key，或該 key 仍屬實際 refresh owner 的輸出，Target 會透過原 Update 的省略語義保留既有值。原 owner 將其公開 expiry 納入續供時程。只有來源讀回證明移除的 key 才送出刪除標記。
原 Gateway owner 按實際 expiry 持續更新 provider。placeholder 保留原 VM 與 worker 身分；更新成功仍須原 mutation／installation readback，不能從 redacted provider 資料推定 ACK。
登入服務故障時，原 owner 保留錯誤與續供義務。需要新憑證的工作不能冒充可用；已有有效憑證的 worker 不因登入服務故障被停止。授權失效沿原登入 owner 處理。

任務 gateway 初次啟動已取得原 resident，若只缺暫時的原生 readiness，
Noodle 在同一 resident 上做有界讀回。只有原生版本、compute driver 與
custody 均通過，才繼續原 admission。原程序已退出、身分衝突或啟動效果
未知時，需要原 Owner 判定下一個合法動作。

已進入 `credential_waiting` 的原 attempt 在 Source 恢復後使用同一
mTLS 連線設定重新讀回原 workspace 與 provider。當期讀回可提供
`source_unavailable` 或 `reauthorize`。後者來自原 provider 的 refresh
狀態及必要 credential，並且原 getter 沒有未決效果。本機 Codex 登入和
OpenShell gateway 登入各自有自己的 Owner。只有 Source 重新提供該 route
所需的憑證，原 attempt 才進入 Worker 建立。

對 macOS 上已交由使用者 LaunchAgent 管理的 Source，先按原 Goal Host
profile 登記一次。之後由 Noodle 在原派發的憑證等待中自動處理。

```sh
noodle host maintenance source-reconnect --register-launch-agent /absolute/original/source.plist
noodle host maintenance source-reconnect --registered-source
```

登記只綁定原 profile 的 Source 與既有 LaunchAgent。第二個指令唯讀，可加
`--apply` 從 CLI 執行同一個恢復流程。Noodle 偵測到原 loopback 連線拒絕時，
只喚起符合登記且已載入的服務。正常運行的服務不會重啟。服務啟動後，原
attempt 仍須實際讀到原 provider 提供的憑證才能建立 Worker。需要重新授權時，
由原登入 owner 處理。

`source-reconnect --plan ... --expected-source-instance ...` 仍以原 Source 計畫與
實例唯讀檢查 Noodle 管理的登入服務，可核對同一維護批次的原始設定歸檔。
這類 Source 的冷啟動仍沿原常駐資源 admission 與啟動續行。

每次 Target mutation 前，原 custody 以 schema v5 保存來源綁定、原 request ID 與加密 payload。未知的 Target 回覆保留同一筆請求；超過原服務的 24 小時去重界線後，不換新 ID 重播。
每次 Source getter 前，原 custody 保存本次選鍵與實際 refresh owner 的非秘密證據。回覆遺失時，只核對該次實際 owner；不從 profile 全部 aliases 猜出不存在的 owner。舊 pending 缺少這份證據時保留 unknown，不補造。
一般 receipt 與 log 不保存 token。解密依賴該任務 gateway 原 mTLS private key；該 key 與 custody 必須一起保留，不能用另一個 Host 的 key 接管。
未使用配送的既有 custody 維持 schema v4。standalone custody 與原 v3→v4 handover 不接受 v5；拒絕不會把 credential state 降版或丟棄。

Host 重啟後，持久的未知 credential 效果仍沿原 owner 讀回。未決的 Target mutation 會阻止最後一份租約釋放，因為該 gateway 可能仍在執行原 mutation。Source retrieval 回覆遺失則保留 unknown 與原登入 gateway 的讀回路徑；沒有活躍 consumer 或 VM 時，它不固定 Target resident。停止 Target 不會停止 Source refresh，也不會清除未知紀錄。沒有活躍 consumer 時，owner 只恢復既有 intent 或讀取原狀態，不開始新的 retrieval、renewal 或 VM。
這不提供 worker 自動 resume。原 RemoteHarness 沒有完整的重啟 carrier；尚未 Create 的 interrupted attempt 仍沿原讀回與 explicit-new-attempt 邊界處理。worker 結束不代表 credential ACK，原 shared-admission recovery guard 保留。

這些是來源可追溯的實作行為。真正的模型登入、同 VM 跨 token 到期與 worker 返回，仍須原生驗收；本文件不代表已部署或驗收通過。

### 歷史資源證據讀回

當 worker payload 已改變，歷史 storage-failure receipt 的讀回不能把現行 payload 指紋當成原 dispatch 身分。此相容 Reader 沿用原 profile 同目錄已有的 legacy native `static-validation.json`。它只接受 schema 1 中唯一對應該 profile 的項目，並核對 gateway／client 身分。原 profile 相依來源摘要（`SourceSHA256`）與 payload 摘要必須能精確重建 before-image 固定的完整 dispatch 指紋；檔名或 snapshot 內容本身不授權釋放資源。缺件、重複項目、身分或指紋不符仍拒絕。

此路徑只用於歷史證據讀回，不更改原 profile、payload、dispatch 或任務結果。新的 live Stop／Create／Exec 仍核對原 Frozen 輸入；資源停止與 actor 證據仍各自驗證。Native `NotFound` 不當成 `Stopped`。目前 Reader 仍需讀入可用的現行 profile，不提供遺失 payload 的還原或自動恢復。

## Control checkout

```sh
NOODLE_HOST_DIR=/absolute/selected/host noodle host control \
  --task-file /absolute/original/task.json
```

原 task 提供 `repository` 與可選的 `base_ref`。`control` 由原 Git owner 建立標準 worktree 及獨立 branch，保留 source checkout 的 HEAD 與修改。
這項 admission checkout 準備不啟動 worker，也不取得 worker 名額。
首次建立使用 task 的 `base_ref`；缺少時使用 `origin/HEAD`。重送讀回原 control。
原 checkout 遺失、branch 或 ancestry 不符時拒絕，不重建一份取代原證據。
`prepared` 不代表 task admission、worker 執行或候選驗收。

## Worker checkout custody

Host 的 disposable checkout 可透過 `.noodle` 與 `.worktrees` alias 使用原 durable storage。
原 `StorageSource` 固定 project、Git common directory 與 storage root；worker binding 另固定 logical path、physical path 與 Git admin directory。
對使用 durable alias 的 worker，`App.Create` 在 Git worktree 建立成功後，沿原 `EnsureCustody` 驗證這些來源及 Git backpointer，再發布 worker binding。
此驗證使用 App 已解析的 Git root 與原 environment，因此從 repository 子目錄啟動仍核對同一個 project。

若 Git 建立成功但 binding publication 失敗，checkout 保留。原 Loop 重用 App 管理的既有 checkout 前，交回原 App 驗證並續完 publication。
相同 binding bytes 仍完成 file、binding directory 與 storage directory 的同步；衝突 binding 或未知讀取錯誤會拒絕續行。
這個 publication 步驟不修改 worker 內容。後續 spawn、reset 或 requeue 仍沿原 task policy 與恢復條件。

完成讀回保留原 dispatch 的 logical worktree identity，並另沿原 custody 驗證 physical storage。
當 worker 使用 durable alias 時，Reader 要求已發布的 worker binding。完成讀回只提供原 session 證據，不決定 task acceptance 或 provider delivery。
此處描述來源邊界；真實 worker 完成、返回及中斷後續行仍需各自的原生觀察。

## 原未接納請求

```sh
noodle host admission-readback --request-file /absolute/original/attach.json
noodle host admission-transfer --request-file /absolute/original/attach.json \
  --target-host-root /absolute/selected/target \
  --config-file /absolute/original/successor.toml
noodle host admission-transfer-readback --request-file /absolute/original/attach.json
```

`admission-readback` 讀取原 Host 的 durable pre-admission refusal。單純缺少 receipt、context 或 owner 不能證明 `not_admitted`。
`admission-transfer` 核對原 refusal、未持有 native execution custody、目標 Host、binary 及保留 task policy 的設定，保存一個 successor request。它不派發 worker，也不接受 task。
若設定已綁定 `runtime.return_handoff`，此入口會拒絕 transfer。原 descriptor 綁定 Host；此入口沒有原 task owner 的新 Host 重綁證據。
目標 OpenShell profile 必須屬於選定目標目錄，且保留原 dispatch 與 gateway policy。原 request 與失敗原因不改寫。
`admission-transfer-readback` 只讀已 sealed transfer、原 proof 與目前 successor bytes；不聯絡兩個 Host，也不建立缺少的 proof。
`input_required` 保留缺少的原證據；pending、running 或 unknown successor 仍沿原 request 讀回，不因 transfer 準備成功而重試效果。

相關政策與維護邊界見 [CLI Reference](cli.md#共享資源額度swap-manager)。
