# dropboxlike

類 Dropbox 的多裝置檔案同步系統：把檔案放進本地資料夾，系統會把變更同步到雲端，再同步到同一個用戶（以及分享對象）的其他裝置。伺服器、桌面客戶端與 Web 前端都在這個 monorepo 裡。

設計上依序重視三件事：**不遺失資料**（衝突時保留雙方、修改勝過刪除、大量刪除會暫停確認）、**最終一致**（所有裝置收斂到相同狀態）、**有效率**（內容定義分塊，只傳變更的 block，重複內容只存一份）。

完整設計見 [`docs/design.md`](docs/design.md)。

## 功能

- **多裝置同步**：桌面 daemon 監看檔案系統，以 Local / Remote / Synced 三棵樹做三方比對；伺服器 journal 是唯一依據，WebSocket 通知只是提示
- **分塊與去重**：FastCDC（平均 4 MB），每個用戶各自去重；block 經 presigned URL 直傳物件儲存，伺服器不經手內容
- **衝突與版本**：衝突副本、版本歷史與還原、30 天回收站、`.syncignore`、選擇性同步
- **分享資料夾**：邀請 → 接受後掛載，editor / viewer 角色
- **帳號與裝置**：Device Authorization Grant（在瀏覽器核准桌面客戶端登入）、token 存 OS keychain、裝置即時撤銷
- **Web 前端**：瀏覽、上傳下載（瀏覽器端 FastCDC，與桌面客戶端切出相同的 block）、版本、回收站、分享、裝置管理
- **營運**：版本清理、block GC、物件對帳 worker，Prometheus 指標與告警，admin CLI
- **傳輸**：頻寬限速、大檔下載續傳

## 架構

```
桌面客戶端 / 瀏覽器
   │  gRPC（Web 經 REST gateway）      │ WebSocket（變更通知）    │ presigned URL（block 直傳）
   ▼                                   ▼                          ▼
 api（Auth / Metadata / Block / Sharing）  notify               物件儲存（MinIO / GCS）
   │                                   │
   ▼                                   ▼
 PostgreSQL（metadata、journal）  ←→  Redis（Pub/Sub、角色快取）      worker（GC、版本清理、對帳）
```

伺服器是單一 binary 多角色（`server api|notify|worker|migrate`），所有環境共用同一個 container image。

| | |
|-|-|
| 伺服器、桌面客戶端 | Go（gRPC、pgx、go-redis、fsnotify、純 Go SQLite） |
| Web | React 19、Vite、TypeScript、Tailwind CSS v4、shadcn/ui、TanStack Query / Router |
| 儲存 | PostgreSQL 16、Redis 7、MinIO（本地）/ GCS（GCP） |
| 部署 | Docker Compose（本地）、Kubernetes + Kustomize、Terraform（GCP） |

## 快速開始

需要 Go（版本見 `go.mod`）、Docker、Node.js 與 pnpm（只有改 Web 前端時需要）。

```sh
make up              # 在容器內起整套服務：postgres、redis、minio、api、notify、worker
make build-client    # 編譯桌面客戶端到 bin/client
```

第一次執行會從 `.env.example` 複製出 `.env`。服務起來後：

- Web：http://localhost:8080
- gRPC：`localhost:8443`（本地為明文 h2c）
- notify：`ws://localhost:8081`

用兩個 config 目錄模擬兩台裝置：

```sh
bin/client --config-dir .dev/A register --email a@example.com
bin/client --config-dir .dev/A login --password --email a@example.com --device-name A
bin/client --config-dir .dev/B login --password --email a@example.com --device-name B

mkdir -p ~/sync-test/A ~/sync-test/B
bin/client --config-dir .dev/A sync ~/sync-test/A    # daemon；--once 同步到穩定後結束
bin/client --config-dir .dev/B sync ~/sync-test/B
```

不加 `--password` 時，`login` 會印出代碼，在 Web 的 `/device` 頁面核准。其他指令（`history`、`trash`、`share`、`invite`、`exclude`、`devices`、`limits` 等）見 `bin/client help`。

> WSL 使用者：同步資料夾要放在 Linux 檔案系統（如 `~/sync-test`），不要放在 `/mnt/c`，否則收不到檔案變更事件。

### 開發

```sh
make deps            # 只起 postgres / redis / minio 並跑 migration
make run-api         # 在 host 上跑 api（另有 run-notify、run-worker）
make web-dev         # Vite dev server :5173（/api 代理到 run-api）
make help            # 列出所有目標
```

## 測試

```sh
make test              # 單元測試，不需要外部服務
make test-integration  # 加上 PostgreSQL / MinIO / Redis 的整合測試與 e2e（需先 make deps）
make test-web          # Web 前端測試
```

`test/e2e` 有多客戶端同步情境、所有衝突情境的零遺失檢查，以及隨機多裝置操作的性質測試（`DBX_PROPERTY_SEEDS=200` 跑更多種子）。

## 部署

Kubernetes manifests 在 `deploy/k8s`（base + components + overlays），說明見 design.md §12.8。

**本地 Kubernetes（kind）**：用和 GCP 相同的 manifests 在本機驗證。

```sh
go install sigs.k8s.io/kind@latest
make down            # 釋出 compose 佔用的 port
make kind-up         # 建 kind 叢集、build image、部署
make k8s-forward     # 另開終端機：port-forward 到 localhost
make smoke           # 兩台裝置的同步煙霧測試
```

**GCP demo**：最低成本環境（zonal GKE、Spot 節點、叢集內 PostgreSQL / Redis、GCS），不建負載平衡器，以 port-forward 連線。步驟見 design.md §12.7、§12.8，Terraform 在 `deploy/terraform/demo`。

```sh
make demo-config demo-creds demo-deploy   # 在 terraform apply 之後
make demo-forward                         # 另開終端機
make demo-stop / demo-start               # 不用時把節點縮到 0
```

正式環境（Cloud SQL、Memorystore、GKE Gateway、Cloud Armor）規劃在 M7。

## 專案結構

```
cmd/{server,client,admin}   進入點：伺服器（多角色）、桌面客戶端、營運 CLI
internal/                   伺服器與客戶端的套件（syncengine、metadata、blockstore、chunker、notify、worker…）
proto/dbx/v1                protobuf 定義與產生的程式碼
web/                        Web 前端（build 結果 embed 進 api）
migrations/                 SQL migrations（embed 進 binary）
test/e2e/                   多客戶端同步情境測試
deploy/                     compose、Kubernetes、Terraform、Prometheus、smoke 測試
docs/design.md              技術設計文檔
```

## 里程碑

| | |
|-|-|
| M0–M2 | 開發環境、單裝置上傳下載、多裝置同步 |
| M3 | 衝突與版本、回收站、`.syncignore`、選擇性同步 |
| M4 | 分享資料夾 |
| M5a / b / c | 營運（GC、指標、撤銷）、Web 前端、邀請與裝置登入、限速與續傳 |
| M6 | GCP demo 環境（Kubernetes、Terraform）— 進行中 |
| M7 | 正式環境 |
