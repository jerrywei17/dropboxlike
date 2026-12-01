# CLAUDE.md

本檔提供 Claude Code 在此 repo 工作時的指引。

## 專案現況

Dropbox-like 多裝置文件同步系統（中型規模：數千～數萬用戶）。M0（開發環境）、M1（單裝置上傳下載）、M2（多裝置同步：journal、通知、三棵樹 Planner、daemon，design.md §7.8）已完成；**M3（衝突與版本）** 已實作：§6.4 全部衝突情境的 e2e、版本歷史與回收站（`ListRevisions` / `RestoreRevision` / `ListDeleted`，§6.7）、資料夾刪除帶 `cursor` 防止刪掉沒看過的變更、`.syncignore`（§7.5）、選擇性同步（§7.7）、大量刪除的確認 / 拒絕流程。**M4（分享資料夾）** 已實作：`SharingService`（分享、成員、掛載，design.md §8.1）、掛載點是成員 root namespace 中帶 `mount_ns_id` 的資料夾列、客戶端每個 namespace 一個引擎（`Syncer`，§8.4）、viewer 唯讀規劃、多 namespace 通知訂閱。M5 分成兩步：**M5a（營運）** 已實作：worker 的版本清理 / block GC / 對帳（design.md §10.3）、`journal_floor`（§5.3）、`AccountService` 裝置管理與即時撤銷（§9.1）、`Unshare`（§8.1）、角色快取（§8.2）、Prometheus 指標與告警規則（§11.4）、`cmd/admin`（§13.4）。**M5b（Web）** 已實作（design.md §7.9）：api 內的 REST gateway（grpc-gateway，經 in-process gRPC 連線）、HttpOnly cookie 的 Web session、React SPA（embed 進 api）、瀏覽器端 FastCDC 上傳（與 Go 以 golden 檔對齊）、notify 的瀏覽器認證（subprotocol）。**M5c（客戶端與邀請）** 已實作：分享改為「邀請 → 接受」（`namespace_invites`，design.md §8.1）、Device Authorization Grant（`client login` 在 Web 的 `/device` 核准，§9.2）、token 存 OS keychain（§9.3）、頻寬限速與下載續傳（§7.6）。**M6（上 GCP，只做 demo）** 進行中：Kustomize base + components + `overlays/local`（kind）/ `overlays/demo`、demo 的 Terraform、`deploy/k8s/deploy.sh` 與 `deploy/smoke.sh`（design.md §12.8）；staging / prod、Gateway、Cloud SQL / Memorystore、tracing 延到 M7。
完整設計見 `docs/design.md`，實作前先讀相關章節；設計若需變更，先更新文檔再改程式。

- 溝通與文檔使用繁體中文；程式碼、識別字、commit message 使用英文。

## 技術棧

- Go（伺服器與桌面客戶端，同一個 monorepo）
- PostgreSQL（metadata，以 `ns_id` hash 分區）、Redis（通知 Pub/Sub + 快取）、物件儲存（本地 MinIO / 正式 GCS）
- gRPC（客戶端 ↔ 伺服器）、REST/JSON（Web，經 grpc-gateway）、WebSocket（變更通知）
- 主要套件：`grpc-go`、`grpc-gateway`、`pgx`、`go-redis`、`minio-go`、`fsnotify`、`modernc.org/sqlite`（純 Go，不用 CGO）、`klauspost/compress/zstd`、`log/slog`、`prometheus/client_golang`
- Web（`web/`，pnpm）：React 19 + Vite + TypeScript、Tailwind CSS v4、shadcn/ui（Radix）、TanStack Query（伺服器狀態快取）與 TanStack Router

## 執行環境

本地用 Docker Compose 開發，將來部署到 GCP GKE。詳見 `docs/design.md` §12。

