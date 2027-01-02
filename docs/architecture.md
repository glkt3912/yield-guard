---
purpose: 技術選定の背景・設計原則の説明
triggers: [architecture, design, why, clean architecture, gin, vite, cloudflare]
audience: all
token_weight: medium
---

# アーキテクチャ詳細

## 技術選定の背景（Why）

### Go / Gin

静的型付けによるコンパイル時エラー検出、シングルバイナリへのビルド、低メモリフットプリントが主な理由。
MLIT API への並列リクエストやキャッシュ処理でゴルーチンが有効に機能し、Python/FastAPI と比べて Cloud Run の最小インスタンスコストを抑えられる。
Gin は標準 `net/http` との互換性が高く、ミドルウェア合成が明瞭で、将来的な gRPC 移行コストが低い。

### Clean Architecture

外部 API（MLIT 不動産情報ライブラリ）への依存を `mlit/` パッケージに閉じ込め、ドメインロジックから切り離す目的で採用。
`domain/` パッケージのユニットテストが HTTP クライアントや外部通信なしに実行できるため、CI でのフィードバックが速い。
将来的に別の不動産データソースへ切り替える際も、`mlit/client.go` の実装を差し替えるだけでドメインロジックへの影響がない。

### React + Vite（SPA）on Cloudflare Workers

画面は単一ページで全てクライアント描画のため、SSR フレームワーク（旧 Next.js）は不要と判断し Vite の静的 SPA に移行した。
静的アセットは Cloudflare Workers Static Assets で配信し、サーバー処理が要る 2 点だけを小さな Worker（`frontend/worker/index.ts`）で担う:
`/api/*` を Cloud Run へプロキシして `X-Internal-Key` を付与すること、共有 URL（`/?totalPrice=...`）の OG メタを HTMLRewriter で書き換えること。
バックエンドとのインターフェース不整合は、swagger.json 由来の生成型（`api.generated.ts`）を主要型として直接使用し、フロント固有の手書き型も契約テスト（`types/__tests__/api-contract.ts`）で生成型と照合するため、`tsc --noEmit` でビルド時に検出できる。

### Cloud Run

GCE（常時起動 VM）や GKE（Kubernetes クラスター）と比べ、リクエストがないときはインスタンスがゼロになるサーバーレスモデルが、本プロジェクトのトラフィックパターン（日中ピーク、夜間ほぼゼロ）に適している。
コンテナイメージを直接デプロイできるため Kubernetes の運用知識が不要で、最小構成チームでも維持しやすい。
コールドスタートは数秒かかるが、不動産投資シミュレーションという用途ではユーザーが許容できる範囲内。

### OpenTelemetry + slog

OpenTelemetry SDK を使うことで、ベンダーロックインなしに GCP Cloud Trace へトレースを送信できる。将来的に Jaeger や Datadog へ切り替える場合もコード変更が最小限。
Go 標準ライブラリ `log/slog`（Go 1.21 で導入）を採用することで外部ロギングライブラリへの依存をゼロにし、構造化ログを標準的な方法で出力する。
Cloud Run の stdout ログが Cloud Logging に自動収集されるため、別途エージェントやサイドカーが不要。

---

## 投資計算フロー

```mermaid
flowchart LR
    Input["InvestmentInput\n（物件・ローン・賃料条件）"]
    AcqCost["取得コスト計算\n土地 + 建築費 + 諸費用率"]
    Loop["年次ループ\n（1年目〜保有年数）"]
    Depr["減価償却費\n定額法 / 法定耐用年数"]
    Interest["利息・元金返済\n元利均等返済計算"]
    Tax["所得税・住民税\n（課税所得 × 実効税率）"]
    Exit["出口戦略\n売却価格・譲渡所得税・手残り"]
    Result["InvestmentResult\n（利回り・DCF・デッドクロス年・Equity）"]

    Input --> AcqCost
    AcqCost --> Loop
    Loop --> Depr
    Loop --> Interest
    Depr --> Tax
    Interest --> Tax
    Tax --> Loop
    Loop --> Exit
    Exit --> Result
```

### 計算式サマリー

