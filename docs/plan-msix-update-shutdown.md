# 計画: MSIX 上書きインストール時に旧バージョンが動作中だと失敗する問題（Issue #70）

状態: **フェーズ 0 の実機確認は完了し、実装も済んだ（v2.11.1。PR #73）**。結果は `docs/msix-test.md` に記録した。以下の計画は、確認前の記述として残している（フラグなしの更新は、使用中のアプリがあると失敗するのが仕様どおりと分かった。強制終了付きの更新では `ENDSESSION_CLOSEAPP` が届く。Store 経由は未確認）。
作成: 2026-11-28。コード変更・MSIX のインストールは、この計画の作成では行っていない。

## 1. 確認済みの事実（コード・公式文書）

コード（2026-11-28 時点の `main`）:

| 項目 | 事実 |
|------|------|
| `session.go` | 非表示の最上位ウィンドウ（専用スレッド）が `WM_QUERYENDSESSION` に常に `1` を返し、`WM_ENDSESSION` は `wParam != 0` のとき `pomodoroShutdown()` だけ実行する。**`lParam`（`ENDSESSION_CLOSEAPP` など）は見ていない。プロセスも終了しない** |
| 終了経路（`pomodoroShutdown` の呼び出し元を grep で確認） | ①トレイ「終了」（`tray.go` の `ID_TRAY_EXIT`）と ②`/api/close`（`server.go`）は、どちらも `go func(){ pomodoroShutdown(); cleanupTray(); os.Exit(0) }()`。③`main.go:1294` の `defer pomodoroShutdown()`（`w.Run()` を抜けたとき）。④`applog.go` の致命的エラー時。⑤`session.go`（`WM_ENDSESSION` 確定時。**終了はしない**）。①②は同じ 3 行の重複 |
| メインウィンドウ | go-webview2 の `wndproc` は `WM_CLOSE` → `DestroyWindow`、`WM_DESTROY` → `Terminate()`（`PostQuitMessage`）。トレイ格納（`SW_HIDE`）中でもウィンドウは存在する。したがって、**メインウィンドウに `WM_CLOSE` が届けば、`w.Run()` を抜けて `main.go:1294` の `defer pomodoroShutdown()` が走り、きれいに終了する**（コード上の事実。実機では未確認）。`session.go` の隠しウィンドウだけが、この経路を持たない |
| トレイのウィンドウ | メッセージ専用（`HWND_MESSAGE`）。最上位ウィンドウ宛の通知は届かない |
| 多重起動 | 名前付き Mutex（Store 版は `Local\widget-go-store-single-instance-mutex`） |
| `Install-TestMsix.ps1` | `Add-AppxPackage -Path $package` のみ。フラグなし |
| 未検証 | `docs/msix-test.md` に、更新インストール・アンインストールの実機確認が未確認として残っている |

公式文書（取得して本文を確認したもの）:

- [WM_ENDSESSION](https://learn.microsoft.com/en-us/windows/win32/shutdown/wm-endsession): `ENDSESSION_CLOSEAPP (0x1)` は「`wParam` が TRUE ならアプリは終了しなければならない。データは確認なしで自動保存する。**Restart Manager** が、置換が要るファイルをアプリが使っているとき等に送る。`RegisterApplicationRestart` で登録していれば再起動される」。`lParam` はビットマスク（等値比較しない）。セッション終了時は `DestroyWindow` / `PostQuitMessage` を呼ぶ必要はない
- [Add-AppxPackage](https://learn.microsoft.com/en-us/powershell/module/appx/add-appxpackage): `-ForceApplicationShutdown`（パッケージまたはその依存の動作中プロセスを強制終了）、`-ForceTargetApplicationShutdown`（パッケージのプロセスのみ。両方の併用は不可）、`-DeferRegistrationWhenPackagesAreInUse`（使用中なら登録を延期し、**次の起動で更新**）。更新には同じ package family name が要る

**文書で確認できていないこと（推定として扱う）**:

- MSIX の更新が、実際に Restart Manager 経由の `WM_QUERYENDSESSION` / `WM_ENDSESSION(ENDSESSION_CLOSEAPP)` を送るか。送られるウィンドウの種類（最上位のみか）
- `0x80073D02` が今回のエラーか。Store 更新時の挙動（Store は、使用中のアプリに閉じるよう促す、または次回起動時に更新する、と推定されるが、公式文書は未確認）
- Store 経路は、バージョンが公開されるまで手元で試せない

## 2. 未確定の前提（利用者にしか分からない）

- 失敗した経路: Store 経由か、ローカル MSIX（`Add-AppxPackage` / `Install-TestMsix.ps1` / ダブルクリック）か
- 実際のエラー表示・コード
- 失敗時のウィジェットの状態（ウィンドウ表示中か、トレイ格納中か）

## 3. フェーズ 0: 再現と切り分け（利用者が実機で実施。コード変更なし）

テスト MSIX を 2 つのバージョンで作る。**まず `Get-AppxPackage -Name ShuheiKonno.SystemWidget.Test` で導入済みの版を確認し、それより高い連番を 2 つ使う**（現行リリースは v2.11.0。導入済みより低い版は、使用中とは別の理由で失敗し、再現表が汚れる）。`Build-TestMsix.ps1 -Version <版>` の手順は `docs/msix-test.md`。旧版を起動した状態で、新版を入れる。

**二段に分ける**: 診断ログ入りのビルドは、旧版（先に入れて動かしておく側）にしか効かない。メッセージを受けるのは動作中のプロセスだから。

- **0a（無改造）**: 下の #1〜#5 の成否とエラーコードだけを記録する
- **0b（診断ログ入りの旧版）**: 旧版として動かすビルドに、`session.go` の `WM_QUERYENDSESSION` / `WM_ENDSESSION`（`wParam`・`lParam`）と、メインウィンドウへの `WM_CLOSE` の受信をログへ書く一時的な変更を入れ、#1〜#3 を再度行う。**このログ変更は計画の実装ではなく、診断専用**（コミットしない、またはフェーズ 0 専用のブランチに置く）。ログの出力先は `applog.go` の `appLogf` を使う（`aiusage.Logf` は AI 機能 OFF でも書かれるか未確認なので使わない）。§4 の分岐 2・3 は 0b でないと判定できない

| # | 状態 | 方法 | 記録する内容 |
|---|------|------|--------------|
| 1 | ウィンドウ表示中 | `Add-AppxPackage`（フラグなし） | 成否、エラーコード、メッセージ |
| 2 | トレイ格納中 | 同上 | 同上 |
| 3 | 表示中 / トレイ格納中 | `-ForceApplicationShutdown` | 成否。アプリは**きれいに**終了したか（`pomodoroShutdown` が走ったか: 集中モードで隠した Teams が戻るか、`config.json` の記録で確認） |
| 4 | 表示中 | `-DeferRegistrationWhenPackagesAreInUse` | 次回起動で新版になるか |
| 5 | 表示中 | ダブルクリック（App Installer）での更新 | 成否 |
| 6 | Store | 公開後の実更新 | 公開前は**未確認**。#1〜#5 は代用であり、Store の挙動の証明ではない |

併せて、失敗時に別プロセスが残っていないか（`Get-Process system-widget`）、WebView2 の子プロセスの残りも見る。


## 4. 分岐

| フェーズ 0 の結果 | 方針 |
|-------------------|------|
| フラグなしで `0x80073D02`（使用中）となり、`-ForceApplicationShutdown` で成功する | **仕様どおりの挙動**。スクリプト側（§5-A）と、強制終了前にきれいに終わるための任意の改善（§5-B） |
| `ENDSESSION_CLOSEAPP` が届くのに、アプリが終了しない | アプリ側の欠陥（§5-B が必須の修正） |
| `ENDSESSION_CLOSEAPP` が届かない（最上位ウィンドウに `WM_CLOSE` だけ届く、または何も届かない） | Restart Manager 前提の設計は不成立。`WM_CLOSE` の経路（§5-C）を調べ直す。計画を更新してから進める |
| Store 更新だけが失敗する | Store は公開前に再現できない。#1〜#5 の結果と、README / docs への注意書き（§5-D）にとどめ、公開後に実測する |

## 5. 改修項目（フェーズ 0 の結果で必要なものだけ）

**A. インストールスクリプト（`Install-TestMsix.ps1`）**
- 動作中の旧版を検出したら、既定は何もせず分かりやすいエラーにするか、`-CloseRunningApp` のようなスイッチで `-ForceApplicationShutdown` を付ける。**既定で強制終了しない**（未保存の状態を壊さないため）。`-DeferRegistrationWhenPackagesAreInUse` を選べるようにするかも検討する
- 対象はテスト版のスクリプトのみ。Store 版は Microsoft が配布するため、スクリプトは無関係

**B. アプリ側の終了処理（`session.go`）**
- `WM_QUERYENDSESSION` は、現状どおり `1`（妨げない）を返す
- `WM_ENDSESSION` で `wParam != 0` かつ `lParam & ENDSESSION_CLOSEAPP != 0` のとき、既存の終了経路（`pomodoroShutdown()` → `cleanupTray()` → `os.Exit(0)`）を再利用する。終了経路①②は同じ 3 行の重複なので、**共通の関数（例 `quitApp()`）に切り出す**ことを先に検討する（挙動を変えない小さな整理として、別コミット）
- `session.go` は専用スレッドで動く。`pomodoroShutdown()` は Win32 / レジストリ操作だけで UI スレッドを待たない想定だが、実装時に確認する（デッドロックの回避。`aiusage` は UI スレッドから同期で呼ばない規則）。`ENDSESSION_LOGOFF` / シャットダウンでは、従来どおり `os.Exit` せず `pomodoroShutdown` だけにする（OS がプロセスを終わらせるため）
- 設定・タイマーは壁時計で保存済み（`config.json`）なので、`os.Exit` でも失われない
- `RegisterApplicationRestart`: **更新後に自動で再起動すべきか**は仕様判断（常駐ウィジェットなので再起動が望ましい可能性はあるが、利用者が意図して終了した場合は再起動しない）。Store 版は StartupTask（`Enabled=false`）との関係もある。この項目は別 Issue 候補とし、本 Issue の範囲に含めるかは、フェーズ 0 の後に決める
- テスト: `sessionWndProcFunc` の分岐を、`lParam` をテーブルにして単体テストする（`os.Exit` は `fatalExit` のような差し替え点を使う。`applog.go` に前例あり）

**C. `WM_CLOSE` の経路**
- メインウィンドウに `WM_CLOSE` が届けば `Run` 終了 → `main.go:1294` の defer で後始末される（§1）。0b で、更新時に実際にメインへ `WM_CLOSE` が届くかを確認する。トレイ格納中でも同じか設定ウィンドウは `WM_DESTROY` を握りつぶしている（`settingswin.go`）ので、それが終了を妨げないかも確認する

**D. ドキュメント**
- `docs/msix-test.md`: 更新インストールの確認結果（フェーズ 0 の表）を、実測した範囲だけ書く。未実施の項目は「未確認」のまま
- `docs/store-publishing.md`: 更新時の注意（旧版が動作中の場合の挙動）を、確認できた事実として書く
- `README.md` の変更履歴（修正を入れる版で）

## 6. 受け入れ条件

- [ ] フェーズ 0 の表が埋まり、失敗経路とエラーコードが記録されている（Store 経路は、実測できるまで「未確認」と明記）
- [ ] 動作中の旧版があっても、定めた手順で上書きインストールが完了する（テスト MSIX で実機確認）
- [ ] 終了時に `pomodoroShutdown` が走り、隠したウィンドウ・通知スイッチが戻る
- [ ] `go vet ./...`、`go test ./...`、`golangci-lint run ./...` が通る

## 7. 進め方

- ブランチは #71 と別（例 `fix/msix-update-shutdown`）。優先は #70（bug、修正範囲が小さい）
- フェーズ 0 の結果が出るまで、アプリ側の実装には入らない（診断ログのみ可）
- 実装前・完了前に advisor へ再相談する（`CLAUDE.md` の進め方）