| | 本地（`deploy/compose.yaml`） | GCP |
|-|-------------------------------|-----|
| DB | postgres:16 | Cloud SQL（經 Auth Proxy sidecar） |
| Redis | redis:7 | Memorystore |
| 物件儲存 | MinIO | GCS |
| 入口 | 直接開 port | GKE Gateway + Cloud Armor |
| 憑證 / secrets | `.env`（不 commit） | Workload Identity、Secret Manager |
| 部署定義 | compose | Terraform + Kustomize（`deploy/k8s/overlays/{local,demo,staging,prod}`；demo 是最低成本環境，見 design.md §12.7） |

**可攜性規則**（新增程式時必須遵守，否則會卡住上 GKE）：
- 設定只從 `DBX_*` 環境變數讀取；不寫死 host、bucket、憑證；新增變數時同步更新 `.env.example` 與 design.md §12.6。
- 物件儲存一律透過 `BlobStore` 介面（實作：`s3` 給 MinIO、`gcs` 給 GCS），業務程式不直接 import minio-go 或 GCS SDK。
- presigned URL 要用「公開 endpoint」簽（本地是 `localhost:9000`，不是容器內的 `minio:9000`）。
- 伺服器是單一 binary 多角色（`server api|notify|worker|migrate`），所有環境共用同一個 image。
- 每個服務提供 `/healthz`、`/readyz`，並處理 SIGTERM 優雅關閉。
- Pod 無本地狀態；日誌輸出到 stdout，JSON 格式時等級欄位用 `severity`；tracing 走 OTLP。
- 只用 Cloud SQL 支援的 PostgreSQL 功能；JWT 驗證和限流寫在應用程式內，不依賴特定 gateway。
- 桌面客戶端在 host 原生執行，不放進容器（需要真實檔案系統事件）。

**WSL 注意**：repo 在 WSL 的 Linux 檔案系統（`~/project/dropboxlike`）。同步測試資料夾也要放在 Linux 檔案系統（如 `~/sync-test/`），不要放在 `/mnt/c`，因為 inotify 收不到 Windows 端對 `/mnt/c` 的修改。

## 目錄結構（部分仍為規劃）

```
cmd/{server,client,admin}   進入點；server 以子命令啟動不同服務；client 的 `sync` 是 daemon，其餘是一次性指令；admin 是營運 CLI（直連 DB，也打包進 image 的 /admin）
internal/chunker            FastCDC（min 1MB / avg 4MB / max 16MB）；gear table 與 golden 測試是儲存格式，不可改
internal/dbxpath            路徑正規化（NFC、path_lower、子樹範圍），伺服器與客戶端共用
internal/{auth,access}      AuthService、AccountService（裝置管理）、JWT interceptor、撤銷裝置集合（Revocations）；namespace 角色檢查與 Redis 角色快取（access.Roles）
internal/metadata           MetadataService（所有 metadata 寫入的唯一入口）與 SharingService（sharing.go）
internal/blockstore         Block Service：缺少的 block、presigned URL、下載權限
internal/rpcserver          api 角色的 gRPC server 組裝（interceptor、註冊、優雅關閉）
internal/{clientapi,transfer}  客戶端：連線與 token 更新；整個資料夾上傳 / 下載
internal/testutil/pgtest    整合測試用：每個測試建立獨立的已 migrate 資料庫
internal/syncengine         Planner（純函式）、Schedule、執行器、同步輪次與 daemon 迴圈；Syncer 協調多個 namespace
internal/syncignore         .syncignore（gitignore 語法、不分大小寫）的比對
internal/watcher            fsnotify（遞迴加 watch、debounce）；只負責觸發輪次
internal/localdb            客戶端 SQLite（remote / synced / local_index / excluded / mounts / meta）
internal/webapi             api 角色的 Web 部分：REST gateway（/api/dbx.v1.<Service>/<Method>）、/api/web/* session、SPA 與 CSP
internal/{config,logging,lifecycle,database}  共用基礎（已建立）
internal/blobstore          BlobStore 介面 + s3/（MinIO）、gcs/（伺服器簽 header 形式的 V4 PUT，見 design.md §12.2）；backend/ 依 DBX_BLOB_BACKEND 開啟
internal/notify             Redis 發布、notify 角色的 WebSocket hub；notify/wire 是客戶端共用的訊息格式
internal/worker             versions（版本與回收站清理）、gc（block GC）、reconcile（物件對帳）；advisory lock 防重複
internal/metrics            Prometheus 指標定義；每個角色的 HTTP port 提供 /metrics
proto/dbx/v1                protobuf 定義與產生的 Go 程式碼（含 *.pb.gw.go，產生的程式碼有 commit）
web/                        Web 前端（見下方「Web 前端」）；web/dist 由 web/embed.go embed 進 server
migrations/                 SQL migrations（goose，embed 進 binary）
test/e2e/                   多客戶端同步情境測試
deploy/compose.yaml         本地開發環境（profile app：伺服器角色；profile obs：Prometheus :9090）
deploy/prometheus/          Prometheus 設定與告警規則 alerts.yml
deploy/k8s/{base,components,overlays}  Kustomize（design.md §12.8）：components 是叢集內的 postgres / redis / minio / pg-backup；deploy.sh（先 migrate 再其餘）、forward.sh
deploy/terraform/demo/      demo 的 GCP 資源（state 在本地、不 commit）
deploy/smoke.sh             兩個裝置經 localhost 同步的煙霧測試（compose、kind、demo 共用）
Dockerfile                  伺服器 image（distroless、非 root）
```

