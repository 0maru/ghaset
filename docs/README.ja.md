# ghaset

[English](../README.md) | 日本語

GitHub Actions の self-hosted runner を、登録先と並列数の指定だけでセットアップする Go 製 CLI です。

```bash
# Register four runners for an organization
ghaset --org example-org --parallel 4

# Register two runners for a repository
ghaset --repo example-org/example-repo --parallel 2
```

1 runner は同時に1ジョブを処理します。`--parallel 4` は、同じマシン上に独立した設定・作業ディレクトリ・サービスを4組作ります。CPU・メモリ・ディスクなどのホスト資源は共有します。

## インストール

Go 1.25 以上でインストールできます。

```bash
go install github.com/0maru/ghaset@latest
```

公開直後・改名直後のリポジトリで、Go のモジュールプロキシ経由のバージョン解決やリポジトリ取得に失敗する場合は、一時的に Git で直接取得してください。

```bash
GOPROXY=direct go install github.com/0maru/ghaset@latest
```

この指定はこのコマンドだけに適用され、Go の通常の checksum 検証は維持されます。直接取得には Git と GitHub への接続が必要です。

インストールが成功したあとで `ghaset` が見つからない場合は、Go のバイナリ配置先（通常は `$(go env GOPATH)/bin`、`GOBIN` 指定時はそのディレクトリ）を `PATH` に追加してください。

ソースからビルドする場合：

```bash
git clone https://github.com/0maru/ghaset.git
cd ghaset
go build -o ghaset .
./ghaset --help
```

ビルド済みバイナリの実行に Go は不要です。ダウンロードとアーカイブ展開は Go の標準ライブラリで行うため、Python・curl・tar も不要です。

### ghset からの更新

上記の新しい module path でインストールし、コマンド名を `ghaset` に変更してください。旧名の `ghset` で作成した runner 群は、元のディレクトリに残ります。既存の runner 群を再利用する場合は、配置先を明示します。

```bash
ghaset --org example-org --parallel 4 --root "$HOME/ghset-runners"
```

新しい既定の配置先は `~/ghaset-runners` です。同じ登録先の状態が旧配置先 `~/ghset-runners` に見つかった場合は、重複作成を防ぐため `--root` の明示を要求します。新旧両方の配置先に状態がある場合も同様です。既存の runner ディレクトリやサービスファイルは移動しません。

## 対応環境

| 項目 | 対応 |
| --- | --- |
| GitHub | GitHub.com |
| Linux | systemd が動作する、公式 runner の対応ディストリビューション |
| macOS | 公式 runner の対応バージョン。ユーザーの LaunchAgent を利用 |
| CPU | x64 / ARM64 |
| 実行時に必要なもの | GitHub CLI `gh`。Linux は `sudo`・`systemctl`、macOS は `launchctl` |

runner 用の一般ユーザーで実行してください。Linux では必要なサービス操作だけ `sudo` を使用します。macOS のサービスはユーザーのログインセッションに依存し、ログイン前から起動するシステムサービスではありません。

Node.js・pnpm・Docker・Xcode など、ジョブが使用するツールは別途用意してください。systemd のないコンテナ、Windows、GitHub Enterprise Server は対象外です。

## 認証

### GitHub CLI の認証を使う

```bash
gh auth login --hostname github.com

# Add the required scope for organization registration
gh auth refresh --hostname github.com --scopes admin:org
```

トークンの権限に加えて、認証するユーザーに登録先の管理権限が必要です。

| 登録先 | Fine-grained PAT の権限 | Classic PAT / OAuth のスコープ |
| --- | --- | --- |
| Organization | Organization permissions → Self-hosted runners: Read and write | `admin:org`。private repository に関係する場合は `repo` も必要 |
| Repository | Repository permissions → Administration: Read and write | `repo` |

### 1Password から渡す

`op run` で登録用トークンを、そのコマンドの環境変数に展開できます。`op://...` は実際の vault / item / field の参照に置き換えてください。

```bash
GH_TOKEN='op://Private/GitHub Runner/token' \
  op run -- ghaset --org example-org --parallel 4
```

`GH_TOKEN` を渡した場合、`gh auth login` は不要です。ghaset は登録用 PAT をファイルに保存せず、runner 設定・サービス用の子プロセスにも引き継ぎません。登録時には短期間だけ有効な登録トークンを取得し、コマンド引数に含めず環境変数で公式 runner に渡します。

公式 runner 自身の接続用認証情報はローカルに保存されます。ジョブは runner と同じユーザーで動くため、そのユーザーが読めるファイルや既存の `gh` 認証情報にもアクセスできます。専用ユーザー上で、信頼できるジョブを実行する構成を想定しています。