| 計算 | 式 |
|------|----|
| 表面利回り | `(月額賃料 × 12) / 総投資額` |
| 元利均等返済 | `P × r(1+r)^n / ((1+r)^n - 1)` |
| 減価償却（定額法） | `建築費 / 法定耐用年数` |
| デッドクロス | 元金返済額 > 減価償却費 となる最初の年 |
| 長期譲渡税率 | 20.315%（保有5年超） / 39.363%（5年以下） |

**法定耐用年数:** 木造 22年 / 軽量鉄骨 27年 / 重量鉄骨 34年 / RC造 47年

---

## デプロイフロー

```mermaid
graph TD
    PR["Pull Request / main push"]
    CI_BE["GitHub Actions\nBackend CI\n(golangci-lint / go test -race / go build)"]
    CI_FE["GitHub Actions\nFrontend CI\n(lint / tsc / vitest / build)"]
    CI_E2E["GitHub Actions\nE2E\n(Playwright / Chromium)"]
    Docker["Docker Build\n(マルチステージビルド)"]
    Compose["docker-compose up\n(backend :8080 + frontend :3000)"]
    Cloudflare["Cloudflare Workers Deploy\n(React SPA + API プロキシ)"]
    CloudRun["Cloud Run Deploy\n(Go/Gin バックエンド)"]
    Terraform["Terraform CI\n(Cloud Run provisioning)"]
    Dependabot["Dependabot\n(毎週月曜 JST)"]
    DepPR["依存パッケージ更新 PR\n(Go modules / npm)"]

    PR --> CI_BE
    PR --> CI_FE
    PR --> Terraform
    CI_BE --> Docker
    CI_FE --> Docker
    CI_FE --> CI_E2E
    Docker --> Compose
    CI_FE --> Cloudflare
    Docker --> CloudRun
    Dependabot --> DepPR
    DepPR --> CI_BE
    DepPR --> CI_FE
```

### CI ワークフロー詳細

| ワークフロー | トリガーパス | チェック内容 |
|---|---|---|
| Backend CI | `backend/**`, `backend-ci.yml` | `golangci-lint` / `go test -race` / `go build` |
| Frontend CI | `frontend/**`, `frontend-ci.yml` | `lint` / `tsc --noEmit` / `vitest run` / `build` / Cloudflare Workers デプロイ（main push のみ本番。PR プレビューは廃止） |
| E2E（Frontend CI内） | `frontend/**`, `frontend-ci.yml` | `playwright test`（PR: `@p1`+`@p2` のみ / main push: 全10件） |

Dependabot により Go modules・npm の依存パッケージが毎週月曜（JST）に自動更新される（エコシステムごとに1PR）。

---

## インフラ・セキュリティ

### サービスアカウント設計

SA（Service Account）を用途ごとに分離し、最小権限を実現している。

| SA | メール | 用途 | 主な権限 |
|---|---|---|---|
| deployer | `sa-yield-guard-prod-deployer@...` | GitHub Actions のバックエンドデプロイ専用 | `run.developer`, Artifact Registry `writer`（リポジトリ単位）, runtime SA への `serviceAccountUser`。IAM 管理権限は持たない（#885） |
| runtime | `sa-yield-guard-prod@...` | Cloud Run アプリ実行専用 | `secretmanager.secretAccessor`, `cloudtrace.agent`, `monitoring.metricWriter` |
| scheduler | `sa-yield-guard-prod-scheduler@...` | Cloud Scheduler が `/warm` を呼ぶときの OIDC トークン発行元（身元の証明にだけ使う） | なし |

**分離の背景**: 以前は CI/CD とランタイムが同一 SA を共有していた。`terraform apply` に必要な `projectIamAdmin` がランタイム SA にも付与されており、アプリ脆弱性経由で GCP プロジェクト全体を掌握できる権限昇格リスクがあった（Issue #188 対応）。

**scheduler SA の背景**: `/warm` は以前、共有キー（`X-Internal-Key`）で認証していた。そのためキーを Scheduler のジョブ定義に書く必要があり、tfstate に平文で残っていた。現在は、キーの代わりにこの SA 名義の Google 署名付きトークンで認証している（Issue #886、詳細は [security.md](security.md) の「/warm の OIDC 認証」）。

### Workload Identity Federation（WIF）