## 常用指令

Go 裝在 `~/.local/go`（PATH 設定在 `~/.zshrc`）。`make help` 列出所有目標；第一次執行會自動從 `.env.example` 複製出 `.env`。

```sh
make deps              # 起 postgres / redis / minio、建 bucket、跑 migration（服務在 host 跑）
make run-api           # host 上跑 api（:8080）；另有 run-notify（:8081）、run-worker（:8082）
make up                # 全部在容器內（含 api / notify / worker）；make down 停止，make clean 連資料一起刪
make test              # 單元測試（不需外部服務）
make test-integration  # 加上 MinIO / PostgreSQL 整合測試（需先 make deps；migration 測試用 dbx_test 資料庫）
make migrate           # host 上執行 migration
make proto             # 改了 .proto 後重新產生（先 make proto-tools 安裝 buf 與 plugins）
make build-client      # 編譯客戶端到 bin/client
make admin ARGS="user show a@example.com"   # host 上跑 admin CLI；容器內是 docker compose exec api /admin ...
go test ./internal/lifecycle -run TestReadyz   # 跑單一測試
make web-build         # 建置 Web 前端到 web/dist（make run-api / build 會 embed 它）
make web-dev           # Vite :5173（/api 代理到 run-api；即時更新另需 run-notify）
make test-web          # 前端測試（FastCDC 對 Go golden 檔、路徑）
make kind-up           # kind 叢集部署 overlays/local（kind 用 go install sigs.k8s.io/kind@latest 安裝）
make k8s-forward       # port-forward 到 compose 相同的 port（先 make down）；make smoke 跑煙霧測試
make k8s-render        # render 所有 overlay 檢查 manifest
make demo-config / demo-creds / demo-deploy / demo-forward   # demo（先在 deploy/terraform/demo terraform apply）
make demo-start / demo-stop   # demo node pool 縮放 1 / 0
```

客戶端（伺服器 gRPC 在 `localhost:8443`，h2c 明文；notify 在 `ws://localhost:8081`，login 時預設由 `--server` 推得；密碼可用 `DBX_PASSWORD` 給；token 預設存 OS keychain，沒有時退回 `credentials.json`，`--token-store file` 可強制）：