## セットアップ

まず変更なしで、登録先・runner 名・配置先を確認できます。`--dry-run` はファイル作成、API 通信、外部コマンド実行を行いません。

```bash
ghaset --org example-org --parallel 4 --dry-run
```

実行すると、公式 runner の取得・SHA-256 検証・登録・サービス起動を行い、GitHub 上の `online` を確認します。

```bash
ghaset --org example-org --parallel 4
```

ラベルや既存の runner group も指定できます。

```bash
ghaset \
  --org example-org \
  --parallel 4 \
  --labels frontend,build \
  --runner-group Builds
```

Organization の runner group に設定されている repository のアクセス制限は、そのまま適用されます。ghaset は group の新規作成やアクセス設定の変更を行いません。

### Workflow から使う

セットアップ完了時に、この runner 群に固有のラベルを含む `runs-on` が表示されます。表示された値をジョブに設定してください。

```yaml
jobs:
  build:
    # Replace this label with the one printed by ghaset
    runs-on: [self-hosted, gha-xxxxxxxxxx]
    steps:
      - run: echo "Runner is ready"
```

並列数は、この runner 群で同時に受けられるジョブ数です。workflow の依存関係や `concurrency`、matrix の `max-parallel` などによる制約も適用されます。

### 再実行・増設

同じ登録先と `--root` で再実行すると、登録済み runner を再利用し、不足分だけ追加します。起動中のサービスを再起動する操作は行いません。

```bash
# Increase capacity from four runners to six
ghaset --org example-org --parallel 6
```

再実行時に省略したラベル・group・名前 prefix は保存済みの設定を引き継ぎます。登録成功後にサービス起動で失敗した場合も、原因を解消して同じコマンドを再実行できます。

runner 数の削減、既存のラベル・group・prefix の変更、同名 runner の置換は自動で行いません。削減する場合は余分な runner のサービスを停止・削除し、GitHub の登録も解除してから、その runner ディレクトリを整理してください。公式サービスのインストールが途中で失敗し、unit / plist だけが残った場合は手動確認・修復が必要です。

## オプション

| オプション | 内容 |
| --- | --- |
| `--org ORG` | Organization の login 名。`--repo` と排他 |
| `--repo OWNER/REPO` | Repository。`--org` と排他 |
| `--parallel N` | この runner 群の個数。必須 |
| `--labels LABELS` | 追加ラベルをカンマ区切りで指定 |
| `--runner-group NAME` | 既存の Organization runner group |
| `--name-prefix PREFIX` | runner 名の prefix。初回の既定はホスト名 |
| `--root PATH` | 配置先。既定は `~/ghaset-runners` |
| `--runner-version VERSION` | 新規 runner の初期バージョン。省略時は公式の最新リリース |
| `--install-deps` | Linux の公式 OS 依存関係インストーラーを `sudo` で1回実行。登録済みの構成にも適用 |
| `--dry-run` | ローカルの計画表示のみ |
| `--version` | ghaset 自身のバージョンを表示 |
| `--help` | ヘルプを表示 |

`--runner-version` は新規インスタンスのダウンロードに使うバージョンです。runner の自動更新は有効なままです。`--install-deps` は OS の依存パッケージを変更し、Node.js・pnpm などのジョブ用ツールは導入しません。

配置先には、公式サービスのテンプレートが扱える、空白や特殊文字を含まないパスを使用してください。保存先は以前の Python 版とは別で、既存の Python 版の状態を自動移行する機能はありません。

## 開発・検証

```bash
go test -race ./...
go vet ./...
go build .
```

CI は Linux / macOS と最小対応 Go / 安定版 Go で、テスト・静的検査・ビルド・変更なしの動作確認を行います。Linux / macOS の amd64 / arm64 向けクロスビルドも確認します。

本リポジトリへの push では、公開済みコミットの SHA を指定した `go install` も Linux / macOS で検証します。`main` への push では `@latest` も確認します。各インストールはそれぞれ空の作業ディレクトリ・モジュールキャッシュ・バイナリ配置先を使い、既定の Go モジュールプロキシと checksum データベースを利用します。このジョブではソースツリーをチェックアウトしません。

テストは GitHub API とサービス操作を模擬して実行します。CI から実際の runner 登録やサービスインストールは行いません。

## 参考

- [GitHub: Self-hosted runner REST API](https://docs.github.com/en/rest/actions/self-hosted-runners)
- [GitHub: Runner のサービス化](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/configure-the-application)
- [GitHub: Self-hosted runner の対応環境](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
- [1Password: 環境変数へのシークレット展開](https://developer.1password.com/docs/cli/secrets-environment-variables/)

## License

[MIT](../LICENSE)