GitHub Actions → GCP 認証にパスワード不要の OIDC 連携を使用する。

```
GitHub Actions (OIDC token)
  → WIF Pool (github-pool-prod)
  → WIF Provider (github-provider)
  → impersonate deployer SA
```

- `SA_EMAIL` GitHub Secret: deployer SA のメールアドレスを設定
- `WIF_PROVIDER` GitHub Secret: WIF プロバイダーのリソース名を設定
- トークン交換は GitHub Environment（`production`、main ブランチ限定）に紐づくジョブだけに制限（`attribute_condition` で OIDC の `sub` を照合）。PR や main 以外のブランチからは GCP に入れない

### Terraform 状態管理

Terraform state は GCS バケット `yield-guard-tfstate`（prefix: `yield-guard/prod`）に保存。plan / apply は管理者が手元で実行するため、deployer SA には tfstate へのアクセス権を付与しない（#885、手順は [security.md](security.md) の「Terraform CI」）。

### Cloud Run 削除保護

`terraform/cloud_run.tf` で `deletion_protection = true` を設定している。`terraform destroy` の誤実行および Cloud Console からの手動削除を GCP API レベルでブロックする。削除が必要な場合は `false` に戻して `apply` してから `destroy` する。

---

## 観測基盤（OpenTelemetry + 構造化ロギング）

### スタック概要

| レイヤー | 実装 | パッケージ |
|---|---|---|
| トレース / メトリクス | OpenTelemetry Go SDK | `backend/internal/telemetry/setup.go` |
| HTTP スパン自動計装 | `otelgin` ミドルウェア | `go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin` |
| 構造化ログ | `slog` JSON ハンドラー（Cloud Logging 準拠） | `backend/internal/logger/logger.go` |
| ログ ↔ トレース相関 | slog ハンドラーが OTel SpanContext からトレースフィールドを注入 | 同上 |

### OTel シグナルフロー

```mermaid
flowchart LR
    subgraph Request
        Gin["Gin ルーター"]
        OtelGin["otelgin ミドルウェア\n（スパン開始・Context注入）"]
        Handler["ハンドラー\n（MLITクライアント等）"]
    end

    subgraph Telemetry["internal/telemetry"]
        TP["TracerProvider\n（sdktrace）"]
        MP["MeterProvider\n（sdkmetric）"]
    end

    subgraph Export["エクスポーター"]
        Stdout["stdout\n（ローカル開発）"]
        GCloud["Cloud Trace / Monitoring\n（本番: ADC 認証）"]
    end

    subgraph Logging["internal/logger"]
        SlogHandler["cloudHandler\n（slog.NewJSONHandler ラップ）"]
        CloudLog["Cloud Logging\n（stderr JSON）"]
    end

    Gin --> OtelGin --> Handler
    Handler --> TP
    Handler --> MP
    TP --> Stdout
    TP --> GCloud
    MP --> Stdout
    MP --> GCloud
    OtelGin -.-> |SpanContext| SlogHandler
    SlogHandler --> CloudLog
```

### エクスポーター切り替え

`GOOGLE_CLOUD_PROJECT` 環境変数の有無で自動切り替えする。

| 環境 | `GOOGLE_CLOUD_PROJECT` | トレース出力先 | メトリクス出力先 |
|---|---|---|---|
| ローカル開発 | 未設定 | stdout（整形JSON） | stdout |
| Cloud Run 本番 | GCP プロジェクト ID | Cloud Trace（ADC 認証） | Cloud Monitoring（ADC 認証） |

Cloud Run ランタイム SA には `roles/cloudtrace.agent` と `roles/monitoring.metricWriter` が必要（`terraform/iam.tf` で管理）。トレースエクスポーターは `otlptracehttp` + `gcpAuthTransport` を使用し、`google.DefaultTokenSource`（ADC）でトークンを取得して `Authorization: Bearer` ヘッダーに付与する。エンドポイントは `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` 環境変数で変更可能（デフォルト: `https://telemetry.googleapis.com/v1/traces`）。

メトリクスは移行期間中、2つの経路へ並行送信する。