```sh
bin/client --config-dir .dev/clientA register --email a@example.com
bin/client --config-dir .dev/clientA login --device-name A          # 印出代碼，在 Web 的 /device 核准（--no-browser 不開瀏覽器）
bin/client --config-dir .dev/clientB login --password --email a@example.com --device-name B   # 帳密登入（DBX_PASSWORD 有值時自動）
bin/client --config-dir .dev/clientA sync ~/sync-test/A      # daemon；--once 同步到穩定後結束
bin/client --config-dir .dev/clientB sync ~/sync-test/B
bin/client --config-dir .dev/clientA status                  # 狀態；列出被暫停的大量刪除
bin/client --config-dir .dev/clientA approve-deletes         # 或 reject-deletes（保留伺服器上的、下載回本地）
bin/client --config-dir .dev/clientA exclude /big            # 選擇性同步；include / excluded
bin/client --config-dir .dev/clientA history /a.txt          # 版本歷史；restore /a.txt REV
bin/client --config-dir .dev/clientA trash                   # 回收站（30 天）；undelete /a.txt [--to PATH]
bin/client --config-dir .dev/clientA share /proj             # 分享；invite /proj b@example.com [--role viewer] 送出邀請
bin/client --config-dir .dev/clientB invites                 # 收到的邀請；accept NS_ID [PATH] / decline NS_ID
bin/client --config-dir .dev/clientA shares                  # 所屬的分享資料夾；members / remove-member / leave / mount NS_ID
bin/client --config-dir .dev/clientA unshare /proj           # owner 取消分享，內容留在自己的空間
bin/client --config-dir .dev/clientA devices                 # 裝置列表；revoke-device ID、logout、account
bin/client --config-dir .dev/clientA limits --up 5MB --down 0  # 頻寬限速（0 = 不限），執行中的 daemon 2 秒內套用
bin/client --config-dir .dev/clientA upload ~/data /proj     # M1 一次性指令仍可用（download、ls -r）
```

一個 config 目錄只對應一個同步根目錄（記在 `<config-dir>/state.db`）；要換根目錄就換 config 目錄。每個掛載的分享資料夾另有 `<config-dir>/ns/<ns_id>.db`。exclude / approve-deletes 等指令寫這些狀態檔並更新 state.db 的 `control_seq`，執行中的 daemon 每 2 秒檢查一次。指令中的路徑都是同步根目錄下的路徑，經掛載點換算成 (namespace, 路徑)。

worker：`server worker versions|gc|reconcile|all`（常駐迴圈，預設每天 / 每週）；`--once` 或 `admin job gc` 立即跑一次。

整合測試以環境變數開關：`DBX_TEST_S3=1`（MinIO）、`DBX_TEST_GCS_BUCKET` + `DBX_TEST_GCS_SIGNER`（真實 GCS bucket，需要 ADC，`gcloud auth application-default login`；dev project 為 `dbx-dev-0v3cy4`，測試 bucket 物件 1 天後自動刪除）、`DBX_TEST_DATABASE_URL`（會刪光該資料庫的表，只能指向測試用資料庫）。需要資料庫的新測試用 `pgtest.New(t)`，它會在同一個 server 上建立獨立的資料庫，避免和 migration 測試互刪表。`test/e2e` 兩個變數都要；通知相關測試（`TestNotifyService`、`TestDaemonConvergence`、`TestDeviceRevocation`）與 `internal/access` 的角色快取測試另需 `DBX_REDIS_URL`（`make test-integration` 會從 `.env` 帶入）。e2e 的物件一律放在 `e2e/<uuid>/` 前綴下（`blobstore.Prefixed`），不會碰到開發環境 bucket 裡的 `blocks/`；新的 e2e 測試要用 `env.blobs`，不要自己 `s3.New`。worker 相關測試用 `env.worker(ahead)` 把時鐘往前撥，不必等 30 天。

