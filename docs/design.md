# Dropbox-like 文件同步系統 — 技術設計文檔

| 項目 | 內容 |
|------|------|
| 狀態 | 草稿 v0.5（M1–M5b 決定事項已併入，M5c 見 §7.6、§8.1、§9.2、§9.3） |
| 日期 | 2026-12-01 |
| 目標規模 | 中型多用戶（數千～數萬用戶，可水平擴展） |
| 技術棧 | Go（伺服器與客戶端）、PostgreSQL、Redis、S3 相容物件儲存 |

---

## 目錄

1. [概述](#1-概述)
2. [需求](#2-需求)
3. [整體架構](#3-整體架構)
4. [分塊與去重](#4-分塊與去重)
5. [資料模型](#5-資料模型)
6. [同步協議](#6-同步協議)
7. [客戶端設計](#7-客戶端設計)
8. [分享與權限](#8-分享與權限)
9. [安全](#9-安全)
10. [可靠性與擴展](#10-可靠性與擴展)
11. [可觀測性](#11-可觀測性)
12. [部署與開發環境](#12-部署與開發環境)
13. [專案結構與里程碑](#13-專案結構與里程碑)
14. [風險與待決問題](#14-風險與待決問題)

---

## 1. 概述

### 1.1 目標

建立一套讓使用者在多台裝置之間自動、可靠地同步檔案的系統：使用者把檔案放進本地的同步資料夾，系統負責把變更送到雲端，再送到該使用者（以及分享對象）的其他裝置。

設計上最重要的三件事，依優先順序：

1. **不遺失資料**：任何情況下（斷線、衝突、當機）都不能悄悄覆蓋或刪除使用者的資料。
2. **最終一致**：所有裝置最後都會收斂到相同狀態。
3. **有效率**：只傳輸變更的部分，重複內容只存一份。

### 1.2 非目標（MVP 不做）

- 即時協作編輯（如 Google Docs 式的多人同時編輯同一檔案）
- 端對端加密（伺服器端仍可讀取內容，以支援去重與 Web 預覽）
- 行動端 App（iOS / Android）
- 多區域（multi-region）部署
- LAN 內裝置間直接同步（LAN sync）
- 智慧同步 / 隨選下載（placeholder 檔案、開啟時才下載）：已決定不做，所有已選擇同步的檔案都完整下載到本地

### 1.3 名詞表

| 名詞 | 定義 |
|------|------|
| **Namespace** | 一棵獨立的檔案樹，是同步與權限的基本單位。每個用戶有一個 root namespace，每個分享資料夾也是一個獨立 namespace。 |
| **Block** | 檔案依內容切出來的片段（平均 4 MB），以 SHA-256 識別，是儲存與傳輸的最小單位。 |
| **Blocklist** | 組成某個檔案版本的 block hash 有序列表。 |
| **Revision (rev)** | 檔案的某個版本，每次修改產生新 rev。 |
| **Journal** | 每個 namespace 的變更日誌，序號（seq）單調遞增。 |
| **Cursor** | 客戶端在某 namespace 已同步到的 journal 位置。 |

---

## 2. 需求

### 2.1 功能需求

| # | 需求 | 說明 |
|---|------|------|
| F1 | 多裝置雙向同步 | 任一裝置的新增 / 修改 / 刪除 / 改名 / 移動，自動同步到其他裝置 |
| F2 | 離線編輯 | 離線期間的變更在恢復連線後自動同步 |
| F3 | 衝突處理 | 同一檔案在多處同時修改時，保留所有版本、不遺失資料 |
| F4 | 選擇性同步 | 使用者可選擇某些資料夾不同步到本機 |
| F5 | 版本歷史 | 保留 30 天內的檔案歷史版本，可還原 |
| F6 | 回收站 | 刪除的檔案 30 天內可還原 |
| F7 | 分享資料夾 | 邀請其他用戶共用資料夾，權限分唯讀 / 可寫 |
| F8 | Web 存取 | 透過瀏覽器瀏覽、上傳、下載檔案 |

### 2.2 非功能需求

| 項目 | 目標 |
|------|------|
| 單檔大小上限 | 50 GB |
| 變更傳播延遲 | 小檔案從 commit 到其他在線裝置收到通知 < 2 秒（P95） |
| 可用性 | 99.9%（每月停機 < 44 分鐘） |
| 資料持久性 | 依賴物件儲存（GCS 設計為 11 個 9） |
| 斷點續傳 | 以 block 為單位，中斷後不需從頭開始 |
| 客戶端資源 | 閒置時 CPU < 1%、記憶體 < 150 MB（10 萬個檔案） |

### 2.3 容量估算

假設：5 萬註冊用戶、日活 30%、每人平均 20 GB、平均 10 萬個檔案、每人每天約 200 次檔案變更。

| 項目 | 估算 |
|------|------|
| 邏輯儲存量 | 50,000 × 20 GB ≈ **1 PB** |
| 去重後實際儲存（每用戶去重，假設節省 ~28%） | ≈ **0.72 PB**，加上 30 天版本歷史約 +15% |
| Metadata 列數 | 50,000 × 100,000 ≈ **50 億**筆 file 記錄（需分區 / 分片） |
| Commit QPS | 15,000 日活 × 200 / 86,400 ≈ 35 QPS 平均，尖峰抓 10 倍 ≈ **350 QPS** |
| 長連線數 | 日活用戶 × 平均 1.5 台在線裝置 ≈ **2.5 萬**條 WebSocket |
| 上傳頻寬 | 每日新增約 1% 資料量 ≈ 10 TB/天 ≈ 平均 1 Gbps，尖峰 3–5 Gbps |

結論：metadata 層的瓶頸在**資料量**而非 QPS；block 層的瓶頸在**頻寬**，因此讓客戶端直接與物件儲存傳輸，不經應用伺服器。

---

## 3. 整體架構

```mermaid
flowchart LR
    subgraph Client["客戶端 (Go daemon)"]
        W[Watcher] --> I[Indexer<br/>本地 SQLite]
        I --> SE[Sync Engine]
        SE --> T[Transfer<br/>上傳/下載]
    end

    subgraph Edge["邊緣層"]
        GW[API Gateway<br/>TLS / JWT / 限流]
    end

    subgraph Services["應用服務 (無狀態, 可水平擴展)"]
        MS[Metadata Service]
        BS[Block Service]
        NS[Notification Service]
        AS[Auth Service]
    end

    subgraph Storage["儲存層"]
        PG[(PostgreSQL<br/>metadata)]
        RD[(Redis<br/>Pub/Sub + 快取)]
        OS[(物件儲存<br/>MinIO 本地 / GCS 正式)]
    end

    subgraph Workers["背景工作"]
        GC[Block GC]
        VC[版本清理]
        TH[縮圖 / 預覽]
    end

    SE -- gRPC --> GW
    SE -. WebSocket .-> GW
    T -- presigned URL<br/>直傳 --> OS
    GW --> MS & BS & NS & AS
    MS --> PG
    MS -- 發布變更 --> RD
    NS -- 訂閱 --> RD
    BS --> PG
    BS -- 簽發 URL --> OS
    GC & VC --> PG & OS
    TH --> OS
```

### 3.1 元件職責

| 元件 | 職責 | 狀態 |
|------|------|------|
| **Client daemon** | 監看本地檔案、維護本地索引、執行同步決策、傳輸 block | 本地 SQLite |
| **API Gateway** | TLS 終結、路由由環境提供（本地直連、GKE 用 Gateway + Cloud Armor）；JWT 驗證與限流寫在應用程式的 gRPC interceptor 內（見 §12.1） | 無 |
| **Auth Service** | 登入、裝置授權、token 簽發與撤銷 | PostgreSQL |
| **Metadata Service** | 檔案樹、revision、journal、權限檢查；所有 metadata 寫入的唯一入口 | 無（狀態在 PG） |
| **Block Service** | 查詢哪些 block 缺少、簽發 presigned URL、驗證上傳完成 | 無（狀態在 PG / S3） |
| **Notification Service** | 維持客戶端 WebSocket 長連線，namespace 有變更時推送訊號 | 連線狀態（在記憶體，可丟失） |
| **PostgreSQL** | metadata 的唯一真實來源（source of truth） | 主從 + 讀副本 |
| **Redis** | 變更通知的 Pub/Sub；熱點 metadata 快取 | 可丟失 |
| **物件儲存** | 存放 block 內容，key 為 block hash | 持久 |

### 3.2 關鍵設計原則

- **Metadata 與內容分離**：metadata 走小而頻繁的 RPC，內容走大流量的物件儲存直傳。
- **Journal 是唯一的同步依據**：通知只是「提示」，客戶端永遠透過拉取 journal 取得真實變更，通知丟失只會延遲而不會出錯。
- **先上傳 block，後提交 metadata**：commit 成功時，該版本所需的所有 block 必定已存在，其他裝置看到的任何版本都能完整下載。

---

## 4. 分塊與去重

### 4.1 內容定義分塊（CDC）

採用 **FastCDC**：

| 參數 | 值 |
|------|----|
| 最小 block | 1 MB |
| 平均 block | 4 MB |
| 最大 block | 16 MB |

為什麼不用固定大小分塊：在檔案中間插入 1 byte，固定分塊會讓之後所有 block 的邊界位移、全部重傳；CDC 依內容決定切點，只有插入點附近 1–2 個 block 會改變。

小於 1 MB 的檔案視為單一 block。

### 4.2 Block 識別與去重

- **Block ID = SHA-256(原始內容)**，物件儲存 key 為 `blocks/{user_id}/{hash[0:2]}/{hash}`。
- **每用戶去重**：去重範圍限定在同一用戶（block 的擁有者 = 上傳者）。同一用戶的相同內容只存一份；不同用戶即使內容相同也各存一份。`blocks` 以 `(user_id, hash)` 為主鍵，`refcount` 記錄被多少 revision 引用。
- 每個 revision 記錄 `block_owner_id`（提交該版本的用戶），其 blocklist 中的 hash 一律解讀為該用戶的 block。分享資料夾中，成員 B 修改檔案時只能沿用 B 自己已有的 block，缺少的由 B 上傳；其他成員下載時依 `block_owner_id` 取得 block。`RestoreRevision` 沿用被還原版本的 `block_owner_id`。
- 上傳前客戶端呼叫 `CommitFile`，伺服器回傳缺少的 block，客戶端只上傳那些。
- **內容必須符合 hash**（防止客戶端謊報 hash 污染分享資料夾中其他成員看到的檔案）：presigned PUT 把 block hash 與 `Content-Length` 納入簽章（s3 用 `x-amz-checksum-sha256`；gcs 用 header 形式的 V4 簽章與 `x-goog-content-sha256`，見 §12.2），物件儲存會拒絕內容不符的上傳，因此物件存在即代表內容已驗證，伺服器不需再下載重算。這個做法要求物件內容就是 block 原文（見 §4.3）。
- 伺服器不靠客戶端「回報上傳完成」：第二次 `CommitFile` 時，對 `blocks` 表中還沒有的 hash 以 `Stat` 確認物件存在且大小正確，再補一列 `pending`。

> 為什麼不用全域去重：全域去重存在隱私側通道（可透過「是否需要上傳」推測某內容是否已存在於系統中）。每用戶去重讓「需要上傳哪些 block」只反映用戶自己的資料，代價是儲存成本約 +20%。見 [§14](#14-風險與待決問題) R2。

### 4.3 壓縮與加密

- **M1 起先存原始內容，不壓縮**（已決定）。理由：壓縮後物件內容不再等於 block 原文，presigned PUT 的 checksum 只能驗證壓縮後的位元組，「內容 == block hash」就得由伺服器另外下載、解壓、重算，還要多一個「已驗證」狀態擋住 commit。原始內容則讓物件儲存免費做完全量驗證（§4.2）。`blocks.stored_size` 目前等於 `size`。
- 之後若要加壓縮（zstd level 3、壓縮後 > 原始 95% 則存原文），需另外設計：`blocks` 增加 stored hash 與驗證狀態、背景驗證 worker、上傳協定回報壓縮後大小與 hash。Hash（block ID）仍以**壓縮前**內容計算，去重不受影響。
- 靜態加密使用物件儲存的伺服器端加密（GCS 預設加密，需要時改用 CMEK）。

---

## 5. 資料模型

### 5.1 ER 概觀

```mermaid
erDiagram
    users ||--o{ devices : owns
    users ||--|| namespaces : "root namespace"
    namespaces ||--o{ namespace_members : has
    users ||--o{ namespace_members : joins
    namespaces ||--o{ namespace_invites : "pending invites"
    users ||--o{ namespace_invites : "is invited"
    users ||--o{ device_authorizations : approves
    namespaces ||--o{ files : contains
    files ||--o{ file_revisions : has
    namespaces ||--o{ journal : logs
    file_revisions }o--o{ blocks : references
```

### 5.2 Schema

```sql
CREATE TABLE users (
    user_id        BIGSERIAL PRIMARY KEY,
    email          TEXT UNIQUE NOT NULL,
    password_hash  TEXT NOT NULL,          -- argon2id
    root_ns_id     BIGINT NOT NULL,
    quota_bytes    BIGINT NOT NULL,
    used_bytes     BIGINT NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE devices (
    device_id      UUID PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users,
    name           TEXT NOT NULL,          -- 用於衝突副本命名
    platform       TEXT NOT NULL,          -- windows / macos / linux / web
    last_seen_at   TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()   -- M5a
);

-- refresh token 只存 SHA-256；使用時輪換（舊的標記 rotated），
-- 若已輪換的 token 再被使用，視為外洩，撤銷該裝置全部 token
CREATE TABLE refresh_tokens (
    token_hash     BYTEA PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users,
    device_id      UUID NOT NULL REFERENCES devices,
    expires_at     TIMESTAMPTZ NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at     TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ
);

CREATE TABLE namespaces (
    ns_id          BIGSERIAL PRIMARY KEY,
    kind           TEXT NOT NULL,          -- 'root' | 'shared'
    owner_id       BIGINT NOT NULL REFERENCES users,
    next_seq       BIGINT NOT NULL DEFAULT 1,  -- journal 序號產生器
    name           TEXT,                       -- shared：分享時的資料夾名稱，新成員的預設掛載名稱（M4）
    journal_floor  BIGINT NOT NULL DEFAULT 0,  -- cursor 低於此值須 full resync（M5a，§5.3）
    unshared_at    TIMESTAMPTZ                 -- shared：取消分享的時間，之後沒有成員也沒有內容（M5a，§8.1）
);

CREATE TABLE namespace_members (
    ns_id          BIGINT REFERENCES namespaces,
    user_id        BIGINT REFERENCES users,
    role           TEXT NOT NULL,          -- 'owner' | 'editor' | 'viewer'
    PRIMARY KEY (ns_id, user_id)           -- 掛載點是成員 root namespace 中的 files 列（§8.1）
);
CREATE INDEX namespace_members_user ON namespace_members (user_id);

-- 待處理的分享邀請（M5c，§8.1）。不是成員資格：角色檢查只看 namespace_members，
-- 所以邀請不會給任何存取權
CREATE TABLE namespace_invites (
    ns_id          BIGINT NOT NULL REFERENCES namespaces,
    user_id        BIGINT NOT NULL REFERENCES users,       -- 被邀請者
    role           TEXT NOT NULL,                          -- 'editor' | 'viewer'
    invited_by     BIGINT NOT NULL REFERENCES users,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, user_id)
);
CREATE INDEX namespace_invites_user ON namespace_invites (user_id);

-- OAuth2 Device Authorization Grant（M5c，§9.2）。device_code 只存 SHA-256
CREATE TABLE device_authorizations (
    device_code_hash BYTEA PRIMARY KEY,
    user_code      TEXT NOT NULL UNIQUE,   -- 例如 'BCDF-GHJK'，存不含 '-' 的大寫
    device_name    TEXT NOT NULL,
    platform       TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at     TIMESTAMPTZ NOT NULL,   -- 建立後 10 分鐘
    last_poll_at   TIMESTAMPTZ,
    approved_by    BIGINT REFERENCES users,
    denied_at      TIMESTAMPTZ,
    device_id      UUID                    -- 換發 token 後填入；之後不能再換
);

-- 以 ns_id 做 hash 分區（PostgreSQL declarative partitioning）
CREATE TABLE files (
    ns_id          BIGINT NOT NULL,
    file_id        UUID NOT NULL,          -- 穩定 ID，改名不變
    path           TEXT NOT NULL,          -- NFC 正規化
    path_lower     TEXT NOT NULL,          -- 大小寫不敏感唯一性檢查
    is_dir         BOOLEAN NOT NULL,
    latest_rev     BIGINT,
    is_deleted     BOOLEAN NOT NULL DEFAULT false,
    deleted_at     TIMESTAMPTZ,
    deleted_seq    BIGINT,                 -- 刪除批次：該次 DeleteFile 最上層項目的 journal seq（M3，§6.7）
    mount_ns_id    BIGINT,                 -- 掛載點：被掛載的 namespace（M4，§8.1）；is_dir = true
    PRIMARY KEY (ns_id, file_id)
) PARTITION BY HASH (ns_id);

-- 每個用戶對同一個 namespace 最多一個掛載點
CREATE UNIQUE INDEX files_mount
    ON files (ns_id, mount_ns_id) WHERE mount_ns_id IS NOT NULL AND NOT is_deleted;

CREATE UNIQUE INDEX files_live_path
    ON files (ns_id, path_lower) WHERE NOT is_deleted;

-- 子樹查詢用位元組序範圍：/a/b 的子孫 = [ '/a/b/', '/a/b0' )（'0' 緊接在 '/' 之後）
CREATE INDEX files_live_path_c
    ON files (ns_id, path_lower COLLATE "C") WHERE NOT is_deleted;

CREATE TABLE file_revisions (
    ns_id          BIGINT NOT NULL,
    file_id        UUID NOT NULL,
    rev            BIGINT NOT NULL,        -- = 產生此版本的 journal seq
    size           BIGINT NOT NULL,
    content_hash   BYTEA NOT NULL,         -- 整檔 hash（blocklist hash 的 hash）
    blocklist      BYTEA[] NOT NULL,
    block_sizes    INTEGER[] NOT NULL,     -- 與 blocklist 一一對應，下載時用來算 offset
    block_owner_id BIGINT NOT NULL,        -- blocklist 所屬的去重範圍（提交者 user_id）
    client_mtime   TIMESTAMPTZ,            -- 僅供顯示，不用於排序
    device_id      UUID,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, file_id, rev)
) PARTITION BY HASH (ns_id);

CREATE TABLE journal (
    ns_id          BIGINT NOT NULL,
    seq            BIGINT NOT NULL,
    file_id        UUID NOT NULL,
    op             TEXT NOT NULL,          -- 'add' | 'modify' | 'delete' | 'move' | 'restore'
    path           TEXT NOT NULL,          -- 操作後的路徑
    old_path       TEXT,                   -- move 時的原路徑
    rev            BIGINT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, seq)
) PARTITION BY HASH (ns_id);

-- 每用戶去重：同一 hash 在不同用戶下各有一列
CREATE TABLE blocks (
    user_id        BIGINT NOT NULL,        -- 擁有者（上傳者）
    hash           BYTEA NOT NULL,         -- SHA-256
    size           INT NOT NULL,
    stored_size    INT NOT NULL,           -- 壓縮後
    refcount       BIGINT NOT NULL DEFAULT 0,
    state          TEXT NOT NULL,          -- 'pending' | 'committed' | 'gc_candidate'
    zero_since     TIMESTAMPTZ,            -- 沒有被引用的起始時間：pending 為建立時間，gc_candidate 為 refcount 歸零時間（§10.3）
    PRIMARY KEY (user_id, hash)
);
```

### 5.3 設計說明

- **`file_id` 與路徑分離**：改名 / 移動只更新 `path`，不重傳內容，且版本歷史跟著檔案走。
- **`rev` 直接使用 journal seq**：天然單調遞增、在 namespace 內唯一，省一個序號產生器。
- **journal seq 的產生**：在同一個 transaction 內 `UPDATE namespaces SET next_seq = next_seq + 1 ... RETURNING`，以行鎖保證單一 namespace 內的序列化。同一 namespace 的寫入因此是串行的——對個人 namespace 完全足夠；超大分享 namespace 是已知限制（見 §14）。
- **路徑格式**：以 `/` 開頭、不以 `/` 結尾，root 以 `/` 表示但本身沒有 `files` 列。`path` 為 NFC；`path_lower` = `strings.ToLower(NFC(path))`。不接受空的路徑元件、`.`、`..`、NUL；單一元件 ≤ 255 bytes，整條路徑 ≤ 4096 bytes。
- **父資料夾必須存在**：新增檔案 / 資料夾 / 移動目標的父路徑必須是 root 或存在中的資料夾，伺服器不自動建立祖先。
- **資料夾的 `latest_rev`** 是最後一次建立 / 移動它的 journal seq，資料夾沒有 `file_revisions`。**檔案移動**會新增一個沿用原 blocklist 的 revision（rev = 該次 seq，refcount 隨之 +1），讓 `latest_rev` 永遠指向一筆 revision，`parent_rev` 也能擋住並行的移動。移動資料夾時子孫只改路徑，不改 rev。
- **配額**：`used_bytes` 計算 namespace owner 所有存在中檔案最新版本的大小（新增 +size、修改 +新−舊、刪除 −size）；歷史版本暫不計入。
- **分區**：三張大表以 `ns_id` hash 分區（初期 64 個分區），同一 namespace 的資料落在同一分區，查詢永遠帶 `ns_id`。正式環境使用 Cloud SQL，不支援 Citus；超過單一實例容量時，改用 AlloyDB 或在應用層依 `ns_id` 分片（見 §12.5）。所有查詢都帶 `ns_id`，正是為了保留分片的空間。
- **Journal 保留與 `journal_floor`（M5a）**：版本清理（§6.7）會刪掉舊 revision，引用它們的舊 journal 項目就拿不到內容（blocklist 為空）。因此每個 namespace 記一個 `journal_floor`：清理刪除某個 revision 時，floor 提高到「取代它的那個 revision 的 rev」；清空回收站刪除某個項目時，提高到它的 `deleted_seq`。`ListChanges` 收到 `cursor < journal_floor` 就回 `reset = true`，客戶端做一次 full resync（以三棵樹比對，不會誤刪本地修改，R6）。
  - 為什麼 floor 之後的 journal 一定只引用還在的 revision：journal 項目引用的 rev 一律是寫入當下該檔案的 `latest_rev`（新增、修改、還原是新的 rev；移動資料夾的子孫、分享時的 `add` 是當下的最新版），所以 seq 大於「取代者 rev」的項目不會再引用被取代的版本；被清掉的回收站項目在 `deleted_seq` 之後沒有任何項目。
  - 只有離線超過 30 天（沒拉到 30 天前就已存在的變更）的客戶端會碰到 floor。新客戶端本來就從 full resync 開始。
  - journal 列本身目前不刪除（每列很小）；之後要壓實時，`seq < journal_floor` 的列可以直接刪掉，不影響任何客戶端。

---

## 6. 同步協議

### 6.1 核心概念：Cursor + 拉取

```mermaid
sequenceDiagram
    participant A as 裝置 A
    participant M as Metadata Service
    participant R as Redis Pub/Sub
    participant N as Notification Service
    participant B as 裝置 B

    B->>N: WebSocket 訂閱 (ns_ids)
    A->>M: CommitFile(...)
    M->>M: 寫入 files / revisions / journal (seq=1042)
    M->>R: PUBLISH ns:17 {seq:1042}
    R->>N: 訊息
    N->>B: {ns:17, latest_seq:1042}
    B->>M: ListChanges(ns=17, cursor=1037)
    M-->>B: 變更 1038..1042, new_cursor=1042
```

- 客戶端為每個 namespace 保存 cursor（已處理到的 journal seq）。
- 通知只帶「該 namespace 最新 seq」，**不帶變更內容**。客戶端若發現 `latest_seq > cursor` 才去拉。
- 通知遺失、重複、亂序都沒關係：拉取 journal 是冪等的。
- WebSocket 斷線時，客戶端退回每 60 秒輪詢 `ListChanges`；重連後立即拉一次補齊。
- **Redis 頻道**：每個 namespace 一個頻道 `dbx:ns:{ns_id}`，內容是該次寫入 transaction 的最後一個 seq（十進位字串）。Metadata Service 在 transaction **commit 之後**發布；發布失敗只記日誌，不影響寫入結果（通知只是提示）。
- **Notification Service**：每個實例只 `SUBSCRIBE` 目前有本地訂閱者的 namespace 頻道（第一個訂閱者出現時訂閱，最後一個離開時取消）。客戶端訂閱時，伺服器檢查其對該 namespace 的讀取權限，並**立即回送一次該 namespace 目前的 latest_seq**，補上「連線建立前」的空窗。
- **WebSocket 驗證**：升級請求帶 `Authorization: Bearer <access_token>`（與 gRPC 相同的 JWT）。access token 到期時伺服器以 close code `4001` 關閉連線，客戶端換新 token 後重連。裝置被撤銷時（§9.1），notify 立即以 close code `4003` 關閉該裝置的連線，之後的重連因 refresh 失敗而無法成功。Web 前端無法設定 header，改以 `Sec-WebSocket-Protocol` 帶 token（M5b，§6.6、§7.9）。
- **活性**：伺服器每 30 秒送 `{"type":"ping"}`；客戶端 75 秒內沒收到任何訊息就視為斷線並重連（指數退避 1s → 60s）。SIGTERM 時伺服器先送 `{"type":"reconnect"}`，再以 close code `1001`（going away）關閉所有連線；客戶端隨機延遲 0–10 秒後重連到其他實例（§12.2）。

### 6.2 上傳流程

```mermaid
sequenceDiagram
    participant C as 客戶端
    participant M as Metadata Service
    participant BS as Block Service
    participant S as 物件儲存

    C->>C: FastCDC 分塊、計算 hash
    C->>M: CommitFile(ns, path, parent_rev, blocks[hash,size], size)
    M->>BS: 查詢該用戶的 block 中，blocklist 缺少哪些（表中沒有的再 Stat 物件確認）
    M-->>C: NEED_BLOCKS {missing:[h3,h7], upload_urls:[...]}
    par 並行上傳
        C->>S: PUT h3 (presigned URL)
        C->>S: PUT h7 (presigned URL)
    end
    C->>M: CommitFile(同樣參數)
    M->>BS: 確認 block 皆存在
    M->>M: Transaction: 檢查 parent_rev → 寫 revision + journal → refcount++
    M-->>C: OK {rev: 1042}
```

- **兩階段 commit 是冪等的**：第二次 commit 參數與第一次完全相同；若 block 仍缺，伺服器會再次回傳 `NEED_BLOCKS`。
- presigned 請求（URL 加上必須原樣送出的 header，§12.2）綁定該 block 的 hash 與 Content-Length，有效期 15 分鐘。一次最多回 1,000 個上傳 URL；客戶端傳完後再 commit，伺服器回下一批，直到不缺為止（URL 過期也是重新 commit 取得新的）。
- 每個 block 必須帶大小（簽 Content-Length 用），伺服器檢查 1 B ≤ size ≤ 16 MB 且總和等於檔案大小。空檔案的 blocklist 為空。
- `content_hash` = SHA-256(依序串接的 block hash)。
- 大檔案的 block 可分批 commit：客戶端先上傳所有 block，最後一次 commit；中途斷線，已上傳的 block 仍在（狀態 `pending`），續傳時伺服器只回剩下缺的。

### 6.3 下載流程

1. 由 `ListChanges` 取得變更項目（含 rev 與 blocklist）。
2. 比對本地 block 快取（同一用戶其他檔案中可能已有相同 block，可直接從本地檔案讀取對應範圍）。
3. 對缺少的 block 呼叫 `GetBlockURLs` 取得 presigned GET URL，並行下載並驗證 hash。
4. 寫入同步資料夾內的隱藏暫存目錄 `.sync-tmp/`（與目標在同一檔案系統）。
5. 寫入前再次確認本地目標檔案未在下載期間被修改（比對 Indexer 記錄的 size + mtime + inode）；若被改，轉為衝突處理。
6. **原子 rename** 到目標路徑，更新本地 synced tree。

### 6.4 衝突處理

採**樂觀並行控制**：`CommitFile` 必須帶 `parent_rev`（客戶端修改時所基於的版本）。

| 情境 | 伺服器行為 | 客戶端行為 |
|------|------------|------------|
| `parent_rev == latest_rev` | 接受 | 完成 |
| `parent_rev != latest_rev`（他人已修改） | 回 `CONFLICT {latest_rev}` | 先下載伺服器版本到原路徑，把本地版本以衝突副本名稱重新提交為新檔案 |
| 兩邊內容 hash 相同 | 接受（視為無變更，不產生新 rev） | 完成 |
| 新檔案（無 `file_id`）但路徑上已有內容相同的檔案 | 回 OK 與既有的 `file_id` / rev（讓重送冪等） | 完成 |
| 本地修改 vs 遠端刪除 | 回 `CONFLICT {deleted}` | 修改勝出：以新檔案重新上傳到原路徑 |
| 本地刪除 vs 遠端修改 | 回 `CONFLICT` | 修改勝出：放棄刪除，下載遠端版本 |
| 本地刪資料夾 vs 遠端在資料夾內修改 / 新增（客戶端還沒看到） | `DeleteFile` 帶客戶端的 `cursor`，子樹中有 `latest_rev > cursor` 的項目 → `CONFLICT`（M3） | 下一輪拉到變更後重新規劃：資料夾保留，被修改的項目留下 |
| 兩邊都新增同路徑 | 唯一索引衝突 → `CONFLICT` | 後到者成為衝突副本 |
| 兩邊改名到同一路徑 | 同上 | 後到者改名為衝突副本 |

**衝突副本命名**：`報告 (小明的 MacBook 的衝突副本 2026-11-30).docx`

原則：**系統永遠不自動丟棄任何一方的內容**，由使用者自行合併。

### 6.5 改名、移動與資料夾

- 改名 / 移動：`MoveFile(ns, file_id, parent_rev, new_path)`，journal 寫一筆 `move`，不涉及 block。
- 移動資料夾：伺服器在單一 transaction 內更新所有子孫的 `path`，每個子孫各寫一筆 journal（保持客戶端處理邏輯簡單）。超大資料夾（> 10 萬項）改為非同步任務並鎖定該子樹。
- 跨 namespace 移動（例如從個人資料夾拖進分享資料夾）：實作為「目標 namespace 新增 + 來源 namespace 刪除」，由同一用戶操作時 block 透過去重不需重傳。
- 客戶端偵測改名：本地 watcher 看到「刪除 A + 新增 B」且 B 的 inode（Windows 為 file ID）與 A 相同，或 content hash 相同且在短時間內發生，則判定為移動。

### 6.6 API 定義

客戶端使用 **gRPC**（HTTP/2、protobuf、雙向串流）；Web 前端使用 **REST/JSON**（由 api 內的 grpc-gateway 轉換，路徑與 JSON 格式見 §7.9）。

實際定義以 `proto/dbx/v1/*.proto` 為準，以下為摘要。路徑一律 NFC、以 `/` 開頭；錯誤以 gRPC status 回報（`InvalidArgument`、`NotFound`、`PermissionDenied`、`FailedPrecondition`、`Unauthenticated`），只有同步流程要處理的結果（`NEED_BLOCKS`、`CONFLICT`、`QUOTA_EXCEEDED`）放在回應的 status 欄位。

```protobuf
service AuthService {   // 不需 access token
  rpc Register(RegisterRequest) returns (RegisterResponse);  // email + password → user_id
  rpc Login(LoginRequest)       returns (TokenResponse);     // email + password + 裝置名稱 / 平台 → 建立 device
  rpc Refresh(RefreshRequest)   returns (TokenResponse);     // 輪換 refresh token
  rpc StartDeviceAuth(StartDeviceAuthRequest) returns (StartDeviceAuthResponse); // M5c，§9.2：裝置名稱 / 平台 → device_code + user_code
  rpc PollDeviceAuth(PollDeviceAuthRequest)   returns (PollDeviceAuthResponse);  // M5c：核准後回 TokenResponse
}
message StartDeviceAuthResponse {
  string device_code = 1;               // 秘密，只有客戶端知道
  string user_code   = 2;               // 給人輸入，如 BCDF-GHJK
  string verification_uri = 3;          // <DBX_WEB_URL>/device
  string verification_uri_complete = 4; // 帶 ?code=
  int32  expires_in = 5;                // 秒（600）
  int32  interval   = 6;                // 最短輪詢間隔（秒，5）
}
message PollDeviceAuthResponse {
  enum Status { PENDING = 0; SLOW_DOWN = 1; APPROVED = 2; }
  Status status = 1;
  TokenResponse token = 2;              // APPROVED 時
}                                       // 被拒絕 → PermissionDenied；過期、不存在或已換發過 → NotFound
message TokenResponse {
  string access_token  = 1;  // JWT (HS256)，15 分鐘
  string refresh_token = 2;  // 不透明隨機字串，90 天
  int64  access_expires_unix = 3;
  int64  user_id    = 4;
  int64  root_ns_id = 5;
  string device_id  = 6;
}

service MetadataService {   // 其餘服務都要 `authorization: Bearer <access_token>`
  rpc ListChanges(ListChangesRequest) returns (ListChangesResponse);   // M2
  rpc GetLatestCursor(GetLatestCursorRequest) returns (GetLatestCursorResponse); // M2：namespace 目前最後的 seq
  rpc ListFolder(ListFolderRequest)   returns (stream FileEntry);      // 首次同步 / full resync
  rpc CommitFile(CommitFileRequest)   returns (CommitFileResponse);
  rpc CreateFolder(CreateFolderRequest) returns (CreateFolderResponse); // 已存在同名資料夾時冪等回傳
  rpc MoveFile(MoveFileRequest)       returns (MoveFileResponse);
  rpc DeleteFile(DeleteFileRequest)   returns (DeleteFileResponse);    // 資料夾會連同子孫一起刪；可帶 cursor（§6.4）
  rpc ListRevisions(ListRevisionsRequest) returns (ListRevisionsResponse);       // M3，§6.7
  rpc RestoreRevision(RestoreRevisionRequest) returns (RestoreRevisionResponse); // M3：還原舊版本 / 從回收站救回
  rpc ListDeleted(ListDeletedRequest) returns (ListDeletedResponse);             // M3：回收站
}

service SharingService {   // M4，§8.1
  rpc ShareFolder(ShareFolderRequest) returns (ShareFolderResponse);       // root 中的資料夾 → shared namespace + 掛載點
  rpc ListNamespaces(ListNamespacesRequest) returns (ListNamespacesResponse); // 自己所屬的 namespace、角色、掛載點
  rpc ListMembers(ListMembersRequest) returns (ListMembersResponse);
  rpc SetMember(SetMemberRequest) returns (SetMemberResponse);             // owner：邀請新成員（M5c，對方接受才掛載）或改角色
  rpc RemoveMember(RemoveMemberRequest) returns (RemoveMemberResponse);    // owner 移除他人；email 空白 = 自己離開
  rpc Mount(MountRequest) returns (MountResponse);                         // 重新掛載
  rpc Unshare(UnshareRequest) returns (UnshareResponse);                   // M5a，owner：取消分享，內容搬回自己的 root（§8.1）
  rpc ListInvites(ListInvitesRequest) returns (ListInvitesResponse);       // M5c：自己收到的待處理邀請
  rpc AcceptInvite(AcceptInviteRequest) returns (MountResponse);           // M5c：成為成員並掛載（path 同 Mount）
  rpc DeclineInvite(DeclineInviteRequest) returns (DeclineInviteResponse); // M5c
}
message ShareFolderRequest  { string path = 1; }                           // 自己 root namespace 中的路徑
message ShareFolderResponse { int64 ns_id = 1; string mount_file_id = 2; int32 moved = 3; }
message NamespaceInfo {
  int64 ns_id = 1; string kind = 2; string name = 3; string role = 4;
  int64 owner_user_id = 5; string owner_email = 6;
  string mount_path = 7; string mount_file_id = 8;   // 空 = 沒有掛載（root namespace 也是空）
}
message ListNamespacesResponse { repeated NamespaceInfo namespaces = 1; }
message ListMembersRequest  { int64 ns_id = 1; }
message ListMembersResponse { repeated Member members = 1; }
message Member { int64 user_id = 1; string email = 2; string role = 3; bool pending = 4; } // pending：邀請中（M5c）
message SetMemberRequest  { int64 ns_id = 1; string email = 2; string role = 3; }  // role: editor | viewer
message SetMemberResponse { int64 user_id = 1; bool added = 2; string mount_path = 3; bool invited = 4; } // M5c：added 一律 false，新成員改為 invited
message RemoveMemberRequest  { int64 ns_id = 1; string email = 2; }
message MountRequest  { int64 ns_id = 1; string path = 2; }               // path 空 = /<name>（自動避開已佔用的名稱）
message MountResponse { string file_id = 1; string path = 2; }
message UnshareRequest  { int64 ns_id = 1; }
message UnshareResponse { string path = 1; string file_id = 2; int32 moved = 3; int32 members_removed = 4; } // path / file_id：內容在 owner root 中的資料夾
message Invite { int64 ns_id = 1; string name = 2; string role = 3; string owner_email = 4; int64 created_unix_ms = 5; }
message ListInvitesResponse  { repeated Invite invites = 1; }
message AcceptInviteRequest  { int64 ns_id = 1; string path = 2; }
message DeclineInviteRequest { int64 ns_id = 1; }

service AccountService {   // M5a，§9.1
  rpc GetAccount(GetAccountRequest) returns (Account);                     // email、配額、用量
  rpc ListDevices(ListDevicesRequest) returns (ListDevicesResponse);       // 自己的裝置（含已撤銷的），current 標出呼叫者
  rpc RevokeDevice(RevokeDeviceRequest) returns (RevokeDeviceResponse);    // 撤銷自己的某台裝置；撤銷呼叫者自己 = 登出
  rpc GetDeviceAuth(GetDeviceAuthRequest) returns (DeviceAuthInfo);        // M5c，§9.2：user_code → 要求授權的裝置名稱 / 平台
  rpc ApproveDeviceAuth(ApproveDeviceAuthRequest) returns (ApproveDeviceAuthResponse); // M5c：approve = true 核准，false 拒絕
}
message DeviceAuthInfo { string device_name = 1; string platform = 2; int64 created_unix_ms = 3; int64 expires_unix_ms = 4; }
message ApproveDeviceAuthRequest { string user_code = 1; bool approve = 2; }
message Account { int64 user_id = 1; string email = 2; int64 root_ns_id = 3; int64 quota_bytes = 4; int64 used_bytes = 5; int64 created_unix_ms = 6; }
message Device {
  string device_id = 1; string name = 2; string platform = 3;
  int64 created_unix_ms = 4; int64 last_seen_unix_ms = 5; int64 revoked_unix_ms = 6;  // 0 = 未撤銷
  bool current = 7;
}
message RevokeDeviceRequest { string device_id = 1; }

service BlockService {
  // 下載用 presigned URL。必須指定 (ns_id, file_id, rev)，伺服器確認呼叫者可讀該
  // namespace、且這些 hash 都在該 revision 的 blocklist 中，再以 block_owner_id 簽 URL。
  rpc GetBlockURLs(GetBlockURLsRequest) returns (GetBlockURLsResponse);
}

message BlockRef { bytes hash = 1; int64 size = 2; }

message ListFolderRequest { int64 ns_id = 1; string path = 2; bool recursive = 3; }
message FileEntry {
  string file_id = 1; string path = 2; bool is_dir = 3; int64 rev = 4;
  int64  size = 5; repeated BlockRef blocks = 6; bytes content_hash = 7;
  int64  client_mtime_unix_ms = 8;
  int64  mount_ns_id = 9;  // M4：掛載點（is_dir = true），被掛載的 namespace
}

message ListChangesRequest {
  int64  ns_id  = 1;
  int64  cursor = 2;
  int32  limit  = 3;   // 預設 1000
}
message ListChangesResponse {
  repeated Change changes = 1;
  int64  new_cursor = 2;
  bool   has_more   = 3;
  bool   reset      = 4;   // cursor 低於 journal_floor（§5.3）或超過最新 seq，需 full resync
}
message Change {           // 該 seq 之後此 file_id 的完整狀態，客戶端直接 upsert / 刪除
  string file_id  = 1;
  string op       = 2;     // add | modify | delete | move | restore
  string path     = 3;
  string old_path = 4;
  int64  rev      = 5;     // delete 為 0
  int64  size     = 6;
  repeated BlockRef blocks = 7;
  bool   is_dir   = 8;
  int64  seq      = 9;
  bytes  content_hash = 10;
  int64  client_mtime_unix_ms = 11;
  int64  mount_ns_id = 12; // M4：掛載點
}
message GetLatestCursorRequest  { int64 ns_id = 1; }
message GetLatestCursorResponse { int64 cursor = 1; }

message CommitFileRequest {
  int64  ns_id      = 1;
  string path       = 2;
  string file_id    = 3;   // 新檔案為空；有值時 path 必須等於該檔案目前路徑，否則 CONFLICT
  int64  parent_rev = 4;   // 新檔案為 0
  int64  size       = 5;
  repeated BlockRef blocks = 6;
  int64  client_mtime_unix_ms = 7;
}
message CommitFileResponse {
  enum Status { OK = 0; NEED_BLOCKS = 1; CONFLICT = 2; QUOTA_EXCEEDED = 3; }
  Status status = 1;
  int64  rev    = 2;
  string file_id = 3;
  repeated BlockTransfer need = 4; // hash + presigned PUT（method、URL、必須原樣送出的 header），每次最多 1,000 個
  int64  latest_rev = 5;           // CONFLICT 時回傳（0 表示已被刪除）
}
message BlockTransfer { bytes hash = 1; string method = 2; string url = 3; map<string, string> headers = 4; }

// M3：版本歷史與回收站（§6.7）
message ListRevisionsRequest { int64 ns_id = 1; string file_id = 2; string path = 3; int32 limit = 4; } // file_id，或存在中檔案的 path
message ListRevisionsResponse {
  string file_id = 1; string path = 2; bool deleted = 3; int64 latest_rev = 4;
  repeated Revision revisions = 5;      // 由新到舊
}
message Revision {
  int64 rev = 1; string op = 2;         // 產生此版本的 journal op：add | modify | move | restore
  int64 size = 3; bytes content_hash = 4; int64 client_mtime_unix_ms = 5;
  int64 created_unix_ms = 6; string device_name = 7;
}
message RestoreRevisionRequest {
  int64 ns_id = 1; string file_id = 2;
  int64 rev = 3;          // 要還原的版本；0 = 最後一版（從回收站救回時常用）；資料夾忽略
  int64 parent_rev = 4;   // 必須等於目前 latest_rev（刪除不改 latest_rev）
  string path = 5;        // 只用於已刪除的項目：還原到這裡（預設原路徑）
}
message RestoreRevisionResponse {
  enum Status { OK = 0; CONFLICT = 1; QUOTA_EXCEEDED = 2; }
  Status status = 1; int64 rev = 2; string path = 3;
  int32 restored = 4;     // 還原的項目數（資料夾含子孫）
  int64 latest_rev = 5;   // CONFLICT 時
}
message ListDeletedRequest  { int64 ns_id = 1; string path = 2; int32 limit = 3; }  // path 下的回收站，預設 "/"
message ListDeletedResponse { repeated DeletedEntry entries = 1; }                  // 由新到舊
message DeletedEntry {
  string file_id = 1; string path = 2; bool is_dir = 3; int64 size = 4;
  int64 latest_rev = 5; int64 deleted_unix_ms = 6;
  int32 entries = 7;      // 同一次刪除的項目數（資料夾含子孫）
}
```

**首次同步 / full resync**：先 `GetLatestCursor` 取得 c0，再 `ListFolder("/", recursive)` 建立 Remote tree，然後從 c0 起拉 `ListChanges`。列舉期間發生的變更會被重放一次；因為每筆 Change 都帶該檔案的完整狀態且依 seq 順序套用，重放後的結果與伺服器一致。

**通知通道**（WebSocket，JSON，`GET /v1/notify`，見 §6.1）：

```json
// 客戶端 → 伺服器
{"type": "subscribe", "ns_ids": [17, 203]}
// 伺服器 → 客戶端
{"type": "changed", "ns_id": 17, "latest_seq": 1042}
{"type": "error", "ns_id": 99, "error": "no access to namespace"}
{"type": "ping"}
{"type": "reconnect"}   // 伺服器即將關閉
```

close code：`4001` access token 到期（換新 token 後重連）、`4003` 裝置已被撤銷（M5a）、`1001` 伺服器關閉、`1013` Redis 不可用（客戶端改為輪詢）。

認證：桌面客戶端用 `Authorization: Bearer <access_token>` header；瀏覽器不能自訂 WebSocket header，改用 subprotocol `Sec-WebSocket-Protocol: dbx.v1, bearer.<access_token>`，伺服器回應選擇 `dbx.v1`。瀏覽器的連線另檢查 `Origin` 必須符合 `DBX_WEB_ORIGINS`（M5b，§7.9）。

### 6.7 版本歷史與回收站（M3）

刪除與修改都不會真的丟掉內容：`file_revisions` 保留每一個版本，刪除只把 `files` 標成 `is_deleted`。版本歷史與回收站都建立在這兩點上。

- **`ListRevisions`**：列出一個檔案（含已刪除的）的所有版本，由新到舊；每筆附上產生它的 journal op。移動也會產生 revision（§5.3），內容與前一版相同、op 為 `move`。
- **`RestoreRevision`**（所有還原都走這支，必帶 `parent_rev` = 目前 `latest_rev`，不符回 `CONFLICT`）：
  - **存在中的檔案**：新增一筆沿用舊版 blocklist 與 `block_owner_id` 的 revision（§4.2），journal op `restore`，block refcount +1。要還原的版本內容與目前相同時不產生新版本（冪等）。`path` 必須為空或等於目前路徑。
  - **已刪除的檔案**（從回收站救回）：`file_id` 不變，以新 revision（op `restore`）復活到 `path`（預設原路徑）。路徑上已有其他存在中的項目 → `CONFLICT`，客戶端可改指定 `path`。缺少的祖先資料夾：同路徑有已刪除的資料夾就一併救回（op `restore`，只救資料夾本身），否則新建（op `add`）。
  - **已刪除的資料夾**：救回資料夾本身，以及**同一次刪除**（相同 `deleted_seq`）中仍在回收站的所有子孫，子孫路徑跟著資料夾的新位置改寫；每個項目各寫一筆 journal `restore`。先前單獨救回過的子孫不受影響。
  - 救回的檔案計入配額，超過回 `QUOTA_EXCEEDED`。
- **`deleted_seq`**：`DeleteFile` 先刪子孫（深者先）再刪最上層，最上層那筆 journal 的 seq 就是整批的 `deleted_seq`，同一次刪除的所有列都記這個值。「最上層」= `journal(ns_id, deleted_seq).file_id` 等於自己。
- **`ListDeleted`**（回收站）：列出 path 底下 **30 天內**刪除、目前仍是刪除狀態的項目，只列每次刪除的最上層（刪資料夾只列資料夾，附上整批項目數），由新到舊。指定一個已刪除資料夾的路徑時，列出它當時的內容（用來單獨救回資料夾裡的某個檔案）。超過 30 天的項目不再列出，也不能還原（`FailedPrecondition`）。
- **保留期（M5a 由 worker 執行，§10.3）**：
  - **回收站**：刪除超過 30 天的項目連同它所有的 revision 永久刪除（`files` 列與 `file_revisions` 列）。30 天的界線與 `ListDeleted` / `RestoreRevision` 相同，所以 worker 只會刪掉已經無法還原的東西。
  - **歷史版本**：一個版本**被下一個版本取代超過 30 天**就刪除（不是「建立超過 30 天」：一個存在很久、昨天才被改掉的版本仍可還原 30 天）。每個檔案的最新版本（`latest_rev`）永遠保留，已刪除檔案的最新版本保留到它離開回收站為止。
  - 刪除 revision 時，它引用的 block（以 `block_owner_id` 為範圍，每個 revision 的不同 hash 各算一次）refcount −1，歸零的轉為 `gc_candidate`。配額不變（歷史版本不計入配額，§5.3）。
  - 同時提高 namespace 的 `journal_floor`（§5.3）。
  - worker 逐一處理 namespace，每批在持有該 namespace 列鎖的 transaction 內進行，因此與 `RestoreRevision`（也鎖 namespace）互斥：還原拿到的版本不會在中途被刪。
- 客戶端透過 journal 收到 `restore`，與 `add` / `modify` 一樣套用（下載內容、建資料夾），同步引擎不需要特別處理。
- 客戶端指令：`client history PATH`、`client restore PATH REV`、`client trash [PATH]`、`client undelete PATH [--to PATH]`（救回該路徑最近一次刪除的項目）。

---

## 7. 客戶端設計

### 7.1 模組

```mermaid
flowchart TB
    FS[(本地檔案系統)] --> W[Watcher<br/>fsnotify + 定期掃描]
    W -->|路徑事件, debounce 500ms| IX[Indexer<br/>計算 hash/分塊]
    IX --> DB[(SQLite<br/>Local / Remote / Synced tree)]
    RS[Remote Sync<br/>ListChanges + 通知] --> DB
    DB --> PL[Planner<br/>三方比對]
    PL --> Q[操作佇列]
    Q --> EX[Executor<br/>上傳/下載/移動/刪除]
    EX --> FS
    EX --> API[(伺服器)]
    EX --> DB
```

### 7.2 三棵樹模型（正確性的核心）

客戶端在 SQLite 中維護三棵樹：

| 樹 | 意義 | 來源 |
|----|------|------|
| **Local tree** | 本地檔案系統現在的樣子 | Watcher + Indexer |
| **Remote tree** | 伺服器現在的樣子 | ListChanges |
| **Synced tree** | 上次兩邊一致時的樣子（共同祖先） | 每次同步成功後更新 |

Planner 對每個 `file_id`（或路徑）做三方比對：

| Local vs Synced | Remote vs Synced | 動作 |
|-----------------|------------------|------|
| 相同 | 相同 | 無 |
| 改變 | 相同 | 上傳 |
| 相同 | 改變 | 下載 |
| 改變 | 改變（結果相同） | 只更新 Synced tree |
| 改變 | 改變（結果不同） | 衝突處理（§6.4） |

沒有 Synced tree 就無法區分「本地新增了檔案」與「遠端刪除了檔案」，這也是很多簡易同步工具會誤刪資料的原因。

**Planner 的其他規則**：
- 操作依賴排序：建立父資料夾先於子項；刪除子項先於父資料夾；移動先於內容修改。
- 大量刪除保護：單次同步若要刪除超過 1,000 個檔案或 25% 的檔案，暫停並請使用者確認（防止誤刪或掛載點消失被誤判為全刪）。
- 同步根目錄消失（例如外接硬碟拔除）時，停止同步而非把所有檔案視為刪除。

### 7.3 檔案監看

- **fsnotify**（Linux inotify / macOS FSEvents / Windows ReadDirectoryChangesW）作為主要事件來源。
- **定期全掃描**（每 10 分鐘、系統喚醒、inotify 佇列溢位時）作為兜底，比對 size + mtime + inode，有差異才重算 hash。
- 事件 debounce 500 ms，並等待檔案「穩定」（連續兩次檢查 size/mtime 不變）才上傳，避免上傳寫到一半的檔案。
- Linux inotify watch 數量上限：啟動時檢查 `max_user_watches`，不足時提示使用者。

### 7.4 平台細節

| 問題 | 處理 |
|------|------|
| 大小寫不敏感檔案系統（Windows、macOS 預設） | 伺服器以 `path_lower` 做唯一性；客戶端在大小寫敏感的 Linux 上若遇到只差大小寫的兩個檔案，後者改名為衝突副本 |
| Unicode 正規化 | 所有路徑統一 **NFC**；macOS 回傳的 NFD 路徑在進入 Indexer 前轉換 |
| 非法檔名 | Windows 保留字（`CON`、`NUL`…）及 `< > : " \| ? *`：伺服器接受，Windows 客戶端不下載並在 UI 提示 |
| 路徑長度 | Windows 使用 `\\?\` 長路徑前綴 |
| Symlink | 不跟隨，不同步（記錄警告） |
| 檔案被鎖（Windows Office 開啟中） | 下載時目標被鎖則延後重試；上傳以共享讀模式開啟 |
| 權限 / 擴充屬性 | MVP 只同步可執行位元（Unix） |

### 7.5 忽略規則

- 內建忽略：`.DS_Store`、`Thumbs.db`、`desktop.ini`、`~$*`（Office 暫存）、`*.tmp`、`.sync-tmp/`。它們被視為垃圾：不同步，資料夾被刪時一併清掉。
- 使用者可在任一資料夾放 `.syncignore`（gitignore 語法，M3 實作於 `internal/syncignore`），規則作用於該資料夾以下：
  - 支援 `#` 註解、`!` 反向、`\` 跳脫、開頭或中間有 `/` 即錨定在該資料夾、結尾 `/` 只配資料夾、`*`、`?`、`[...]`、`**`。後面的規則優先；深層資料夾的 `.syncignore` 優先於上層。
  - 與 git 相同，被忽略的資料夾不會往下看，裡面的項目無法再用 `!` 加回。
  - **比對不分大小寫**：伺服器以 `path_lower` 判斷唯一性，規則在每個平台都要得到相同結果。
  - `.syncignore` 本身永遠同步、不能被忽略。規則以**本地磁碟上**的 `.syncignore` 為準，從伺服器下載下來之後才生效。
- 被忽略的路徑在三棵樹中都「凍結」，同步引擎不碰它（M3 完成標準：不上傳、不被刪除）：
  - 本地被忽略的項目不上傳；伺服器上符合規則、本裝置沒同步過的項目不下載。
  - 已同步的項目（以 Synced 路徑判斷）後來變成被忽略：兩邊都保持原狀，不上傳、不下載、不刪除。遠端已刪除時只忘記它的 Synced 紀錄，本地檔案留著。
  - 遠端把已同步的項目改名成被忽略的名稱：本地跟著改名，之後凍結。
  - 資料夾刪除（§7.8）：本地資料夾裡被忽略的內容算「要保留」，所以遠端刪掉資料夾時本地資料夾保留、在伺服器重建；本地刪資料夾時，伺服器上被本裝置忽略的子孫也算「要保留」，資料夾在本地重建。本地刪除資料夾時只清除內建垃圾檔，絕不刪除被 `.syncignore` 忽略的檔案（它們從未上傳，刪了就真的沒了）。

### 7.6 傳輸

- 預設並行 4 個上傳、8 個下載，可調整。
- 失敗重試採指數退避（1s → 2s → … 上限 5 分鐘，加隨機抖動）。
- **頻寬限速（M5c）**：token bucket（`golang.org/x/time/rate`），上傳與下載各一個，整個 daemon（所有 namespace 的引擎）共用。限速套在 block 傳輸的 HTTP transport 上：上傳限制 request body 的讀取、下載限制 response body 的讀取（每次最多讀一個 burst，64 KiB）；gRPC 的 metadata 呼叫不限速。設定用 `client limits [--up RATE] [--down RATE]`（如 `5MB`、`500KB`，`0` = 不限），存在 root `state.db` 的 `meta`（`up_limit` / `down_limit`，bytes/s），並更新 `control_seq`，執行中的 daemon 2 秒內套用，進行中的傳輸也立即變速。有限速時同一個檔案的平行 block 數降為約「每 4 MB/s 一條」（至少 1）：限速下平行只會平分頻寬，每個 block 都更晚完成，中斷時損失的半途 block 也更多。原規劃的「自動」模式（偵測到使用者其他流量時降速）延後：跨平台偵測他人流量不可靠。
- **續傳（M5c）**：原規劃的「傳輸佇列持久化」改為只持久化**下載到一半的檔案**。理由：daemon 每輪都從三棵樹重新規劃（§7.8），另存一份動作佇列會與規劃重複，還可能執行過時的動作；上傳本來就能續傳——伺服器的 `NEED_BLOCKS` 只要求還沒有的 block，重啟後重新 commit 只會補傳缺的。
  - 有兩個以上 block 的檔案下載到 `.sync-tmp/dl-<file_id>.part`（名稱固定），已寫入並驗過 hash 的 block 記在該 namespace 狀態檔的 `partial_downloads`（file_id → rev、檔名、已完成的 block hash），最多每秒寫一次。
  - 下一次下載同一個 `(file_id, rev)`（下一輪或 daemon 重啟後）時，先**重讀並驗 hash** 記錄中已完成的 block（防止斷電時沒寫進磁碟的資料被當成完成），只下載其餘的。`rev` 不同就丟掉舊的部分檔重新開始。
  - rename 成功、或該版本已不存在（`NotFound` / `PermissionDenied`）時刪除紀錄與部分檔。`Prepare` 清掉 `.sync-tmp` 中沒有紀錄的檔案，以及超過 7 天的紀錄。

### 7.7 選擇性同步

被排除的資料夾仍存在於 Remote tree 中（標記 `excluded`），Planner 對其子項不產生下載動作；若本地出現同名資料夾，改名為衝突副本以避免意外合併。

M3 實作：

- 指令：`client exclude REMOTE_DIR`、`client include REMOTE_DIR`、`client excluded`（列出）。排除清單存在 state.db 的 `excluded` 表（file_id、設定時的路徑），以 **file_id** 記錄，遠端改名或移動時排除範圍跟著走。只能排除伺服器上存在的資料夾。
- **排除範圍**：每個排除資料夾在 Remote tree 與 Synced tree 中的路徑（兩者可能因改名而不同）以及它們底下的一切。Remote 已沒有該資料夾（被刪了）時以設定時的路徑為準。
- Planner 規則（排除範圍內的項目不走一般的三方比對）：
  - 遠端新增在範圍內 → 不下載、不建資料夾。伺服器上的項目**永遠不會**因排除而被刪除或移動。
  - 已同步、Synced 或 Remote 路徑在範圍內的項目（「移出本機」）：本地不存在 → 忘記 Synced；本地內容與 Synced 相同 → 刪除本地副本並忘記 Synced（`delete-local`，不送伺服器，不計入大量刪除保護）；資料夾等底下全部清空後才 `rmdir`；本地內容有改變 → 只忘記 Synced，本地檔案成為未同步的本地資料（見下一條）。
  - 範圍內剩下的本地內容（未同步的新增、上述改變過的檔案、被 `.syncignore` 忽略的檔案）：把本地的排除資料夾整個改名為衝突副本，下一輪當成新資料夾上傳，不與伺服器上的排除資料夾合併。
  - 以 inode 判定本地移動時，不跨越排除範圍（範圍內的本地項目不會被當成範圍外 Synced 項目的新位置）。
  - 資料夾刪除（§7.8）：伺服器上排除範圍內的項目算「要保留」——在本地刪掉包含排除資料夾的上層資料夾，不會刪掉伺服器上的排除資料夾，上層資料夾會在本地重建（排除的部分仍不下載）。
- `include` 之後，範圍內的項目變回一般的遠端新增，下一輪下載。
- 設定變更（exclude / include / approve-deletes / reject-deletes）寫入 state.db 的 `control_seq`，執行中的 daemon 每 2 秒檢查一次，變了就立即排一輪。

---

### 7.8 同步循環（M2 實作，M3 擴充）

daemon（`client sync LOCAL_DIR`）以「同步輪次」為單位運作，每輪都從實際狀態重新規劃，所以任何一步失敗或被搶先，下一輪自然修正：

1. **檢查同步根目錄**：根目錄必須存在，且其 inode / device（Windows 為 volume serial + file index）與第一次同步時記錄的相同；否則停止同步（§7.2）。
2. **拉取遠端**：`ListChanges` 直到 `has_more=false`，依序套用到 Remote tree（`reset` 時走 full resync，見 §6.6）。
3. **掃描本地**：stat 整棵樹（略過 §7.5 的內建規則、`.syncignore` 與 symlink；被 `.syncignore` 忽略的項目另外記下，供資料夾刪除判斷「要保留」），以 `size + mtime + inode` 命中雜湊快取，只對有變動的檔案重新分塊。分塊前後 stat 不同的檔案視為「寫入中」（busy），本輪不對它做任何動作，稍後再排一輪；「穩定」由 watcher 的 500 ms debounce 保證。mtime 距今 2 秒內的檔案不寫入雜湊快取（下一輪重算），避免 mtime 粒度內的第二次寫入被快取蓋掉。*（M2 每輪 stat 全樹；watcher 事件只用來觸發輪次。檔案數很大時再改為只重掃事件所在子樹。）*
4. **Planner**（純函式，表格驅動測試）：見下方規則。被忽略（§7.5）與排除（§7.7）的項目先分出來各自處理，其餘才走三方比對。
5. **大量刪除保護**：計畫中**要送到伺服器的刪除**（每個項目各算一次）> 1,000，或 ≥ 50 且 > 已同步項目的 25%，就暫停這些刪除（其餘動作照常），直到使用者執行 `client approve-deletes`。比例規則設下限 50，避免小資料夾刪幾個檔就暫停。另外，本地整棵樹是空的而 Synced tree 不是空的時，任何遠端刪除都要確認（根目錄被刪掉再建立時可能沿用同一個 inode，身分檢查抓不到）。只計算「本地 → 伺服器」的刪除：誤刪與掛載點消失都發生在本地；從伺服器套用到本地的刪除，伺服器仍保留版本可復原。
   **確認流程（M3）**：暫停時把數量與最多 20 個路徑樣本記在 state.db（`pending_deletes`、`pending_delete_paths`），`client sync` 印出提示，`client status` 列出樣本。使用者二選一：
   - `client approve-deletes`：允許「目前這麼多個」刪除，下一輪照刪（數量變多就要重新確認）。
   - `client reject-deletes`：不刪伺服器上的東西，改為忘記這些項目的 Synced 紀錄；下一輪它們成為「遠端新增、本地沒有」而被下載回本地。
   之後只要某一輪沒有觸發保護，未用掉的核准 / 拒絕一律作廢，避免舊的核准放行之後另一次大量刪除。
6. **執行**：若計畫含移動，本輪只執行本地刪除、建資料夾和最上層的移動（祖先也在同方向移動的子項略過），然後立即開下一輪。本地刪除可能騰出移動的目標；**伺服器端刪除要等到下一輪**，因為刪資料夾會連整個子樹一起刪，而子項可能正要在這一輪移出去。沒有移動時依序執行刪除（深者先）→ 建資料夾（淺者先）→ 檔案上傳 / 下載。每個動作成功後立即更新 Synced tree。

**本地項目的身分**（Local tree 沒有 file_id）：先以路徑對應 Synced tree（同路徑、同類型）；剩下的以 inode 對應「原路徑已不存在」的 Synced 項目，視為本地移動。編輯器「寫暫存檔再 rename 覆蓋」會換 inode，但路徑沒變，仍依路徑對應為修改。

**每個 file_id 的三方比對**（S = Synced、L = Local、R = Remote；內容以 content_hash 比較）：

| S | L | R | 動作 |
|---|---|---|------|
| 有 | 無 | 無 | 兩邊都刪了：移除 Synced |
| 有 | 無 | 有，內容未變 | 刪除遠端（`parent_rev` = R.rev） |
| 有 | 無 | 有，內容改變 | 修改勝出：下載 |
| 有 | 有，內容未變 | 無 | 刪除本地（刪前確認 stat 未變） |
| 有 | 有，內容改變 | 無 | 修改勝出：以新檔案上傳到 L 的路徑 |
| 有 | 有 | 有 | 路徑：只有一邊改名就跟著改；兩邊改成不同名稱時以遠端為準。有移動的那輪只做移動。內容：依 §7.2 的表；兩邊都改且不同 → 本地改名為衝突副本、下載遠端版本 |
| 無 | — | 有 | 遠端新增：本地同路徑沒東西就下載 / 建資料夾；同路徑同內容（或都是資料夾）就直接記入 Synced；不同就把本地的改名為衝突副本再下載 |
| 無 | 有（未對應） | — | 本地新增：上傳 / `CreateFolder` |

- **資料夾刪除**：資料夾在一邊被刪、另一邊仍有「要保留」的子孫（被修改、新增或要下載的項目）時，資料夾不刪，改為在刪除的那一邊重建；否則遠端只對最上層資料夾呼叫一次 `DeleteFile`（帶本輪拉取後的 `cursor`，子樹裡有客戶端沒看過的寫入時伺服器回 `CONFLICT`，見 §6.4；整批一起進回收站，見 §6.7），本地則由深到淺逐一刪除、只 `rmdir` 空資料夾（內建忽略的垃圾檔一併清掉）。
- **移動目標被佔用**：
  - 本地改名的目標在遠端已有其他項目 → 本地那份改名為衝突副本（下一輪以本地改名上傳）。
  - 跟隨遠端改名時，本地目標上的項目：要被刪除 → 同輪先刪；本身也要移走（連鎖或互換名稱）→ 這次移動先停在暫時的兄弟名稱 `名稱 (移動中).副檔名`，下一輪再移到目標（可打破循環）；是「遠端已刪、本地修改」要重建的項目 → 它改名為衝突副本讓出路徑。
  - 資料夾被刪時，正要移出該資料夾的子項不算「要保留」，不會因此重建資料夾。
- **Synced tree 每個路徑最多一筆**：記錄某路徑的新狀態時，同路徑上其他（已過時的）項目一併移除；最壞情況是該檔案被當成新檔案再傳一次，不會被刪除。
- **衝突副本**：`名稱 (裝置名 的衝突副本 YYYY-MM-DD).副檔名`，名稱已存在時再加 ` 2`、` 3`…；副本是本地新檔案，下一輪上傳。§6.4 的每個情境（加上改名 / 刪除 / 資料夾 / 大小寫 / 類型交錯的組合）由 `test/e2e/conflict_test.go` 逐一驗證：兩台裝置離線各自操作後收斂、內容零遺失（M3）。
- **下載**：寫入 `.sync-tmp/`，rename 前確認目標仍是計畫時看到的狀態（不存在，或 stat 與 Synced 相同），否則放棄、下一輪重新判斷（§6.3）。
- **上傳**：分塊時記下 stat；上傳 block 時重讀並驗 hash，不符即放棄本輪。commit 成功後 Synced 記錄的是**分塊時的 stat**，所以上傳期間又被修改的檔案下一輪會再上傳。

**客戶端 SQLite**（`<config-dir>/state.db`，WAL）：

| 表 | 內容 |
|----|------|
| `meta` | `ns_id`、`cursor`、`sync_root`、根目錄身分、大量刪除的 `pending_deletes` / `pending_delete_paths` / `approved_deletes` / `rejected_deletes`、`control_seq` |
| `remote` | Remote tree：file_id → path、is_dir、rev、size、content_hash、blocks、mtime、mount_ns（掛載點，M4） |
| `synced` | Synced tree：file_id → path（`path_lower` 唯一）、is_dir、rev、content_hash，以及同步時本地的 inode / size / mtime |
| `local_index` | 雜湊快取：path_lower → size、mtime、inode、content_hash |
| `excluded` | 選擇性同步排除的資料夾：file_id → 設定時的路徑（M3，§7.7） |
| `mounts` | 只在 root 的 `state.db`：已掛載的 namespace → 掛載點 file_id（M4，§8.4）。每個掛載的 namespace 另有 `<config-dir>/ns/<ns_id>.db`，表結構相同 |
| `partial_downloads` | 下載到一半的檔案：file_id → rev、`.sync-tmp` 中的檔名、已驗證的 block hash、更新時間（M5c，§7.6） |

一個 config 目錄只對應一個同步根目錄；以不同的根目錄啟動會被拒絕。

**觸發輪次**：fsnotify 事件（debounce 500 ms）、通知 `latest_seq > cursor`、WebSocket 斷線時每 60 秒、每 10 分鐘兜底、上一輪有 busy 檔案或失敗（退避 1s → 5 分鐘）。

M3 加入：`.syncignore`（§7.5）、選擇性同步（§7.7）、大量刪除確認流程（上方步驟 5）、版本歷史與回收站（§6.7）。M4 加入：多 namespace（§8.4）——每個 namespace 一個引擎與一個狀態檔。M5c 加入：頻寬限速與下載續傳（§7.6）。

### 7.9 Web 客戶端（M5b）

瀏覽器中的 Web 版：瀏覽、上傳、下載、改名 / 移動、刪除、版本歷史、回收站、分享資料夾與成員、裝置與帳號。它**不是同步客戶端**：沒有 Local tree，每個操作直接對伺服器做一次（帶 `parent_rev`，衝突時回報而不覆蓋），所以不需要三棵樹。

**技術**：React + Vite + TypeScript、Tailwind CSS v4、shadcn/ui（Radix 元件的原始碼放進 repo，可自由修改）、TanStack Query（伺服器狀態快取）、TanStack Router（型別安全的路由）。原始碼在 `web/`，`pnpm build` 的結果 `web/dist` 由 api 以 Go embed 提供（`web/embed.go`），所以仍是同一個 image；Dockerfile 多一個 node 建置階段。開發時 `make web-dev` 起 Vite（:5173），`/api` 代理到 host 上的 api（:8080）。

**REST gateway**（api 的 HTTP port，`/api/` 之下）：

- grpc-gateway 以 `generate_unbound_methods` 產生，不在 proto 加 HTTP 註記：每個 RPC 對應 `POST /api/dbx.v1.<Service>/<Method>`，body 是請求訊息的 JSON。gateway 經同一個 process 內的 in-memory 連線（`bufconn`）呼叫 gRPC server，所以認證、角色檢查、日誌、指標、撤銷都走原本的 interceptor，沒有第二套邏輯。
- JSON 是 protojson：欄位 lowerCamelCase、**int64 是字串**、bytes 是標準 base64、enum 是名稱、預設值也輸出。server streaming（`ListFolder`）回 NDJSON，每行 `{"result": {...}}` 或 `{"error": {...}}`。錯誤回 HTTP 狀態碼（gRPC code 對應）與 `{"code", "message"}`。
- `AuthService.Login` / `Refresh` **不經 gateway 開放**（回 404），refresh token 永遠不出現在 JavaScript 讀得到的回應中；Web 改用下方的 `/api/web/*`。`Register` 照常開放。

**Session（refresh token 放 HttpOnly cookie）**：

| 端點 | 作用 |
|------|------|
| `POST /api/web/login` | `{email, password}` → `AuthService.Login`（`platform = web`，裝置名稱由 User-Agent 推得，如「Chrome on Windows」）。refresh token 寫入 cookie，回應只有 access token 與 user / root ns / device id |
| `POST /api/web/refresh` | 用 cookie 的 refresh token 輪換，回新的 access token 並更新 cookie；沒有 cookie 回 204（首次造訪不是錯誤），token 被拒時清除 cookie 回 401 |
| `POST /api/web/logout` | 帶 access token：`RevokeDevice(自己)`（§9.1），並清除 cookie |
| `GET /api/web/config` | 前端需要的公開設定：notify 的 WebSocket URL |

- cookie：`dbx_refresh`、`HttpOnly`、`SameSite=Strict`、`Path=/api/web`、Max-Age = refresh token 有效期（90 天）；請求是 HTTPS（`r.TLS` 或負載平衡器的 `X-Forwarded-Proto: https`）時加 `Secure`。
- CSRF：除了 `SameSite=Strict`，`/api/web/*` 的 POST 必須帶 `X-DBX-Web: 1` header（跨站表單送不出自訂 header，跨站 fetch 會被 CORS preflight 擋下）。
- access token 只放在記憶體。每個分頁各自持有 access token，但 refresh 會輪換 cookie，兩個分頁同時用同一個舊 token refresh 會被當成重用而撤銷整台裝置（§9）——所以前端以 **Web Locks API**（`navigator.locks`，跨分頁互斥）序列化 refresh：拿到鎖之後才送出，瀏覽器帶的一定是上一個分頁換到的新 cookie。
- 每次登入是一台新裝置（`platform = web`），在裝置列表可撤銷；撤銷後 refresh 失敗，頁面回到登入畫面。

**上傳**：與桌面客戶端相同的兩階段 commit（§6.2），block 直傳物件儲存。

- FastCDC 移植到 TypeScript（`web/src/transfer/fastcdc.ts`），在 Web Worker 中分塊並以 `crypto.subtle` 算 SHA-256，主執行緒不卡。64-bit gear hash 以兩個 uint32 計算（`h<<1 + gear[b]` 的進位手動處理）；預設參數下兩個 mask 都只落在高 32 位。
- **儲存格式一致**：`internal/chunker/testdata/web_golden.json` 是 Go 端產生的 golden（以 splitmix64 產生的確定性輸入、多組參數下的切點與 block hash），Go 測試（`TestWebGolden`）與前端測試（vitest）都對它驗證；任何一邊的切法改變都會失敗。
- 流程：`CommitFile`（目標路徑已有檔案時帶它的 `file_id` + `parent_rev`，成為新版本，舊版本留在歷史中）→ `NEED_BLOCKS` 時依 presigned PUT 上傳（重讀該段、驗 hash；`Content-Length` 由瀏覽器自動設定）→ 再 commit。`CONFLICT` 不重試、不覆蓋，顯示給使用者。上傳資料夾（`webkitdirectory` 或拖放）時先依序 `CreateFolder`（冪等）。
- 物件儲存要允許 Web 來源的 CORS（PUT / GET）：MinIO 預設允許所有來源（`x-amz-checksum-sha256` header）；GCS bucket 的 CORS 在 M6 以 Terraform 設定，PUT 帶 `Authorization`、`x-goog-date`、`x-goog-content-sha256`，必然觸發 preflight，這些 header 都要列入 CORS 設定。

**下載**：`GetBlockURLs(ns, file_id, rev, hashes)` → 逐塊 GET 並驗 hash → 組成 `Blob` 觸發下載。整個檔案會暫存在瀏覽器記憶體中，超過 2 GiB 的檔案提示改用桌面客戶端。只能下載目前版本（`ListRevisions` 不回傳 blocklist）；舊版本以「還原」取回。

**路徑與 namespace**：網址 `/files/<root 中的路徑>`。前端以 `ListNamespaces` 的 `mount_path` 做最長前綴比對，把顯示路徑換算成 (namespace, namespace 內路徑)，與桌面客戶端相同（§8.4）。viewer 角色隱藏所有寫入操作（伺服器仍會拒絕）。刪除資料夾時帶列出該資料夾時的 cursor（先 `GetLatestCursor` 再 `ListFolder`），之後有沒看過的寫入就回 `CONFLICT`（§6.4）。

**快取（TanStack Query）**：

| query key | 來源 | 失效時機 |
|-----------|------|----------|
| `['account']` | `GetAccount` | 上傳 / 刪除 / 還原後 |
| `['namespaces']` | `ListNamespaces` | 分享、取消分享、成員變更、掛載後 |
| `['folder', ns, path]` | `GetLatestCursor` + `ListFolder` | 該 namespace 的寫入、notify 的 `changed` |
| `['revisions', ns, fileId]` | `ListRevisions` | 還原後、`changed` |
| `['trash', ns, path]` | `ListDeleted` | 刪除 / 還原後、`changed` |
| `['members', ns]` | `ListMembers` | 成員變更後 |
| `['devices']` | `ListDevices` | 撤銷後、核准裝置後 |
| `['invites']` | `ListInvites` | 接受 / 拒絕後、root 的 `changed`（M5c） |

- 預設 `staleTime` 30 秒、視窗重新取得焦點時重新驗證；mutation 成功後只讓受影響的 key 失效（以 `['folder', ns]` 前綴讓整個 namespace 失效）。
- **即時更新**：前端連 notify 的 WebSocket，訂閱自己的 root 與所有分享 namespace，收到 `changed` 就讓該 namespace 的 key 失效（通知只是提示，資料仍從 API 拿，§6.1）。瀏覽器不能自訂 WebSocket 的 header，所以 access token 改放在 subprotocol：`Sec-WebSocket-Protocol: dbx.v1, bearer.<access_token>`，伺服器選 `dbx.v1` 回應；notify 依 `DBX_WEB_ORIGINS` 檢查 `Origin`。close code `4001` → refresh 後重連，`4003` → 回登入頁。連不上時退回每 60 秒輪詢。

**前端結構**（`web/src/`）：

```
styles/tokens.css       design tokens（見下）；globals.css 引入 tailwind 與 tokens
components/ui/          shadcn/ui 元件（button、dialog、dropdown-menu、table…），只依賴 tokens
components/             跨功能的組合元件：app-shell（sidebar + topbar）、page-header、empty-state、
                        file-icon、quota-meter、confirm-dialog、theme-toggle
features/<領域>/        auth、files、trash、sharing、devices、account、transfers：
                        各自的頁面、元件與 mutation；不互相 import 內部元件
api/                    client.ts（fetch、401 時 refresh 重試、NDJSON、錯誤型別）、session.ts（token 與 Web Locks）、
                        types.ts（protojson 型別）、<service>.ts（每個 RPC 一個函式）
queries/                query key 工廠與 queryOptions（每個 key 只在這裡定義）
transfer/               fastcdc.ts、chunk.worker.ts、upload.ts、download.ts、transfer store
lib/                    cn()、格式化（大小、時間）、路徑（與 internal/dbxpath 對應的 NFC / 父路徑 / 掛載點換算）
routes.tsx              路由樹；需要登入的路由在 _app layout 下
```

**Design tokens**（`styles/tokens.css`，CSS 變數，Tailwind v4 以 `@theme inline` 對應成 utility）分三層，元件只用語意層：

1. **原始層**：OKLCH 色階 `--palette-{neutral,brand,red,amber,green}-{50…950}`、字級、圓角、陰影、動畫時間。
2. **語意層**（亮 / 暗兩組，`.dark` 切換）：`--background`、`--foreground`、`--card`、`--popover`、`--muted`、`--accent`、`--primary`、`--secondary`、`--destructive`、`--success`、`--warning`、`--border`、`--input`、`--ring`（shadcn/ui 的命名），以及 `--sidebar-*`。
3. **元件層**：只有語意層表達不了的才加，如 `--file-icon-{folder,shared,doc,image,archive,code,media}`、`--dropzone-*`、`--row-height`。

暗色模式依系統設定，可在頁面上切換（存在 localStorage）。

**M5c 加入的頁面**：

- **邀請**：「共用資料夾」頁上方列出待處理邀請（資料夾、owner、角色），可接受或拒絕；側欄顯示邀請數量。成員對話框把邀請中的成員標成「邀請中」，owner 可撤回。被邀請者開著頁面時，伺服器對他的 root 發一則 `changed`（`latest_seq` 不變，桌面客戶端因此不會多跑一輪），前端讓 `['invites']` 失效。
- **`/device`**（需登入）：輸入桌面客戶端顯示的代碼（網址帶 `?code=` 時預先填好），顯示要求授權的裝置名稱與平台，按「核准」或「拒絕」（§9.2）。

**CSP**：api 對 SPA 回 `Content-Security-Policy`：`default-src 'self'`；`connect-src` 加上 notify 的 URL 與物件儲存的公開 endpoint（presigned URL 的 host）；`worker-src 'self' blob:`；`style-src 'self' 'unsafe-inline'`（Radix 的定位用 inline style）。`/assets/*`（檔名含 hash）快取一年，`index.html` 不快取；未知路徑回 `index.html` 給前端路由。

## 8. 分享與權限

### 8.1 Namespace 掛載模型

```
用戶 A 的 root namespace (ns=10)        用戶 B 的 root namespace (ns=20)
/                                         /
├── 文件/                                 ├── 照片/
└── 專案X/  ──── 掛載點 ────┐             └── 專案X/  ──── 掛載點
                            ▼                              │
                   shared namespace (ns=55) ◄──────────────┘
                   ├── 規格.md
                   └── 設計稿/
```

- 分享資料夾時，原資料夾的內容**遷移到新的 shared namespace**，原位置變成掛載點。
- 每個成員在自己 root 下有一個掛載點，可各自改名或移動掛載點而不影響他人。
- 客戶端同步時訂閱多個 namespace（自己的 root + 所有掛載的 shared namespace），各自維護 cursor。
- 這個模型讓權限檢查簡單（只看 namespace 層級）、journal 天然隔離。

**掛載點是成員 root namespace 中的一筆 `files` 列（M4）**：`is_dir = true`、`mount_ns_id` = 被掛載的 namespace，沒有 revision，`latest_rev` 與資料夾相同是最後一次建立 / 移動它的 seq。這樣路徑唯一性沿用 `files_live_path`、改名 / 移動沿用 `MoveFile`，客戶端也從 root 的 journal 得知掛載點的出現、移動與消失（`Change.mount_ns_id`），不需要另外的通知類型。原規劃的 `namespace_members.mount_path` 因此移除。

- 一個用戶對同一個 namespace 最多一個存在中的掛載點（唯一索引 `(ns_id, mount_ns_id)`）。
- 掛載點**不進回收站**：刪除它（或刪除包含它的資料夾）時直接移除該列，journal 照常寫 `delete`。還原包含掛載點的資料夾時不會帶回掛載點，要重新掛載用 `Mount`。
- 掛載點底下不能有任何東西：父路徑是掛載點的新增 / 移動 / 還原一律 `FailedPrecondition`；在掛載點路徑上 `CreateFolder` 回 `AlreadyExists`。
- 不支援巢狀分享：只能分享自己 root namespace 中的資料夾，且該資料夾子樹裡不能有掛載點；shared namespace 裡的資料夾不能再分享。

**分享（`ShareFolder`，單一 transaction）**：

1. 鎖住呼叫者的 root namespace，確認路徑是存在中的一般資料夾、子樹沒有掛載點。
2. 建立 shared namespace（`kind = shared`、`owner_id` = 呼叫者、`name` = 資料夾名稱），`next_seq` 從 root 目前的 `next_seq` 開始，讓搬過去的舊 revision 編號一定小於之後的新 seq（`DeleteFile` 的 cursor 檢查與 revision 主鍵都依賴這點）。呼叫者成為 owner。
3. 子樹中存在的項目連同**所有 revision** 搬到新 namespace（`UPDATE ... SET ns_id`，跨分區搬移），`file_id` 不變、路徑去掉資料夾前綴；新 namespace 的 journal 依路徑由淺到深各寫一筆 `add`（rev 沿用原本的 `latest_rev`）。block 的 refcount 不變，配額也不變（owner 相同）。產生舊版本的 journal 留在 root namespace，所以分享前的版本在 `ListRevisions` 中 op 為空。
4. root namespace 的 journal 為每個搬走的項目寫一筆 `delete`（深者先），資料夾本身那一列原地變成掛載點（設定 `mount_ns_id`，journal 寫 `modify`）。子樹中已在回收站的項目留在 root namespace 的回收站。

因為 `files` 列已搬走，`ListChanges` 對 journal 改用 `LEFT JOIN files`（找不到時 `is_dir = false`）。

**成員管理**（`SharingService`，§6.6）：

| 操作 | 誰可以 | 效果 |
|------|--------|------|
| `SetMember(ns, email, role)` | owner | 對方已是成員：改角色，立即生效。不是成員：建立（或更新角色）一筆**邀請**，對方接受後才成為成員（M5c，見下方「邀請」）。email 不存在回 `NotFound` |
| `RemoveMember(ns, email)` | owner 移除他人；任何成員移除自己（離開） | 刪除成員資格與其掛載點（被移除者 root 的 journal 寫 `delete`）。owner 不能離開。對方只有邀請時，owner 以此撤回邀請 |
| `ListInvites` | 任何用戶 | 自己收到的待處理邀請（M5c） |
| `AcceptInvite(ns, path)` | 被邀請者 | 邀請轉成成員資格並掛載（`path` 空白 = `/<name>`，已被佔用時用 `<name> (2)`、`(3)`…），同一個 transaction（M5c） |
| `DeclineInvite(ns)` | 被邀請者 | 刪除邀請；owner 之後可以再邀（M5c） |
| `Mount(ns, path)` | 沒有掛載點的成員 | 重新掛載（例如在本地刪掉掛載資料夾之後，見 §8.4） |
| `ListNamespaces` | 任何用戶 | 自己所屬的 namespace：角色、名稱、owner、掛載點路徑 |
| `ListMembers(ns)` | 成員 | 成員與角色 |
| `Unshare(ns)`（M5a） | owner | 取消分享：所有其他成員移除（掛載點刪除），內容與回收站搬回 owner 的 root，見下方 |

lock 順序一律「shared namespace → 成員的 root namespace（多個時依 ns_id 由小到大）」，避免死結。

**邀請（M5c）**：M4 的 `SetMember` 直接在對方 root 掛載，等於任何知道 email 的人都能把內容推到別人的所有裝置上（佔用對方的磁碟與頻寬、內容不受對方控制）。所以新成員改為「邀請 → 接受」：

- 邀請存在 `namespace_invites`，**不是**成員資格：角色檢查與角色快取只看 `namespace_members`，邀請不給任何讀寫權。只能邀請已註冊的用戶（沒有寄信服務，對方在 Web 或 CLI 看到邀請）。
- `SetMember` 建立邀請後，對被邀請者的 root 發一則 `changed`（`latest_seq` 為目前值，桌面客戶端比對 cursor 後不會多跑一輪），開著的 Web 頁面因此即時看到邀請。
- `AcceptInvite`：鎖 shared namespace（確認未取消分享、邀請仍在）→ 刪除邀請、插入 `namespace_members` → 鎖自己的 root、建立掛載點（沿用 `Mount` 的邏輯）→ 角色快取失效。桌面客戶端不需要知道邀請，它只看到 root journal 中出現一個新掛載點（§8.4）。
- 邀請不過期；被接受、拒絕、撤回或 `Unshare` 時刪除。`ListMembers` 會一併列出邀請（`pending = true`）。

**取消分享（`Unshare`，M5a，單一 transaction）**——`ShareFolder` 的反向：

1. 鎖住 shared namespace（確認呼叫者是 owner），再依 ns_id 順序鎖住所有成員的 root namespace。
2. 決定內容在 owner root 中的位置：owner 有掛載點就是**掛載點那一列本身**（`mount_ns_id` 清掉、原地變回一般資料夾，`file_id` 不變，journal `modify`）；沒有掛載點（owner 先前卸載了）就新建 `/<name>`（被佔用時 `<name> (2)`…，journal `add`）。
3. owner root 的 `next_seq` 提高到 `max(root.next_seq, shared.next_seq)`，讓搬回來的 revision 編號一定小於之後的新 seq（與分享時相同的理由）。
4. shared namespace 的所有 `files` 列（存在中與回收站中）連同所有 revision 搬到 owner root，路徑加上資料夾前綴，`file_id` 不變。存在中的項目依路徑由淺到深各寫一筆 journal `add`（rev 沿用 `latest_rev`）。回收站中的項目每個刪除批次換一個新的 `deleted_seq`（從 owner root 配發，不寫 journal），避免和 root 原有的批次撞號；回收站因此保留，30 天內仍可救回。
5. 移除所有非 owner 成員：刪除 `namespace_members` 與他們的掛載點（各自 root 的 journal 寫 `delete`），待處理的邀請一併刪除（M5c）。最後刪除 owner 的成員資格、設定 `namespaces.unshared_at`。shared namespace 的 journal 留著，但已沒有人能讀。
6. 角色快取失效（§8.2）；通知 owner 與所有被移除成員的 root。

**刪除分享資料夾** = `Unshare` 後由 owner 照一般方式刪除該資料夾（進 owner 的回收站）。不另外提供「直接刪掉整個 namespace」：那會繞過回收站。

客戶端（§8.4）：其他成員看到的是掛載點消失，照一般卸載處理（改過的檔案留下）。owner 的裝置看到掛載點那一列變回一般資料夾（同一個 `file_id`，`mount_ns_id = 0`），**反向交接**：把該 namespace 狀態檔中的 Synced tree 與雜湊快取加上資料夾前綴搬回 root 的狀態（只搬伺服器上確實已在 root 的 file_id），本地檔案不刪、不重下載。

### 8.2 權限

| 角色 | 讀 | 寫 | 邀請 / 移除成員 | 刪除 namespace |
|------|----|----|------------------|----------------|
| owner | ✓ | ✓ | ✓ | ✓（`Unshare`，M5a） |
| editor | ✓ | ✓ | ✗ | ✗ |
| viewer | ✓ | ✗ | ✗ | ✗ |

- 每個 Metadata / Block API 呼叫都檢查 `(user_id, ns_id)` 的角色（`namespace_members`）；被移除的成員立即失去存取權。
- **角色快取（M5a）**：Redis，鍵 `dbx:role:{ns}:{user}`，值 `<generation>:<role>`（不是成員時 role 為 `-`），TTL 60 秒。每個 namespace 有一個世代計數 `dbx:rolegen:{ns}`；查詢時以一次 `MGET` 同時取世代與快取值，世代相符才算命中，否則查 PostgreSQL 再寫回（帶讀到的世代）。成員變動（`SetMember`、`RemoveMember`、`Unshare`）在 transaction commit 之後 `INCR` 世代。這樣「讀到舊角色的請求在失效之後才寫回快取」的競態也不會留下過期資料：它寫回的是舊世代。Redis 不可用時直接查 PostgreSQL；`INCR` 失敗時最多 60 秒內仍用舊角色（記 warn 日誌）。transaction 內需要鎖定一致性的檢查（`SharingService` 內）一律直接查 PostgreSQL。
- 編輯者修改分享資料夾的檔案時沿用**自己**的 block（`block_owner_id` = 提交者，§4.2），缺的由自己上傳；其他成員依 `block_owner_id` 下載。
- 配額：分享 namespace 的空間計入 owner 的配額（編輯者的寫入也算 owner 的）。
- 刪除整個 shared namespace：見 §8.1 的 `Unshare`（M5a）。
- 通知：被移除的成員在重新連線前仍可能收到該 namespace 的 `changed`（只有 seq，不含資料），`ListChanges` 會被拒絕。

### 8.3 公開連結（MVP 後期）

產生帶隨機 token 的唯讀下載連結，可設定到期時間與密碼；透過 Web 服務以 presigned URL 下載。

### 8.4 客戶端：多 namespace 同步（M4）

本地仍只有一個同步根目錄，掛載點是其中的子資料夾。每個 namespace 由一個獨立的同步引擎（§7.8 的 `Engine`，三棵樹與 cursor 各自獨立）負責：root namespace 的引擎同步整個根目錄，**掛載點資料夾對它來說是不透明的**（掃描不進入、Planner 不碰裡面）；每個掛載點各有一個引擎，以掛載資料夾為根目錄。協調器（`Syncer`）每輪：

1. root 引擎 `ListChanges`，再呼叫 `ListNamespaces` 取得角色。
2. **卸載**：已掛載的 namespace 在 root 的 Remote tree 中已沒有對應的掛載點（被移除、離開、在別的裝置刪掉）→ 刪除本地內容與上次同步相同的檔案、清掉空資料夾，**改過或新增的檔案留下**（之後成為 root 的本地新增，上傳到自己的空間），再丟掉該 namespace 的本地狀態。這是伺服器端的事實，不經大量刪除保護（被移除者本來就無權保留 owner 的資料；內容仍在 shared namespace，重新加入即可取回）。**例外（M5a，取消分享）**：若掛載點那一列仍在 root 的 Remote tree、只是變回一般資料夾（`mount_ns_id = 0`），代表 owner 取消了分享、內容已搬回 root，此時改為**反向交接**——Synced tree 與雜湊快取加上資料夾路徑前綴搬回 root 的狀態（只搬 root Remote tree 中有的 file_id），本地什麼都不刪；之後 root 引擎照常比對，沒變的檔案三方一致、不需傳輸，改過的照一般規則上傳。
3. **掛載**：root 的 Synced tree 中已有該掛載點（本地資料夾已存在）、但還沒有引擎的 namespace → 建立狀態檔（`<config-dir>/ns/<ns_id>.db`）、拉取一次，然後把 root Synced tree 與雜湊快取中位於掛載資料夾底下的項目**搬進**新 namespace 的狀態（路徑去掉前綴；Synced 只搬伺服器上確實在該 namespace 的 file_id）。分享資料夾時 file_id 不變，所以本地檔案不需重傳、重下載或重新計算雜湊。
4. 依序跑每個掛載點的引擎（根目錄 = root Synced tree 中掛載點的路徑），最後跑 root 引擎。
5. 掛載點資料夾消失時該引擎本輪跳過（`ErrRootGone` 只停該掛載點）；掛載資料夾被換掉（inode 不同）時不停止，而是清空該 namespace 的 Synced tree 與雜湊快取、重新比對：兩邊都變成「新增」，相同內容直接對應、不同就產生衝突副本，**不會因此刪除任何一邊的東西**。

root 引擎對掛載點的規則（其餘照 §7.8）：

| 情況 | 動作 |
|------|------|
| 伺服器新增掛載點、本地該路徑沒東西 | 建立資料夾，下一輪掛載 |
| 伺服器新增掛載點、本地該路徑已有東西 | 本地的改名為衝突副本（不合併，避免私人檔案被放進分享資料夾） |
| 本地改名 / 移動掛載資料夾 | `MoveFile` 掛載點（只影響自己） |
| 本地刪除掛載資料夾 | 伺服器刪除掛載點 = 卸載（成員資格保留，內容不受影響；計入大量刪除保護但只算 1 個）。要再同步用 `client mount` |
| 跨 namespace 移動（本地把檔案拖進 / 拖出掛載資料夾） | 目標 namespace 新增 + 來源 namespace 刪除（§6.5），兩個引擎各自看到「本地新增」與「本地刪除」；刪除的一方進回收站，所以任何順序都不會遺失 |

**viewer**：掛載點的引擎以唯讀模式規劃，任何本地變更都不送伺服器：

- 本地修改 / 新增的檔案與新資料夾 → 搬到根目錄下的 `無法同步的變更/<掛載點名稱>/`（保留相對路徑，名稱衝突時加 ` 2`…），已同步的檔案再從伺服器下載回原位。該資料夾由 root 引擎照常上傳到自己的空間。
- 本地刪除 → 從伺服器下載回來；本地改名 → 改回伺服器上的名稱。
- 角色每輪由 `ListNamespaces` 取得；從 editor 降為 viewer 的那一輪，伺服器以 `PermissionDenied` 拒絕寫入，下一輪改用唯讀規劃。

**通知**：WebSocket 訂閱 root 與所有已掛載的 namespace；掛載集合改變時重新連線訂閱新的集合。任何 namespace 的 `latest_seq` 大於其 cursor 就排一輪。

**CLI 路徑**：`history`、`restore`、`trash`、`undelete`、`exclude`、`include`、`ls` 的路徑一律是「同步根目錄下的路徑」，客戶端以 `ListNamespaces` 的掛載點路徑換算成 (ns, namespace 內路徑)。新增指令：`share DIR`、`shares`、`members DIR`、`invite DIR EMAIL [--role editor|viewer]`、`remove-member DIR EMAIL`、`leave DIR`、`mount NS_ID [PATH]`；M5a 加上 `unshare DIR`；M5c 加上 `invites`、`accept NS_ID [PATH]`、`decline NS_ID`（`invite` 改為送出邀請，`remove-member` 也用來撤回邀請；`status` 會提示待處理的邀請數）。

---

## 9. 安全

| 面向 | 措施 |
|------|------|
| 傳輸 | 全程 TLS 1.3；客戶端可選 certificate pinning |
| 身分驗證 | 帳密（argon2id）+ 選用 TOTP 二階段驗證；桌面客戶端使用 **OAuth2 Device Authorization Grant**（在瀏覽器中登入並授權裝置） |
| Token | Access token：JWT，15 分鐘；Refresh token：不透明隨機字串，存 DB，綁定 device_id，可撤銷、使用時輪換 |
| 裝置管理 | 使用者可在 Web 上查看並撤銷裝置；撤銷後 refresh 失敗，WebSocket 立即斷開 |
| 物件儲存存取 | 客戶端永遠拿不到儲存憑證，只有 presigned URL（15 分鐘，綁定 hash 與大小） |
| 防止 hash 偽造 | 上傳後伺服器驗證內容 hash；未驗證的 block 不得被 commit 引用 |
| 去重下的存取控制 | 下載 block 前檢查請求者有權存取的某個 revision 確實引用該 `(block_owner_id, hash)`（不能只憑 hash 下載） |
| 靜態加密 | 物件儲存 SSE；PostgreSQL 磁碟加密 |
| 本地 | refresh token 存 OS keychain（macOS Keychain / Windows Credential Manager / Secret Service），沒有 keychain 時退回設定目錄的 `credentials.json`（權限 0600），見 §9.3 |
| Web | refresh token 放 `HttpOnly`、`SameSite=Strict` cookie，access token 只在記憶體；`/api/web/*` 另要求自訂 header 防 CSRF；SPA 帶 CSP（§7.9） |
| 稽核 | 登入、裝置授權、分享、權限變更、大量刪除寫入稽核日誌 |
| 濫用防護 | Gateway 依用戶與 IP 限流；上傳配額檢查 |

### 9.1 裝置管理與撤銷（M5a）

- `AccountService.ListDevices` 列出自己的所有裝置（名稱、平台、建立時間、最後活動時間 = 最後一次 login / refresh、撤銷時間），`current` 標出發出請求的裝置。
- `AccountService.RevokeDevice(device_id)`：只能撤銷自己的裝置；撤銷呼叫者自己 = 登出（客戶端 `logout` 指令會順便刪掉本地的 `credentials.json`）。效果：
  1. `devices.revoked_at = now()`，該裝置所有 refresh token 標為撤銷 → 之後的 `Refresh` 一律失敗。
  2. 在 Redis 頻道 `dbx:revoked` 發布 device_id。每個 api 與 notify 實例在記憶體中維護「最近撤銷的裝置」集合：啟動時從 DB 載入 `revoked_at` 在 access token 有效期（15 分鐘）內的裝置，之後訂閱該頻道即時加入，並每分鐘從 DB 重新載入一次（補上 Redis 斷線期間漏掉的訊息）。集合中的項目過了 15 分鐘就移除——那時該裝置所有 access token 都已過期。
  3. gRPC interceptor 驗證 JWT 後檢查該集合，命中即回 `Unauthenticated`；notify 收到撤銷訊息時以 close code `4003` 關閉該裝置的連線，建立連線時也檢查。所以撤銷**立即生效**；只有 Redis 不可用時，最多延遲到下一次每分鐘的 DB 重新載入。
- 撤銷不可復原；要再使用該電腦就重新 `login`（建立新裝置）。
- admin CLI 也可撤銷任何裝置（§13.4），走同一段程式。

### 9.2 Device Authorization Grant（M5c）

桌面客戶端不需要輸入密碼：`client login` 預設走 OAuth2 Device Authorization Grant（RFC 8628 的流程，以 gRPC 實作）。

1. 客戶端 `AuthService.StartDeviceAuth(device_name, platform)`（不需 token）。伺服器產生：
   - `device_code`：32 bytes 隨機（base64url），DB 只存 SHA-256；
   - `user_code`：8 個字元，字母表 `BCDFGHJKLMNPQRSTVWXZ`（沒有母音與易混淆字，20^8 ≈ 2.6×10^10 種），顯示為 `XXXX-XXXX`，比對時忽略大小寫與 `-`；
   - 10 分鐘有效，最短輪詢間隔 5 秒。順便刪掉過期超過一天的舊紀錄。
2. 客戶端印出 `verification_uri`（`DBX_WEB_URL` + `/device`）與 `user_code`，並嘗試開啟瀏覽器到 `verification_uri_complete`（`?code=` 預先填好）。
3. 使用者在 Web 登入（需要時），`/device` 頁以 `AccountService.GetDeviceAuth(user_code)` 顯示要求授權的裝置名稱與平台，按「核准」→ `ApproveDeviceAuth(user_code, true)`（記下 `approved_by`），或「拒絕」（`denied_at`）。頁面提醒：只核准自己剛在電腦上啟動的登入——有人給你代碼要你核准，就是想拿走你的帳號。
4. 客戶端每 `interval` 秒 `PollDeviceAuth(device_code)`：
   - 還沒核准 → `PENDING`；比上次輪詢早於 `interval` → `SLOW_DOWN`（客戶端把間隔加 5 秒）；
   - 已核准 → 在同一個 transaction 建立裝置（名稱與平台取自步驟 1）並發 token，記下 `device_id`，之後同一個 `device_code` 再換一律 `NotFound`（只能換一次）；
   - 被拒絕 → `PermissionDenied`；過期或不存在 → `NotFound`。
5. 核准與換發都寫 info 日誌（user_id、device_id，不記代碼）。

`client login --password`（或環境變數 `DBX_PASSWORD` 有值時）仍走帳密 `Login`，給 e2e 測試與沒有瀏覽器的環境使用。`DBX_WEB_URL` 沒設定時 `verification_uri` 只有路徑 `/device`，客戶端提示「在 Web 介面開啟 /device」。

### 9.3 Keychain（M5c）

- refresh token（以及 access token）存在 OS keychain：service `dropboxlike`、account = 設定目錄的絕對路徑（一台電腦可以有多個設定目錄）。使用 `github.com/zalando/go-keyring`（純 Go，免 CGO：macOS 呼叫 `security`、Windows 用 Credential Manager、Linux 經 D-Bus 的 Secret Service）。
- `credentials.json` 只留非秘密的欄位（server、user_id、device_id、notify URL、裝置名稱），加上 `"token_store": "keychain"` 或 `"file"`。
- **退回檔案**：keychain 不可用（無頭 Linux、WSL、沒有 Secret Service）時，token 照舊寫在 `credentials.json`（0600），登入時印出一行提示。也可用 `--token-store file` 強制。之後的讀寫都依 `token_store` 走同一處，不會兩邊混用。
- 舊版（M1–M5b）的 `credentials.json` 內含 token：讀到時照用；下次輪換時若 keychain 可用就搬進 keychain、從檔案移除。
- `client logout` 同時刪除 keychain 項目與 `credentials.json`。

---

## 10. 可靠性與擴展

### 10.1 擴展策略

| 層 | 方式 |
|----|------|
| 應用服務 | 無狀態，Kubernetes HPA 依 CPU / QPS 擴展 |
| Notification Service | 依連線數擴展（單實例約 5 萬條連線）；客戶端連線經 GKE Gateway 分散（需調長 backend timeout，見 §12.5） |
| PostgreSQL | 初期單主 + 2 讀副本（`ListChanges`、`ListFolder` 可讀副本，但需處理複製延遲：回應的 `new_cursor` 不超過副本已有的 seq，客戶端下次再拉即可）；正式環境為 Cloud SQL，資料量增長後改用 AlloyDB 或依 `ns_id` 應用層分片（§12.5） |
| Redis | 單主 + 副本（正式環境為 Memorystore Standard tier）；只用於通知與快取，失效時功能降級而非故障 |
| 物件儲存 | 正式環境為 GCS，自動擴展；本地為單節點 MinIO（僅供開發） |

### 10.2 失效模式

| 失效 | 影響 | 降級行為 |
|------|------|----------|
| Redis 掛掉 | 通知中斷 | 客戶端偵測 WebSocket 無訊號，改為 60 秒輪詢 |
| Notification Service 實例掛掉 | 部分客戶端斷線 | 客戶端重連其他實例並立即補拉 |
| PG 主庫掛掉 | 無法寫入 | Cloud SQL regional HA 自動 failover，RTO 目標 < 1 分鐘；期間客戶端重試 |
| 物件儲存不可用 | 無法上傳 / 下載內容 | metadata 操作（改名、刪除）仍可進行；傳輸排隊重試 |
| 客戶端當機 | — | SQLite WAL 保證索引一致；暫存檔在重啟時清除；佇列繼續 |

### 10.3 Block 生命週期與 GC

```mermaid
stateDiagram-v2
    [*] --> pending: 客戶端上傳完成
    pending --> committed: 首次被 commit 引用 (refcount ≥ 1)
    pending --> [*]: 24 小時未被引用 → 刪除
    committed --> gc_candidate: refcount 歸零 (版本過期 / 永久刪除)
    gc_candidate --> committed: 在等待期內被重新引用
    gc_candidate --> [*]: 歸零超過 7 天 → GC 刪除物件
```

- refcount = 引用該 block 的 revision 數（每個 revision 的不同 hash 各算一次）。commit、移動、還原新增 revision 時在同一個 transaction 中增加；版本清理 worker 刪除 revision 時減少，歸零時 `state = gc_candidate`、`zero_since = now()`。
- **延遲 7 天刪除**是為了避開競態：客戶端可能在 `NEED_BLOCKS` 判定「已存在」之後、commit 之前，該 block 剛好被 GC。commit 時伺服器若發現 block 處於 `gc_candidate`，會把它拉回 `committed`；只有 7 天都無人引用才真正刪除。
- 每週一次全量對帳：比對物件儲存清單與 `blocks` 表，修正漂移。

**實作（M5a，`internal/worker`）**：三個工作，`server worker versions|gc|reconcile|all`。

| 工作 | 預設間隔 | 內容 |
|------|----------|------|
| `versions` | 每天 | 依 §6.7 清空過期回收站、刪除過期版本、refcount −1、提高 `journal_floor` |
| `gc` | 每天 | 刪除過期的 `pending`（`zero_since` 超過 24 小時）與 `gc_candidate`（超過 7 天）block：先刪物件、再刪列；順便更新儲存量指標 |
| `reconcile` | 每週 | 逐一用戶比對物件清單與 `blocks` 表 |

`pending` 的 `zero_since` 是列建立的時間（Block Service 在 `Stat` 確認物件存在後建立該列）。

**GC 刪除一個 block 的步驟**（關鍵是「刪物件時持有列鎖」）：

1. 取一批到期候選（每次最多 10,000 個）。
2. **防漂移檢查**：在同一個 transaction 中把候選放進暫存表，與 `file_revisions` 的 blocklist（`block_owner_id`, hash）做一次 hash join。任何仍被引用的候選都是 refcount 漂移（程式錯誤）：不刪，refcount 改成實際引用數、狀態改回 `committed`，計入 `dbx_gc_refcount_drift_total` 並記 error 日誌。這是一次全表掃描，所以 `gc` 每天跑而不是每小時。
3. 每 100 個一組：`SELECT ... FOR UPDATE SKIP LOCKED` 重新確認狀態與時間仍符合 → 刪除物件（並行）→ 刪除列 → commit。commit 中的 `CommitFile` 若要引用同一個 block，它的 `UPDATE blocks` 會等這把鎖，鎖放開時列已不在 → `Aborted` → 客戶端重試時拿到 `NEED_BLOCKS` 重新上傳。所以**不可能出現「列在、物件不在」而被 commit 引用**。
4. 刪物件失敗（結果不明）時，該組已嘗試的列照樣刪除、整次執行停止：列不在而物件還在只是孤兒物件，由對帳收回；反過來才會遺失資料。
5. **GC 在刪掉物件之後、commit 之前當掉**（行程被殺、連線斷）：transaction 回滾，留下「列在、物件不在」的 `gc_candidate` / `pending` 列。為此，GC 可能正在處理的列（**at-risk**：`gc_candidate`，或建立超過 23 小時的 `pending`；多留 1 小時給 worker 與 api 的時鐘差）不被信任：
   - Block Service 判斷缺少哪些 block 時，at-risk 的列也去 `Stat` 物件，不在就當作缺少（回 `NEED_BLOCKS`，客戶端重傳）。
   - `CommitFile` 在寫入 transaction 中、引用 block 之前，以 `FOR UPDATE` 鎖住 at-risk 的列再 `Stat` 一次（GC 刪物件時持有同一把鎖，所以鎖到手時看到的就是最終結果）；物件不在 → `Aborted`，客戶端重試時拿到 `NEED_BLOCKS`。剛上傳的 `pending` block 不是 at-risk，一般上傳不多付這次 `Stat`。

**對帳（reconcile）**，每個用戶：

- 載入該用戶所有 `blocks` 列，列出物件儲存 `blocks/{user_id}/` 底下的物件。
- **孤兒物件**（有物件沒有列，且物件超過 24 小時）：以 `pending`、`zero_since` = 物件時間建立列（`ON CONFLICT DO NOTHING`），交給 GC 依正常流程刪除。不直接刪物件：與 Block Service「`Stat` 到物件就建立 pending 列」的路徑會有競態。
- **遺失物件**（有列沒有物件）：再查一次列並 `Stat` 確認。`pending` / `gc_candidate` 的列直接刪除（鎖住列、確認狀態後；沒有任何 revision 引用，刪掉只會讓下次 commit 重新上傳）。`committed` 的列代表**資料遺失**：不動它，記 error 日誌（user_id 與 hash），`dbx_reconcile_missing_blocks` 設為數量，觸發最高優先級告警。
- 多個 worker 實例同時執行同一個工作時，以 PostgreSQL advisory lock（每個工作一把）確保只有一個在跑；正確性本身不依賴這把鎖（所有刪除都在列鎖下重新確認）。

### 10.4 備份與災難復原

- PostgreSQL：Cloud SQL 自動每日備份 + point-in-time recovery，**RPO 15 分鐘**以內。
- 物件儲存：GCS 本身跨 zone 冗餘，並開啟 soft delete（7 天）；需要時可改用 dual-region bucket。block 是不可變的（以 hash 命名），天然適合備份。
- **RTO 4 小時**（整區故障時從備份還原）。
- 每季進行一次還原演練。

---

## 11. 可觀測性

### 11.1 指標（Prometheus）

| 類別 | 指標 |
|------|------|
| 同步健康 | 變更傳播延遲（commit → 其他裝置 ListChanges 拿到）P50/P95/P99；`CONFLICT` 比例 |
| API | 各 RPC QPS、延遲、錯誤率 |
| 儲存效率 | 去重率（邏輯位元組 / 實際位元組）、壓縮率、每日新增 block 數 |
| 傳輸 | 上傳 / 下載吞吐、presigned URL 失敗率、重試次數 |
| 連線 | WebSocket 在線數、斷線率 |
| 資料庫 | 複製延遲、慢查詢、每 namespace journal 寫入速率（找熱點） |
| 客戶端（匿名回報） | 同步卡住的檔案數、錯誤類型分佈、版本分佈 |

### 11.2 Tracing 與日誌

- **OpenTelemetry**：一次 commit 從 gateway → metadata → PG / block service 全鏈路追蹤；客戶端 request 帶 `x-request-id`。
- 結構化 JSON 日誌（Go `log/slog`），**不記錄檔名與路徑內容**（隱私），只記錄 file_id。
- 客戶端本地日誌輪替保存 7 天，使用者可一鍵匯出給客服。

### 11.3 告警

- 傳播延遲 P95 > 5 秒持續 5 分鐘
- API 錯誤率 > 1%
- PG 複製延遲 > 10 秒
- Block 對帳發現遺失物件（**最高優先級**：代表資料遺失）

### 11.4 實作（M5a）

每個角色在自己的 HTTP port（api `:8080`、notify `:8081`、worker `:8082`）提供 `GET /metrics`（Prometheus 格式，含 Go runtime 與 process 指標）。指標名稱一律 `dbx_` 開頭，label 不含路徑、email 或 user_id（基數與隱私）。

| 指標 | 型別 | 來源 |
|------|------|------|
| `dbx_rpc_requests_total{method, code}`、`dbx_rpc_duration_seconds{method}` | counter、histogram | api 的 gRPC interceptor |
| `dbx_commits_total{result}`（ok / noop / need_blocks / conflict / quota_exceeded） | counter | `CommitFile` |
| `dbx_change_propagation_seconds` | histogram | `ListChanges`：回傳的每個有 revision 的變更，若是**其他裝置**寫的，記錄 `now − revision.created_at`。超過 10 分鐘的（離線後補拉）不記入，改計 `dbx_change_catchup_total`，否則長期離線的裝置會把 P95 拉爆 |
| `dbx_notify_connections`、`dbx_notify_messages_total{type}`、`dbx_notify_disconnects_total{reason}` | gauge、counter | notify |
| `dbx_device_revocations_total` | counter | api |
| `dbx_worker_runs_total{job, result}`、`dbx_worker_last_success_timestamp_seconds{job}`、`dbx_worker_duration_seconds{job}` | | worker |
| `dbx_versions_revisions_deleted_total`、`dbx_trash_entries_purged_total` | counter | `versions` |
| `dbx_gc_blocks_deleted_total{state}`、`dbx_gc_bytes_deleted_total`、`dbx_gc_refcount_drift_total` | counter | `gc` |
| `dbx_storage_logical_bytes`、`dbx_storage_physical_bytes`（相除 = 去重率） | gauge | `gc`（所有用戶 `used_bytes` 總和；`committed` block 的大小總和） |
| `dbx_reconcile_missing_blocks`、`dbx_reconcile_orphan_objects` | gauge | `reconcile` |

告警規則在 `deploy/prometheus/alerts.yml`（Prometheus rule 格式，GKE 上以 Managed Prometheus 的 `Rules` 資源套用同一份內容）：傳播延遲 P95 > 5 秒持續 5 分鐘、API 錯誤率（`Internal` / `Unknown` / `Unavailable` / `DataLoss` / `DeadlineExceeded`）> 1% 持續 5 分鐘、**`dbx_reconcile_missing_blocks > 0`（critical）**、refcount 漂移、`versions` / `gc` 超過 2 天沒有成功、`reconcile` 超過 8 天沒有成功。PG 複製延遲取自 Cloud SQL 的 Cloud Monitoring 指標，在 M6 以 Terraform 建立告警政策。本地以 `docker compose --profile obs` 起 Prometheus（`localhost:9090`）抓取三個角色並載入同一份規則。

Tracing（OTLP）尚未接上，留到 M6 與 Cloud Trace 一起做。
---

## 12. 部署與開發環境

**原則：本地 Docker 和 GCP GKE 用同一份 container image、同一套設定方式（環境變數）。換環境時只換外部依賴與設定值，程式碼不為環境分支。**

### 12.1 環境對照

| 元件 | 本地開發（Docker Compose） | 正式環境（GCP） |
|------|----------------------------|------------------|
| 應用服務（api / notify / worker） | Compose service，同一 image 不同子命令 | GKE Deployment（建議 Autopilot、regional cluster） |
| PostgreSQL | `postgres:16` container | **Cloud SQL for PostgreSQL**（regional HA），經 Cloud SQL Auth Proxy sidecar 連線 |
| Redis | `redis:7` container | **Memorystore for Redis** |
| 物件儲存 | **MinIO** container | **Cloud Storage（GCS）** |
| 入口 / TLS | 直接對 host 開 port，TLS 用 mkcert 或關閉 | **GKE Gateway**（Global external Application LB）+ Google-managed 憑證 + **Cloud Armor** |
| JWT 驗證、限流 | 應用程式內 gRPC interceptor | 同左（另加 Cloud Armor 依 IP 限流） |
| Secrets | `.env`（不 commit，提供 `.env.example`） | **Secret Manager**，經 Secret Manager CSI driver 掛入 |
| 雲端存取憑證 | MinIO access key | **Workload Identity**（無金鑰） |
| 背景工作 | `worker` service 常駐迴圈 | GKE **Deployment**（同樣常駐迴圈，1 個 replica；advisory lock 防止重複執行，見 §10.3）。不用 CronJob：短命的 pod 抓不到指標，`last_success` 告警就無從觸發 |
| DB migrations | 一次性 `migrate` service | 部署流程中先跑 migration **Job** |
| 可觀測性 | 選用 compose profile：OTel Collector + Jaeger + Prometheus + Grafana | Managed Service for Prometheus、Cloud Trace、Cloud Logging |
| Image registry | 本地 build | **Artifact Registry** |
| 基礎設施定義 | `compose.yaml` | **Terraform**（GCP 資源）+ **Kustomize**（k8s manifests） |

原本 §3 的「API Gateway」不綁定特定產品：TLS 與路由交給環境（本地直連 / GKE Gateway），JWT 驗證與限流寫在應用程式內，兩邊行為一致。

### 12.2 可攜性規則（寫程式時必須遵守）

1. **設定只走環境變數**（12-factor），image 內不放環境相關設定。變數一律以 `DBX_` 開頭，見 §12.6。
2. **物件儲存走 `BlobStore` 介面**，不直接呼叫 SDK：

   ```go
   type BlobStore interface {
       PresignPut(ctx context.Context, key string, size int64, sha256 []byte, ttl time.Duration) (PresignedRequest, error)
       PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error)
       Stat(ctx context.Context, key string) (BlobInfo, error)
       Delete(ctx context.Context, key string) error
       List(ctx context.Context, prefix string, fn func(BlobInfo) error) error
   }
   ```

   `PresignedRequest` 包含 method、URL 與**必須原樣送出的 header**：PUT 把 `Content-Length` 與 block hash 納入簽章，物件儲存會拒絕大小或內容不符的上傳，所以 Block Service 回給客戶端的上傳資訊必須連同這些 header 一起傳回。介面定義在 `internal/blobstore`。

   實作兩個，以 `DBX_BLOB_BACKEND` 切換：
   - `s3`（minio-go，本地 MinIO 用）：query string 形式的 presigned URL，簽入 `x-amz-checksum-sha256`（base64）。
   - `gcs`（`cloud.google.com/go/storage` 做 `Stat` / `Delete` / `List`）：**PUT 不用 query string 形式的 signed URL**，因為那種形式的 payload 是 `UNSIGNED-PAYLOAD`，GCS 只能驗 MD5 / CRC32C、驗不了 SHA-256。改由伺服器簽好 header 形式的 V4 請求（`GOOG4-RSA-SHA256`）：canonical request 的 payload hash 與簽入的 `x-goog-content-sha256` 都是 block hash（小寫 hex），回給客戶端的 header 是 `Authorization`、`x-goog-date`、`x-goog-content-sha256`、`Content-Length`。GCS 收到時以 body 的 SHA-256 驗證簽章，內容不符就拒絕，「物件存在 = 內容已驗證」的不變量不變（§4.2）。header 形式的有效期由 `x-goog-date` 起算的時間窗口決定，不能任意指定；`URLTTL` 不可超過它。GET 維持 query string 形式的 signed URL（客戶端本來就驗 hash）。
   - **只能用單次 PUT**：GCS 的 resumable upload 會忽略 `x-goog-content-sha256`，改用它就會悄悄失去內容驗證。block 最大 16 MB，不需要 resumable。
   - gcs 的整合測試（`DBX_TEST_GCS_BUCKET` / `DBX_TEST_GCS_SIGNER`；fake-gcs-server 不驗簽章，不能代替）對真實 bucket 驗證：內容、長度不符或拿掉 `x-goog-content-sha256` 時 GCS 回 403（內容不符為 `SignatureDoesNotMatch`，代表 GCS 以 body 的 SHA-256 重算簽章）且物件不存在；`signBlob` 產生的 RSA 簽章可用於 Authorization header；簽好 14 分鐘的請求可用、20 分鐘的被拒（`gcs.MaxPutTTL` = 15 分鐘）。
   - 每個簽章都是一次 `signBlob` 呼叫，Block Service 以最多 32 個並行簽 `NEED_BLOCKS` 與 `GetBlockURLs` 的整批請求。

   不採用 GCS 的 S3 相容模式，因為它需要 HMAC 金鑰，與 Workload Identity 無金鑰的做法衝突。
   **注意**：在 Workload Identity 下簽 GCS 請求要透過 IAM `signBlob`（每個 block 一次呼叫），服務帳號需要對自己有 `roles/iam.serviceAccountTokenCreator`；`NEED_BLOCKS` 一次最多 1,000 個上傳請求，簽章時要限制並行數並留意 IAM Credentials API 的配額。
3. **presigned URL 的 host 要讓客戶端連得到**：本地服務在容器內用 `minio:9000` 存取 MinIO，但簽給 host 上客戶端的 URL 必須是 `localhost:9000`（簽章包含 host，簽完不能改）。因此 s3 實作分成「內部 endpoint」與「公開 endpoint」兩個設定，用公開 endpoint 建立的 client 簽 URL。
4. **單一 binary、多角色**：`server api`、`server notify`、`server worker versions|gc|reconcile|all [--once]`、`server migrate up`。所有環境用同一個 image。
5. **健康檢查與優雅關閉**：
   - `/healthz`（liveness，只檢查行程本身）、`/readyz`（readiness，檢查 DB / Redis 連得到）。
   - 收到 SIGTERM 後先標記 not ready，再停止接新請求、等進行中的請求完成。
   - notify 服務關閉前送 `{"type":"reconnect"}` 給所有客戶端，客戶端隨機延遲 0–10 秒後重連，避免同時湧入；`terminationGracePeriodSeconds: 60`。
6. **Pod 無本地狀態**：不依賴本地磁碟，隨時可被重新排程。
7. **日誌輸出 stdout JSON**（`log/slog`），等級欄位用 `severity`，Cloud Logging 可直接解析；本地可設 `DBX_LOG_FORMAT=text`。
8. **Tracing 用 OTLP 匯出**，endpoint 由環境變數指定：本地送到 Jaeger，GCP 送到 OTel Collector 再轉 Cloud Trace。
9. **只用 Cloud SQL 支援的 PostgreSQL 功能**，不依賴 Cloud SQL 不提供的 extension。

### 12.3 本地開發環境

`deploy/compose.yaml` 大致結構（實際檔案為準）：

```yaml
services:
  postgres:
    image: postgres:16
    environment: { POSTGRES_USER: dbx, POSTGRES_PASSWORD: dbx, POSTGRES_DB: dbx }
    ports: ["5432:5432"]
    volumes: [pgdata:/var/lib/postgresql/data]
    healthcheck: { test: ["CMD", "pg_isready", "-U", "dbx"], interval: 2s }
  redis:
    image: redis:7
    ports: ["6379:6379"]
  minio:                 # 官方 image 已停止發佈，改用 Bitnami 凍結的 legacy 版（固定版本）
    image: bitnamilegacy/minio:2025.7.23-debian-12-r5
    environment: { MINIO_DEFAULT_BUCKETS: dbx-blocks }   # 啟動時建立 bucket
    ports: ["9000:9000", "9001:9001"]
    volumes: [miniodata:/bitnami/minio/data]
  migrate:               # 跑完 migration 後結束
    build: { context: .., dockerfile: Dockerfile }
    command: ["migrate", "up"]
    depends_on: { postgres: { condition: service_healthy } }
  api:
    build: { context: .., dockerfile: Dockerfile }
    command: ["api"]
    env_file: ../.env
    ports: ["8443:8443", "8080:8080"]      # gRPC、HTTP（REST / healthz）
    depends_on: { migrate: { condition: service_completed_successfully } }
    profiles: ["app"]
  notify:
    build: { context: .., dockerfile: Dockerfile }
    command: ["notify"]
    ports: ["8081:8081"]
    profiles: ["app"]
  worker:
    build: { context: .., dockerfile: Dockerfile }
    command: ["worker", "all"]
    profiles: ["app"]
  # profile "obs"：otel-collector、jaeger、prometheus、grafana
volumes: { pgdata: {}, miniodata: {} }
```

**兩種開發模式**：

| 模式 | 指令（規劃） | 用途 |
|------|--------------|------|
| 只起依賴，服務在 host 執行 | `make deps` + `go run ./cmd/server api` | 日常開發，改完程式立即重跑、方便除錯 |
| 全部在容器內 | `make up`（`--profile app`） | 驗證 image 與整體行為、跑 e2e 測試 |

**客戶端在 host 上原生執行，不放進容器**，因為它要監看真實的檔案系統事件。模擬多裝置時，用不同的設定目錄與同步資料夾啟動多個 instance：

```sh
go run ./cmd/client --config-dir .dev/clientA sync ~/sync-test/A
go run ./cmd/client --config-dir .dev/clientB sync ~/sync-test/B
```

**WSL 注意事項**：repo 放在 WSL 的 Linux 檔案系統（`~/project/dropboxlike`），不要放在 `/mnt/c`。
- inotify 收不到 Windows 端對 `/mnt/c` 的修改，而且 `/mnt/c` 的 I/O 很慢。**同步測試資料夾要放在 WSL 的 Linux 檔案系統**（如 `~/sync-test/`）。
- 要測 Windows 行為（檔案鎖、大小寫、保留檔名），在 Windows 上直接執行 `client.exe`，連到 WSL 中的服務（`localhost` 可互通）。
- 在 Windows 端可用 `\\wsl.localhost\Ubuntu-24.04\home\wei\project\dropboxlike` 存取，或用 VS Code 的 WSL 擴充套件開啟。

**e2e 測試**沿用同一份 compose：CI 中 `docker compose --profile app up -d`，再由測試程式啟動多個客戶端執行情境。

### 12.4 Container image

- Multi-stage `Dockerfile`：先以 `node` image 建置 Web 前端（`web/dist`，M5b），再以與 `go.mod` 相同版本的 `golang` image 建置（`CGO_ENABLED=0`，embed `web/dist`）；執行階段使用 `gcr.io/distroless/static:nonroot`。
- 一個 image 對應所有伺服器角色，以 git commit SHA 為 tag，不使用 `latest`。
- 以非 root 執行，root filesystem 設為唯讀。
- 客戶端不打包成 container，另以 GoReleaser 產出各平台執行檔。

### 12.5 GKE 部署架構

本節是 staging / prod 的目標架構，延後到 M7 實作；M6 只做 demo（§12.7、§12.8）。

```mermaid
flowchart LR
    C[桌面客戶端 / 瀏覽器] -->|HTTPS / gRPC / WSS| LB[Cloud Load Balancing<br/>GKE Gateway + Cloud Armor]
    C -->|signed URL 直傳| GCS[(Cloud Storage<br/>blocks bucket)]

    subgraph GKE["GKE（regional, Autopilot）"]
        API[api Deployment<br/>+ Cloud SQL Proxy sidecar]
        NT[notify Deployment]
        CJ[worker Deployment<br/>GC / 版本清理 / 對帳]
        MJ[migrate Job]
    end

    LB --> API
    LB --> NT
    API --> SQL[(Cloud SQL<br/>PostgreSQL HA)]
    API --> MR[(Memorystore<br/>Redis)]
    NT --> MR
    API -->|簽 URL / Stat| GCS
    CJ --> SQL
    CJ --> GCS
    MJ --> SQL
```

重點設定：

- **路由**：Gateway API。`api.<domain>` 走 `GRPCRoute`，`notify.<domain>` 走 WebSocket，`www.<domain>` 走 Web 前端。
- **gRPC**：負載平衡器到後端要使用 HTTP/2（Service 設 `appProtocol: kubernetes.io/h2c`）。
- **WebSocket**：負載平衡器預設 backend timeout 是 30 秒，會切斷長連線。必須用 `GCPBackendPolicy` 把 `timeoutSec` 設為 3600；客戶端仍每 30 秒送 ping。
- **擴展**：api 依 CPU 做 HPA；notify 先依 CPU / 記憶體，之後改用 Managed Prometheus 的「在線連線數」自訂指標。
- **高可用**：每個 Deployment 設 PodDisruptionBudget 與跨 zone topology spread。
- **Cloud SQL 連線**：private IP + Cloud SQL Auth Proxy 以 native sidecar 執行，應用程式仍連 `127.0.0.1:5432`，與本地設定方式相同。每個 pod 的 pgx 連線池設上限，總連線數逼近 Cloud SQL 上限時再加 PgBouncer。
- **GCS bucket**：uniform bucket-level access；開啟 soft delete（保留 7 天）作為誤刪保護；不設定 lifecycle 自動刪除，block 的刪除只由 GC 負責。需要時可用 CMEK 加密。
- **環境隔離**：staging 與 prod 分別使用不同的 GCP project。
- **CI/CD**：GitHub Actions 透過 Workload Identity Federation 登入 GCP（不存服務帳號金鑰）→ build 並 push 到 Artifact Registry → 執行 migrate Job → `kubectl apply -k deploy/k8s/overlays/<env>`（之後可改用 Cloud Deploy 或 Argo CD）。
- **為什麼用 Kustomize 不用 Helm**：只有一個應用程式、不需要對外發佈 chart，Kustomize 的 base + overlay 足夠，也比較好讀。
- **Demo 環境**：少數人試用時用 `overlays/demo`（zonal Standard + Spot、叢集內 PostgreSQL / Redis、不建負載平衡器），見 §12.7。
- **上 GKE 前的驗證（選用）**：`deploy/k8s/overlays/local` 搭配 kind，在本地叢集以 MinIO / Postgres container 套用同一套 manifests，先抓 manifest 錯誤。

**選用 GCP 代管服務對其他章節的影響**（已反映在對應章節）：
- §10.2 的 PG failover 由 Cloud SQL regional HA 負責，不需自建 Patroni。
- §10.4 的備份使用 Cloud SQL 自動備份 + point-in-time recovery，不需自建 pgBackRest；GCS 物件本身已跨 zone 冗餘。
- Cloud SQL 不支援 Citus（§5.3）。資料庫擴展路徑為：Cloud SQL 垂直擴充 + 讀副本 → 單一實例不夠時，改用 AlloyDB，或在應用層依 `ns_id` 分片到多個 Cloud SQL 實例（以 `ns_id → shard` 對照表路由）。

### 12.6 設定變數

| 變數 | 本地 | GKE |
|------|------|-----|
| `DBX_DATABASE_URL` | `postgres://dbx:dbx@postgres:5432/dbx` | `postgres://dbx@127.0.0.1:5432/dbx`（經 Auth Proxy，IAM 驗證） |
| `DBX_REDIS_URL` | `redis://redis:6379` | Memorystore 位址（開啟 TLS 與 AUTH） |
| `DBX_BLOB_BACKEND` | `s3` | `gcs` |
| `DBX_BLOB_BUCKET` | `dbx-blocks` | `dbx-<env>-blocks` |
| `DBX_BLOB_ENDPOINT` | `http://minio:9000` | （不需要） |
| `DBX_BLOB_PUBLIC_ENDPOINT` | `http://localhost:9000` | （不需要） |
| `DBX_BLOB_REGION` | `us-east-1` | （不需要） |
| `DBX_BLOB_ACCESS_KEY` / `DBX_BLOB_SECRET_KEY` | `.env`（同時作為 MinIO root 帳密） | （不需要，使用 Workload Identity） |
| `DBX_BLOB_SIGNER` | （不需要） | 簽章用的服務帳號 email（通常就是 pod 的 Workload Identity 帳號，對自己有 `serviceAccountTokenCreator`；§12.2） |
| `DBX_JWT_SIGNING_KEY` | `.env` | Secret Manager |
| `DBX_OTEL_ENDPOINT` | `otel-collector:4317`（obs profile） | 叢集內 OTel Collector |
| `DBX_LOG_FORMAT` | `text` | `json`（預設） |
| `DBX_LOG_LEVEL` | `info` | `info` |
| `DBX_HTTP_ADDR` | 依角色：api `:8080`、notify `:8081`、worker `:8082` | 同左 |
| `DBX_GRPC_ADDR` | api `:8443`（本地為明文 h2c） | `:8443`（TLS 在 Gateway 終結，後端 h2c） |
| `DBX_DEFAULT_QUOTA_BYTES` | `1099511627776`（1 TiB） | 依方案 |
| `DBX_WEB_URL` | `http://localhost:8080` | `https://www.<domain>`（Web 的公開網址；Device Authorization Grant 的 `verification_uri` 以它開頭，§9.2。空白 = 只回 `/device`） |
| `DBX_SHUTDOWN_DRAIN` | `0s` | `5s`（SIGTERM 後先讓 `/readyz` 失敗、繼續服務，等負載平衡器摘除） |
| `DBX_SHUTDOWN_TIMEOUT` | `25s` | `25s`（需小於 `terminationGracePeriodSeconds` 減掉 drain） |
| `DBX_WEB_NOTIFY_URL` | `ws://localhost:8081` | `wss://notify.<domain>`（api 經 `/api/web/config` 告訴前端；也加進 CSP 的 `connect-src`；空白 = Web 不連 notify，改輪詢） |
| `DBX_WEB_ORIGINS` | `localhost:8080,localhost:5173` | `www.<domain>`（notify 接受的瀏覽器 `Origin`，逗號分隔的 host 樣式；空白 = 不接受瀏覽器連線） |

各角色需要的變數：api 需要 DB、Redis、物件儲存、JWT（以及選用的 `DBX_WEB_NOTIFY_URL`）；notify 另讀 `DBX_WEB_ORIGINS`；**notify 需要 DB（檢查 namespace 權限、讀最新 seq）、Redis、JWT**；worker 需要 DB 與物件儲存；migrate 只需要 DB。

`.env.example` 的 host 位址是給「服務在 host 上執行」用的（`localhost`）；`make up` 啟動的容器在 `deploy/compose.yaml` 中覆寫成容器內位址（`postgres`、`redis`、`minio`），但 `DBX_BLOB_PUBLIC_ENDPOINT` 仍是 `http://localhost:9000`。

### 12.7 Demo 環境（`overlays/demo`）

給少數幾個人試用、展示用的最低成本環境。**和 staging / prod 用同一個 image、同一份 `deploy/k8s/base`**，差異只在 overlay 與 Terraform 變數；程式碼不為 demo 分支。§12.5 描述的是正式環境，demo 刻意放棄高可用與部分防護換取成本。

| 元件 | staging / prod（§12.5） | demo |
|------|--------------------------|------|
| GCP project | 各環境獨立 | 獨立的 demo project（與 dev 的測試 bucket 分開） |
| 叢集 | Autopilot、regional | **GKE Standard、zonal**（每個帳單帳戶第一個叢集的管理費由免費額度抵掉）；一個 node pool，1～2 台 `e2-medium` **Spot**，開機磁碟 30 GB `pd-standard` |
| PostgreSQL | Cloud SQL regional HA + Auth Proxy | **叢集內 `postgres:16` StatefulSet**，10 GB PD（與 `overlays/local` 共用同一份 manifest）；`DBX_DATABASE_URL` 指向 `postgres:5432`，密碼放 Secret Manager（由部署腳本讀出、寫成 k8s Secret，見 §12.8） |
| PostgreSQL 備份 | Cloud SQL 自動備份 + PITR | CronJob 每日 `pg_dump` 上傳到 GCS（Workload Identity），保留 7 天 |
| Redis | Memorystore Standard | **叢集內 `redis:7`**，不持久化（Redis 本來就可丟失，§3、§10.2） |
| 物件儲存 | GCS | GCS（同樣用 `gcs` backend，單一 region bucket） |
| 入口 / TLS | GKE Gateway + Google-managed 憑證 | **不建負載平衡器**，見下方「入口」 |
| Cloud Armor | 有 | 無（限流仍在應用程式內） |
| 副本 | api / notify 有 HPA，PDB、跨 zone topology spread | api / notify / worker 各 1 個；不設 HPA；**不設 PDB**（單一副本的 PDB 會擋住節點 drain） |
| 可觀測性 | Managed Prometheus、Cloud Trace、Cloud Logging | Cloud Logging（免費額度內）；Managed Prometheus 抓取間隔放寬到 60 秒或不啟用；不開 tracing |
| migrations、image | migrate Job、Artifact Registry | 同左 |

**入口**：Web 前端必須在安全環境（HTTPS 或 `localhost`）執行——`crypto.subtle`（block hash）與 `navigator.locks`（refresh 序列化，§7.9）在一般 HTTP 頁面不存在；桌面客戶端走明文 h2c 雖然能連，但 token 會明文經過網路。所以不建負載平衡器時，入口只用以下兩種之一：

1. **`kubectl port-forward`（預設）**：只給操作者自己展示。轉發 api 的 `8080`（Web / REST）、`8443`（gRPC）與 notify 的 `8081`；`localhost` 本身就是安全環境。設定值與本地相同：`DBX_WEB_URL=http://localhost:8080`、`DBX_WEB_NOTIFY_URL=ws://localhost:8081`、`DBX_WEB_ORIGINS=localhost:8080`。
2. **Cloudflare Tunnel（選用，要給別人連時；M6 不做）**：叢集內一個 `cloudflared` Deployment 主動往外連，不需要公開 IP 與憑證管理；需要一個放在 Cloudflare 的網域。`www.` / `api.` / `notify.<demo-domain>` 分別對應 api 的 HTTP、api 的 gRPC 與 notify。Cloudflare 會帶 `X-Forwarded-Proto: https`，Web session cookie 因此設 `Secure`。WebSocket 的閒置上限 100 秒，客戶端每 30 秒 ping 不受影響。**gRPC 經 tunnel（origin 為 h2c）尚未驗證**，採用前先用 `bin/client` 實測。

兩種方式都不經過入口傳 block：presigned URL 直連 GCS。GCS bucket 的 CORS（§7.9）要加入 demo 的 Web 來源（`http://localhost:8080` 或 `https://www.<demo-domain>`）。

**閒置時**：node pool 縮到 0（`gcloud container clusters resize --num-nodes 0`），PD 與 GCS 保留，費用只剩儲存；要 demo 時再縮回 1。

**限制**（只適合展示，不放真實用戶資料）：
- 不是高可用：Spot 節點被回收時所有服務中斷約一兩分鐘（PD 在同一 zone 重新掛載，資料不丟；客戶端會重試並在重連後以 `ListChanges` 補齊）。
- PostgreSQL 的 RPO 是一天（每日 `pg_dump`），不是 §10.4 的 15 分鐘。
- 沒有 Cloud Armor，只靠應用程式內的限流。

**估計月費**（2026-12 以 Cloud Billing Catalog API 查到的牌價計算，每月 730 小時；Spot 價格 Google 最多每 30 天調整一次，免費額度不在 API 中，依官方說明）：

| 項目 | us-central1 | asia-east1 |
|------|-------------|------------|
| GKE Standard zonal 管理費（$0.10 / 小時） | 0（每個帳單帳戶每月 $74.40 免費額度） | 0 |
| `e2-medium` Spot 節點（計費為 1 vCPU + 4 GB），每台 | 14.7 | 15.1 |
| 節點外部 IP（Spot VM $0.0025 / 小時），每台 | 1.8 | 1.8 |
| 節點開機磁碟：**改成 30 GB `pd-standard`**（GKE 預設 100 GB `pd-balanced` 要 $10 / 台） | 0～1.2 | 0～1.2 |
| PostgreSQL PD 10 GB `pd-balanced`（$0.10 / GB） | 1 | 1 |
| GCS（us 區前 5 GB 免費，之後 $0.02 / GB；對外流量前 100 GB 免費）、Artifact Registry、Secret Manager、Logging | ≈ 0～2 | ≈ 0～2 |
| 入口（port-forward / Cloudflare Tunnel） | 0（tunnel 另需網域，約 $10 / 年） | 0 |
| **合計：1 台節點** | **約 18～21** | **約 18～21** |
| **合計：2 台節點** | **約 35～39** | **約 36～40** |

一台 `e2-medium` 的可配置量約 0.94 vCPU / 2.8 GB，扣掉 GKE 系統 Pod（kube-dns、logging agent 等）後要放下 api / notify / worker / PostgreSQL / Redis 很緊；先用 1 台並把各 Pod 的 requests 設小，排不下再加第 2 台（或改 1 台 `e2-standard-2` Spot，約 $29）。

上表是 24 小時整月開著（730 小時）的費用。實際按秒計費：一台 Spot 節點連外部 IP 每小時約 $0.023；節點縮到 0 時，節點、外部 IP 與開機磁碟都不收費，只剩 PostgreSQL 的 PD（$1 / 月）與 GCS 儲存量，GKE 管理費照算但由免費額度抵掉。以 1 台節點、us-central1 換算：

| 使用方式 | 節點時數 / 月 | 月費（USD，約） |
|----------|---------------|-----------------|
| 24 小時不關 | 730 | 18～21 |
| 平日每天 8 小時 | ~176 | 5～6 |
| 每週 demo 一次、每次 3 小時 | ~13 | 1.5～2 |
| 完全不開 | 0 | ~1 |

縮回 1 台後要等 3～5 分鐘（節點開機 + Pod 就緒），demo 前先開。Spot 可能在 demo 中途被回收；重要場合可臨時改用一般節點（`e2-medium` 每小時約 $0.034）。

節點、外部 IP 與 PD 依「開著多久 / 配置多大」計費，和用量無關，是主要的固定成本；GCS（儲存量、請求數、超過免費額度後對外流量約 $0.12 / GB）、Logging、Managed Prometheus（$0.06 / 百萬樣本）才依用量計費，demo 規模下趨近於零。

對照：照 §12.5 的規格開一套環境，us-central1 約 $240 / 月、asia-east1 約 $260 / 月。其中 Cloud SQL HA 1 vCPU / 3.75 GB 約 $102（兩區同價），Memorystore Standard 1 GB 約 $47（台灣 $59），Autopilot Pod 約 $58（台灣 $67），全球 LB 轉發規則 $18，Cloud Armor 約 $8。

**升級到 staging / prod**：換 overlay 與 Terraform 變數（啟用 Cloud SQL、Memorystore、Gateway、Cloud Armor），改 `DBX_DATABASE_URL`、`DBX_REDIS_URL`、`DBX_WEB_*`；demo 的資料庫可以用 `pg_dump` 匯入 Cloud SQL，GCS 物件沿用（或跨 bucket 複製）。若不想自己維護 PostgreSQL 備份，折衷方案是 Cloud SQL Enterprise 版的 `db-f1-micro`（非 HA，$0.0105 / 小時約 $7.7 / 月加磁碟 $0.17 / GB，不用時可停機只收磁碟費）——注意新建執行個體的預設版本是 Enterprise Plus，不支援共用核心；`max_connections` 約 25，各角色的 pgx 連線池加總要低於它。

### 12.8 Kubernetes manifests 與部署流程（M6）

M6 只做 demo（§12.7）與驗證 manifest 用的 `overlays/local`（kind）；staging / prod（Cloud SQL、Memorystore、Gateway、Cloud Armor、HPA / PDB、CI 自動部署、tracing）延後到有真實用戶之前（M7）。

```
deploy/k8s/
├── base/                  api / notify / worker Deployment + Service、migrate Job、ServiceAccount、ConfigMap dbx-config
├── components/
│   ├── postgres/          postgres:16 StatefulSet（10 GB PVC）；local 與 demo 共用
│   ├── redis/             redis:7，不持久化；在 dbx-config 加上 DBX_REDIS_URL
│   ├── minio/             MinIO（只有 local）；在 dbx-config 加上 s3 的設定
│   └── pg-backup/         每日 pg_dump 上傳 GCS 的 CronJob（只有 demo）
└── overlays/
    ├── local/             kind：上面全部 + 開發用的 Secret（值與 .env.example 相同）
    └── demo/              GKE：postgres、redis、pg-backup；GCP 相關名稱從 gcp.env 讀入
deploy/terraform/demo/     demo 的 GCP 資源（state 存在本地，不 commit）
deploy/k8s/deploy.sh       render → 換 image → 先跑 migrate Job → 套用其餘資源 → 等 rollout
deploy/k8s/forward.sh      port-forward api 8080 / 8443、notify 8081（local 另有 minio 9000）
deploy/smoke.sh            兩個裝置經 port-forward 同步的煙霧測試
```

- **image**：base 寫 `image: dbx-server`，`deploy.sh` 在 render 後換成實際的 image（local：`dbx-server:<sha>` 經 `kind load`；demo：Artifact Registry 的 `<repo>/server:<sha>`）。
- **migrate**：Job 不可變更，所以 `deploy.sh` 先刪掉舊的 `dbx-migrate` Job、只套用它、等它完成，再套用其餘資源。舊版 pod 在 migration 跑完到 rollout 結束之間仍在服務，所以 migration 必須與前一版程式相容（只加不刪；刪欄位分兩次部署）。
- **Secrets**：local 由 kustomize `secretGenerator` 產生（開發用的值）。demo 不用 Secret Manager CSI driver（它掛的是檔案，而程式只讀環境變數）：Terraform 產生隨機的 PostgreSQL 密碼與 JWT 金鑰存進 Secret Manager，`deploy.sh` 用 `gcloud secrets versions access` 讀出後 `kubectl apply` 成 `dbx-secrets`（`DBX_DATABASE_URL`、`DBX_JWT_SIGNING_KEY`）與 `dbx-postgres`（`POSTGRES_PASSWORD`）。這兩個值也會在 Terraform 的本地 state 裡，state 檔不 commit。
- **GCP 名稱**：overlay 不寫死 project。`make demo-config` 把 `terraform output` 寫成 `overlays/demo/gcp.env`（不 commit），kustomize 的 `replacements` 把它填進 `dbx-config`（bucket、signer）與 ServiceAccount 的 `iam.gke.io/gcp-service-account` annotation。
- **Workload Identity**：KSA `dbx-server` → GSA `dbx-server`（blocks bucket 的 `storage.objectAdmin`、對自己的 `serviceAccountTokenCreator`）；KSA `dbx-backup` → GSA `dbx-backup`（只能寫 backups bucket）。節點用專屬的 GSA（log / metric 寫入、Artifact Registry 讀取），不用 Compute Engine 預設帳號。
- **安全設定**：所有 pod 以非 root、唯讀 root filesystem、`drop: [ALL]`、`seccompProfile: RuntimeDefault` 執行；`terminationGracePeriodSeconds` api / worker 40 秒、notify 60 秒（§12.2）。
- **第一次建立 demo**：
  1. 建一個有帳單的 GCP project（`gcloud projects create` + 連結帳單帳戶），`gcloud auth login` 與 `gcloud auth application-default login`。
  2. `cd deploy/terraform/demo`，複製 `terraform.tfvars.example` 為 `terraform.tfvars` 填入 `project_id`，`terraform init && terraform apply`（建立 node pool 時就有 1 台節點在計費）。
  3. `make demo-config demo-creds demo-deploy`，另開一個終端機 `make demo-forward`（先 `make down`），然後 `make smoke`，瀏覽器開 `http://localhost:8080`。
  4. 不用時 `make demo-stop`，要用前 `make demo-start`（3～5 分鐘）。整個拆掉是 `terraform destroy`：先確認資料不需要了，`kubectl delete namespace dbx` 讓 PostgreSQL 的 PD 隨 PVC 刪除（直接刪叢集的話 PD 會留下來繼續計費），再 destroy。
- **完成標準（M6）**：`make kind-up && make k8s-forward` 後 `deploy/smoke.sh` 通過；demo 上 `make demo-deploy && make demo-forward` 後同一個 smoke 通過，並在瀏覽器（`http://localhost:8080`）完成上傳 / 下載（驗證 GCS 的 CORS 與簽章）。CI 以 kind 跑同一個 smoke。

---

## 13. 專案結構與里程碑

### 13.1 Repo 結構（Go monorepo）

```
dropboxlike/
├── cmd/
│   ├── server/            # 所有服務的進入點（以子命令啟動不同角色）
│   ├── client/            # 桌面 daemon
│   └── admin/             # 營運 CLI（對帳、修復、查詢）
├── internal/
│   ├── config/            # 讀取 DBX_* 環境變數
│   ├── logging/           # slog（JSON 時等級欄位為 severity）
│   ├── lifecycle/         # /healthz、/readyz、SIGTERM 優雅關閉
│   ├── database/          # pgx 連線池、執行 migration
│   ├── blobstore/         # BlobStore 介面；s3/（MinIO）、gcs/（M6）
│   ├── chunker/           # FastCDC 實作
│   ├── hashing/
│   ├── syncengine/        # Planner、三棵樹比對、操作佇列
│   ├── watcher/           # fsnotify 封裝 + 定期掃描
│   ├── localdb/           # 客戶端 SQLite 存取
│   ├── metadata/          # Metadata Service
│   ├── blockstore/        # Block Service
│   ├── notify/            # Notification Service
│   ├── auth/
│   ├── metrics/           # Prometheus 指標定義（M5a）
│   └── worker/            # GC、版本清理、對帳（M5a）
├── proto/                 # protobuf 定義
├── migrations/            # SQL migrations（goose，嵌入 server binary）
├── web/                   # Web 前端（M5b：React + Vite SPA，build 結果 embed 進 api）
├── deploy/
│   ├── compose.yaml       # 本地開發（§12.3）
│   ├── k8s/
│   │   ├── base/          # Deployment、Service、CronJob、Job 等共用 manifests
│   │   └── overlays/      # local（kind）、demo（§12.7）、staging、prod
│   └── terraform/         # GCP 資源：VPC、GKE、Cloud SQL、Memorystore、GCS、IAM、Artifact Registry
├── Dockerfile             # 伺服器 image（所有角色共用）
├── Makefile               # deps / up / down / test / migrate 等
├── .env.example           # 本地設定範本（.env 不 commit）
├── test/
│   └── e2e/               # 多客戶端同步情境測試
└── docs/
    └── design.md
```

主要依賴：`grpc-go`、`pgx`、`go-redis`、`minio-go`（本地 MinIO）、`cloud.google.com/go/storage`（GCS）、`fsnotify`、`modernc.org/sqlite`（純 Go，免 CGO 方便跨平台編譯）、`klauspost/compress/zstd`。

### 13.2 里程碑

| 里程碑 | 範圍 | 完成標準 |
|--------|------|----------|
| **M0：開發環境** | `compose.yaml`、`Dockerfile`、Makefile、`.env.example`、`BlobStore` 介面（s3 實作）、migration 框架、CI 跑測試 | `make up` 一個指令起整套環境；`/readyz` 回 200 |
| **M1：單裝置上傳下載** | chunker、Block Service、Metadata 基本 CRUD（CommitFile / CreateFolder / ListFolder / MoveFile / DeleteFile）、AuthService（帳密 + JWT / refresh）、客戶端 CLI（`register` / `login` / `upload` / `ls` / `download`，單向推送與下載，尚無 daemon 與本地 SQLite） | 在 compose 環境上傳 10 GB 資料夾後，在另一個客戶端 `ListFolder` + 下載，內容 hash 完全一致 |
| **M2：多裝置同步** | Journal、ListChanges、Notification、Watcher、三棵樹 Planner、daemon（§7.8）；因為 daemon 會傳播刪除，基本的衝突副本與大量刪除保護一併在 M2 實作 | 兩台裝置互相新增 / 修改 / 刪除 / 改名，P95 < 2 秒收斂 |
| **M3：衝突與版本** | 衝突情境完整覆蓋、版本歷史、回收站（§6.7）、大量刪除的確認流程（§7.8）；`.syncignore` 與選擇性同步（§7.5、§7.7） | e2e 測試覆蓋 §6.4 所有衝突情境，零資料遺失；被忽略或未選取的檔案不上傳、不被刪除 |
| **M4：分享資料夾** | shared namespace、掛載（§8.1）、權限、多 namespace 同步與訂閱（§8.4）、viewer 唯讀規劃 | 3 個用戶在共享資料夾協作，權限正確 |
| **M5a：營運** | 版本清理與 block GC worker、對帳（§10.3）、`journal_floor`（§5.3）、裝置管理與即時撤銷（§9.1）、取消分享（§8.1）、角色快取（§8.2）、Prometheus 指標與告警規則（§11.4）、admin CLI（§13.4） | worker 在 e2e 中清掉過期版本與 block 且不刪到任何仍被引用的內容；撤銷的裝置立即被拒；取消分享後 owner 不重傳、成員保留改過的檔案 |
| **M5b：Web** | REST gateway（grpc-gateway）、Web session（HttpOnly cookie）、Web 前端（React + Vite + shadcn/ui + TanStack Query，build 結果以 Go embed 由 api 提供，同一個 image）、瀏覽器端 FastCDC 上傳、notify 的瀏覽器認證（§7.9） | 在瀏覽器完成瀏覽 / 上傳 / 下載 / 改名 / 刪除 / 版本還原 / 回收站 / 分享 / 裝置撤銷；上傳的 block 與桌面客戶端去重 |
| **M5c：客戶端與邀請** | 邀請 / 接受流程（§8.1）、Device Authorization Grant（§9.2）、keychain（§9.3）；客戶端頻寬限速與下載續傳（§7.6） | 新成員必須接受邀請才掛載；桌面客戶端不輸入密碼即可在瀏覽器核准登入；中斷的大檔下載只補傳缺少的 block；可上線的 beta 版 |
| **M6：上 GCP（demo）** | `gcs` BlobStore 實作、Kustomize base 與 `overlays/local`（kind）/ `overlays/demo`、demo 的 Terraform、部署腳本與 smoke 測試（§12.7、§12.8） | kind 與 demo 都通過 smoke 測試，demo 上可用瀏覽器上傳下載；CI 以 kind 跑 smoke |
| **M7：正式環境**（延後） | staging / prod：Cloud SQL + Auth Proxy、Memorystore、GKE Gateway + 網域 + Cloud Armor、HPA / PDB、CI/CD 自動部署、OTel tracing、可對遠端環境執行的黑箱 e2e | staging 在 GKE 上通過黑箱 e2e |

### 13.3 測試策略

- **單元測試**：chunker（邊界穩定性）、Planner（以表格驅動測試窮舉三方比對組合）。
- **性質測試（property-based）**：隨機產生多台客戶端的操作序列（含離線、亂序、斷線），驗證最終所有裝置收斂且無內容遺失。這是同步系統最重要的測試。
- **故障注入**：在 e2e 環境中隨機殺掉服務、切斷網路、讓 Redis 失效。
- **跨平台 CI**：Linux / macOS / Windows 三個平台執行客戶端測試。

### 13.4 Admin CLI（M5a）

`cmd/admin` 給營運人員在叢集內（或本地）使用，直接連資料庫（`DBX_DATABASE_URL`），需要時連 Redis 與物件儲存（同一組 `DBX_*` 變數）。不經過 gRPC API，也不受用戶權限限制，所以只放在營運環境。

| 指令 | 用途 |
|------|------|
| `admin user show EMAIL` | 用戶 id、root namespace、配額與用量、裝置、所屬 namespace |
| `admin user set-quota EMAIL SIZE` | 改配額（`500GiB`、`1TiB` 或位元組數） |
| `admin user recompute-usage EMAIL` | 依 owner 的所有 namespace 中存在中檔案的最新版本重算 `used_bytes`（鎖住那些 namespace），修正漂移 |
| `admin device revoke DEVICE_ID` | 撤銷裝置（同 §9.1，需要 Redis 才能即時生效） |
| `admin ns show NS_ID` | 種類、owner、名稱、成員、項目數、`next_seq`、`journal_floor` |
| `admin job versions\|gc\|reconcile` | 立即執行一次 worker 工作並印出統計 |

輸出只有 id、email 與數字，不列檔名或路徑。

---

## 14. 風險與待決問題

| # | 風險 / 問題 | 影響 | 目前方案 / 待決 |
|---|-------------|------|-----------------|
| R1 | **大量小檔案效能**（如 `node_modules`，數十萬個 < 10 KB 的檔案） | 每個檔案一次 commit RPC，延遲累積 | 提供 `CommitBatch` RPC，一次提交最多 1,000 個檔案；小 block 上傳合併為單一請求 |
| R2 | **全域去重的隱私側通道** | 攻擊者可藉由「是否需要上傳」推測某檔案是否已存在於系統 | 已決定：**每用戶去重**（§4.2），儲存成本上升約 +20% |
| R3 | **熱門分享 namespace 寫入序列化** | 大型團隊資料夾的 journal seq 行鎖成為瓶頸 | 中型規模下預估單 namespace < 50 寫入/秒，可接受；必要時改為批次分配 seq 區段 |
| R4 | **時鐘偏差** | 依賴 mtime 判斷先後會出錯 | 版本先後只看伺服器 journal seq；mtime 僅用於本地變更偵測與顯示 |
| R5 | **Windows 檔案鎖與防毒軟體** | 下載寫入失敗、rename 失敗 | 重試 + 延後佇列；UI 顯示「等待檔案解除鎖定」 |
| R6 | **Journal 壓實與長期離線裝置** | 離線數月的裝置 cursor 過舊 | 回傳 `reset=true` 觸發 full resync；full resync 以三棵樹比對，不會誤刪本地修改 |
| R7 | **超大資料夾移動** | 單一 transaction 過大、鎖住過久 | 超過閾值改為非同步任務 |
| R8 | **客戶端 bug 造成大規模誤刪** | 資料遺失 | 大量刪除保護 + 回收站 30 天 + 伺服器端偵測異常刪除速率並暫停該裝置 |

### 待決問題

目前無待決問題。已決定事項：

- 去重範圍：**每用戶去重**（見 §4.2、R2）。
- 智慧同步 / 隨選下載：**不做**（見 §1.2）。
- Delta 同步粒度：**維持以 block（FastCDC，平均 4 MB）為單位**，不做更細的 rsync 式 delta。