| 経路 | Cloud Monitoring 上の指標名 | 用途 |
|---|---|---|
| `opentelemetry-operations-go`（廃止予定） | `workload.googleapis.com/<計測器名>` | 現行のダッシュボード・アラート |
| `otlpmetrichttp` → `https://telemetry.googleapis.com/v1/metrics` | `prometheus.googleapis.com/<計測器名>/counter` または `/histogram` | 移行先。ダッシュボード・アラートの切り替え後に旧経路を削除する |

### 構造化ログフォーマット（Cloud Logging 準拠）

`logger.Init(os.Stderr)` を `main()` 先頭で呼ぶことでグローバル `slog` デフォルトロガーを設定する。

```json
{
  "severity": "INFO",
  "message": "access",
  "method": "GET",
  "path": "/api/land-prices/stats",
  "status": 200,
  "latency_ms": 42,
  "logging.googleapis.com/trace": "projects/my-project/traces/abc123...",
  "logging.googleapis.com/spanId": "def456...",
  "logging.googleapis.com/trace_sampled": true
}
```

- `severity` / `message` フィールド名は Cloud Logging が自動パースする予約名
- `logging.googleapis.com/trace` を付与することで Cloud Logging UI でトレースと相関表示できる
- `GOOGLE_CLOUD_PROJECT` が未設定（ローカル）の場合、トレースフィールドはスキップされる

### メトリクス計装

`telemetry.Setup()` 後、以下のグローバル計測器が有効になる。

| 計測器名 | 種別 | 説明 |
|---|---|---|
| `analyze.requests.total` | Counter | 投資分析リクエスト数 |
| `mlit.api.request.duration` | Histogram | MLIT API リクエストレイテンシ（秒） |
| `mlit.cache.hits` | Counter | MLIT インメモリキャッシュ ヒット数 |
| `mlit.cache.misses` | Counter | MLIT インメモリキャッシュ ミス数 |

### Cloud Monitoring ダッシュボード・アラートポリシー

`terraform/monitoring.tf` で以下を管理する。

**ダッシュボード（`google_monitoring_dashboard`）**

Cloud Console > Monitoring > Dashboards の "Yield Guard" ダッシュボードに4パネルを表示する。

| パネル | メトリクス |
|--------|-----------|
| MLIT API 応答時間 P99 | `workload.googleapis.com/mlit.api.request.duration`（`ALIGN_PERCENTILE_99`） |
| キャッシュ ヒット/ミス | `workload.googleapis.com/mlit.cache.hits/misses`（`ALIGN_RATE`） |
| 投資分析 API 呼び出し数 | `workload.googleapis.com/analyze.requests.total`（`ALIGN_RATE`） |
| Cloud Run 5xx エラー | `run.googleapis.com/request_count`（`response_code_class="5xx"` でフィルタ） |

**アラートポリシー（`google_monitoring_alert_policy`）**

| ポリシー | 判定方式 | MQL / フィルタ概要 | 継続時間 |
|----------|----------|-------------------|---------|
| MLIT API P99 > 15s | MQL | `align delta(5m) \| percentile(99) \| condition val() > 15`（CUMULATIVE DISTRIBUTION のため MQL で変換） | 5 分 |
| Cloud Run 5xx エラー率 > 5% | MQL | `align rate(5m)` で各ブランチ整列後 `ratio`（5xx / 全体）| 5 分 |
| キャッシュヒット率 < 50% | MQL | `align rate(10m)` で各ブランチ整列後 `ratio`（miss / (miss+hit)） | 10 分 |
| 処理中のインスタンス数 > 1（上限到達） | `condition_threshold` | `resource.type="cloud_run_revision"` + `state="active"`（待機中の `idle` は除外）+ `ALIGN_MAX` + `REDUCE_MAX`、閾値 1（> 1 = ≥ 2） | 5 分 |

通知先メールアドレスは `var.notification_email`（`terraform.tfvars` で設定、gitignore 済み）。全ポリシーの `auto_close` は 3600s（1時間）。

### ログレベル制御

`LOG_LEVEL` 環境変数（`DEBUG` / `INFO` / `WARN` / `ERROR`、デフォルト `INFO`）で動的に変更できる。`LevelCritical`（`slog.LevelError + 4`）は Cloud Logging の `CRITICAL` 重大度に対応するカスタムレベルとして `logger` パッケージで公開している。