同步引擎的測試：`internal/syncengine` 的 `TestPlan` 是三方比對的表格測試（新規則先加一列；忽略 / 排除規則在 `TestPlanIgnoreAndExclude`，掛載點與 viewer 唯讀規則在 `TestPlanMountsAndReadOnly`）；`test/e2e` 的 `TestSharingServer`（分享語意與權限）與 `TestSharedFolderSync`（三個用戶協作，M4 完成標準）；`test/e2e` 的 `TestConflictScenarios` 逐一跑 §6.4 的衝突情境並檢查零遺失（新情境加一列）；`test/e2e` 的 `TestWorkerCleanup`（版本清理、GC、漂移修復、對帳、GC 中途當掉的情境）、`TestUnshare`（M5a：取消分享後 owner 裝置不重傳）、`TestDeviceRevocation`；`test/e2e` 的 `TestWebGateway`（gateway、cookie session、瀏覽器式上傳下載）與 `TestWebNotifySubprotocol`；`test/e2e` 的 `TestInvites`（邀請不給存取權、接受才掛載）與 `TestDeviceAuth`（M5c）；e2e 要讓別人成為成員用 `addMember`（邀請 + 接受），不要只呼叫 `setMember`；`test/e2e` 的 `TestSyncProperty` 是隨機多裝置操作的性質測試，`DBX_PROPERTY_SEEDS=200` 跑更多種子、`DBX_PROPERTY_SEED=k` 重跑失敗的種子（失敗時會印出操作序列與三棵樹）。

## Web 前端（M5b，design.md §7.9）

- **結構**：`components/ui/` 是 shadcn/ui 產生的元件（用 `pnpm dlx shadcn@latest add <name>` 加新的，只依賴 tokens）；`components/` 是跨功能的組合元件；`features/<領域>/` 各自的頁面、元件與 mutation，**不 import 其他 feature 的內部檔案**（要共用就搬到 `components/`，或經該 feature 的 `index.ts`）；`api/` 每個 RPC 一個函式；`queries/` 是唯一定義 query key 的地方（`keys.ts`），mutation 成功後用 `invalidate.ts` 讓受影響的 namespace 失效。
- **Design tokens**（`styles/tokens.css`）三層：原始 `--palette-*` → 語意（shadcn 命名，亮 / 暗兩組）→ 元件（`--file-icon-*` 等）；`globals.css` 以 `@theme inline` 對應成 utility。元件只用語意層與元件層，不直接用 palette 或寫死顏色。
- **protojson**：int64 是字串（id 保持字串，顯示時再 `Number()`），bytes 是 base64。
- **FastCDC 是儲存格式**：`web/src/transfer/fastcdc.ts` 必須與 `internal/chunker` 切出相同的 block；兩邊都對 `internal/chunker/testdata/web_golden.json` 測試，不可只改一邊。
- refresh token 只在 HttpOnly cookie；refresh 一律經 `api/session.ts`（Web Locks 跨分頁序列化，否則會觸發重用偵測撤銷裝置）。
- `/device`（M5c）核准桌面客戶端的 Device Authorization Grant；共用資料夾頁列出待處理邀請（root 的 `changed` 讓 `['invites']` 失效）。
- 寫入操作帶畫面上看到的 `parent_rev`（刪資料夾另帶列出時的 cursor），`CONFLICT` 時回報並重新整理，不自動覆蓋。

## 不可違反的設計原則

改動同步相關程式時，以下規則優先於一切：

1. **永不悄悄遺失資料**：衝突時保留雙方（產生衝突副本）；修改 vs 刪除 → 修改勝出。
2. **Journal 是同步的唯一依據**：通知只是提示，不帶資料；客戶端一律以 `ListChanges(cursor)` 取得變更，操作必須冪等。
3. **先上傳 block，後 commit metadata**：commit 成功的版本，其所有 block 必定已存在。
4. **樂觀並行控制**：`CommitFile` / `MoveFile` 必須帶 `parent_rev`，不符時回 `CONFLICT`。
5. **版本先後只看伺服器 journal seq**，不用 mtime 判斷先後（mtime 只用於本地變更偵測）。
6. **客戶端以三棵樹（Local / Remote / Synced）做三方比對**，不可只比兩邊。
7. 下載寫入暫存檔後**原子 rename**；寫入前確認本地檔案未被修改。
8. 大量刪除保護（> 1,000 個或 > 25%）與同步根目錄消失時停止同步，不可移除。
9. 路徑一律 **NFC 正規化**；唯一性以 `path_lower` 檢查。
10. 日誌**不記錄檔名或路徑**，只記 `file_id`；客戶端永遠拿不到儲存憑證，只用 presigned URL。

## 測試要求

- Planner 以表格驅動測試窮舉三方比對組合。
- 同步邏輯需有 property-based 測試：隨機多客戶端操作序列（含離線、斷線、亂序），驗證最終收斂且無內容遺失。
- 客戶端程式碼需在 Linux / macOS / Windows 三平台通過。

## 已決定事項

- **去重範圍：每用戶**。`blocks` 主鍵為 `(user_id, hash)`，`file_revisions.block_owner_id` 指出 blocklist 屬於哪個用戶；查詢缺少的 block、下載權限檢查都要帶 user_id，不可只憑 hash（見 design.md §4.2）。
- **不做智慧同步 / 隨選下載**（placeholder 檔案）。
- **Delta 粒度維持 block 層級**（FastCDC 平均 4 MB），不做 rsync 式 delta。
- **Block 存原始內容，暫不壓縮**（M1 決定，design.md §4.3）：presigned PUT 綁 block hash（s3：`x-amz-checksum-sha256`；gcs：伺服器簽好的 header 形式 V4 請求帶 `x-goog-content-sha256`，只能單次 PUT、不可用 resumable，design.md §12.2），物件存在即代表內容已驗證，伺服器不需重算。要加壓縮得先設計驗證流程。
- **M1 auth**：帳密（argon2id）+ 15 分鐘 JWT + 輪換式 refresh token（重用已輪換的 token 會撤銷該裝置）。M5c：token 存 OS keychain（`zalando/go-keyring`，沒有 keychain 時退回 `credentials.json` 0600；`credentials.json` 的 `token_store` 記錄在哪，不混用），桌面登入預設走 Device Authorization Grant（design.md §9.2、§9.3）。
- **分享資料夾（M4）**：掛載點是成員 root namespace 中的 `files` 列（`mount_ns_id`），取代 `namespace_members.mount_path`；分享時項目連同 revision 搬到新 namespace、`file_id` 不變，客戶端因此可把 Synced tree 直接交接、不重傳。M5c 起新成員要接受邀請才成為成員並掛載：邀請存在 `namespace_invites`，**不是**成員資格，角色檢查只看 `namespace_members`（改權限檢查時不可讓邀請拿到存取權）。不支援巢狀分享。
- **M5a 營運**：版本「被取代超過 30 天」才刪（不是建立超過 30 天）；回收站 30 天後連同 revision 永久刪除。GC 刪物件時一定持有該 `blocks` 列的鎖；GC 可能正在處理的列（at-risk）在 commit 時重新 `Stat`（design.md §10.3）——改 GC 或 commit 路徑時不可破壞這兩點。worker 在 GKE 用 Deployment（常駐迴圈）而非 CronJob，才抓得到指標。取消分享是「刪除分享資料夾」的唯一方式（內容回到 owner，再由 owner 照一般方式刪除進回收站）。
- **M5b Web 前端**：React + Vite SPA，build 結果以 Go embed 由 api 提供（同一個 image）。
- **M5c 傳輸**：限速是 block 傳輸 HTTP transport 上的 token bucket（daemon 共用，gRPC 不限速；「自動」模式不做）。原規劃的「傳輸佇列持久化」改為**只持久化下載到一半的檔案**（`partial_downloads`，續傳前重驗 hash）；不存動作佇列，因為每輪都從三棵樹重新規劃，上傳靠伺服器的 `NEED_BLOCKS` 天然續傳（design.md §7.6）。
- **檔案移動會新增一筆沿用原 blocklist 的 revision**，讓 `latest_rev` 永遠指向 revision，`parent_rev` 也能擋並行移動（design.md §5.3）。
