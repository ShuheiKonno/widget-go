# 集中モードの実機調査（T0）の報告

`cmd/focusprobe` で、ポモドーロの集中モード（`focus/`）が前提にしていることを、実機の Teams / Outlook で確かめた記録。
**読み取りだけの調査は、この開発機で行った（2026-11-07）。実際に隠す・通知を止める確認（-apply）は、まだ行っていない**（この PC の Teams / Outlook は実際に使われているため、実装の検証で勝手に隠さなかった）。

実行のしかた（`docs/plan-pomodoro.md` の T0）:

```
go run ./cmd/focusprobe                          # 読み取りだけ（ウィンドウ・通知キーの一覧）
go run ./cmd/focusprobe -apply -hold 10s         # 対象を隠して、10 秒後に戻す（ウィンドウだけ）
go run ./cmd/focusprobe -apply -notif -hold 30s  # 通知スイッチも 0 にする。この間に新着を出して、通知が出ないか確かめる
go run ./cmd/focusprobe -restore                 # 途中で止まったときの取りこぼしを戻す
```

## 1. 読み取りの結果（この開発機。2026-11-07）

計画では「この開発機には Outlook / Teams が入っていない」としていたが、**入っていて、起動中だった**（新しい Teams と、新しい Outlook）。
計画の確認方法（`Get-AppxPackage` など）では見つからなかっただけで、実機のプロセスとウィンドウは取れる。

| 項目 | 結果 |
|------|------|
| 新しい Teams | プロセス名 `ms-teams.exe`（2 プロセス）。主なウィンドウのクラスは `TeamsWebView`（タイトルは `Microsoft Teams` と、開いているチャット名）。ほかに、メッセージ用の `TeamsMessageWindow`（**1280×735 で、タイトルなし**。不可視）と、`ContextSwitcherImpl` / `SkyLibWindowsReactor` / `RtcPalVideoPnPMonitorHWND` / `DeviceNotificationObserverWinClass2` / IME（小さい不可視）がある |
| 新しい Outlook | プロセス名 `olk.exe`。主なウィンドウのクラスは `Outlook Host`（1462×865）。ほかに `TrayInstanceWindow` / `SystemHealthMonitor` / `OlkMessageHandler` / `Outlook Staging Area` / `ContextSwitcherImpl`（小さい不可視）と IME がある |
| 可視のウィンドウ | **調査時は、Teams / Outlook の主なウィンドウも含めて、すべて不可視**（トレイに格納されていた状態と思われる）。そのため「隠す対象（可視・所有者なし）」は 0 件だった |
| 従来の Teams / Outlook（`Teams.exe` / `OUTLOOK.EXE`） | 起動しておらず、未確認（`outlook.exe` のウィンドウクラス `rctrl_renwnd32` も未確認） |
| 通知設定の子キー（`HKCU\...\Notifications\Settings`） | `Microsoft.OutlookForWindows_8wekyb3d8bbwe!Microsoft.OutlookforWindows` に `Enabled=0` の値がある（この PC では、新しい Outlook の通知は、すでに OFF）。`Microsoft.Office.OUTLOOK.EXE.15` は `Enabled` の値なし（既定の ON）。**Teams の子キーは無かった**（`MSTeams_...` も `Teams` を含む名前も無い） |

### この結果からわかったこと（実装に反映したもの）

- **「表示を戻す」（記録の無いウィンドウの救済）の候補は、タイトルのあるウィンドウに絞る**。不可視・所有者なし・1280×735 の `TeamsMessageWindow` が実在し、これを表示してしまうと、白い空のウィンドウが出る。大きさだけでは補助ウィンドウを除けないので、タイトルなしを除く（`focus.RestoreUnrecorded`）。
- **元の値が `Enabled=0` のキー**（新しい Outlook）は、止める操作を省き、戻すときも 0 に戻す（元の値のまま）。
- **Teams は、通知設定の子キーが無い**ので、この PC では、**通知の抑止は Teams には効かない**（キーを新しく作ることはしない: 正しい AppUserModelID が確かでなく、Windows の管理するキーを作るのは危険）。Teams が最初の通知を出すと子キーができる可能性があるが、未確認。→ 下の「2」の確認事項。
- 新しい Outlook の AppUserModelID は、`outlookforwindows` を含む（照合の語 `outlookforwindows` で当たる）。

## 1b. ダミーのウィンドウでの、隠す・戻すの実機確認（Win32 層。2026-11-07）

Teams / Outlook には触れず、可視の最上位ウィンドウを 1 つ持つだけのダミー（`probewin.exe`。製品に含まれない）を対象にして、`focusprobe -apply -targets probewin.exe -hold 3s` を実行した。ダミー自身が、100ms ごとに可視・最小化・最大化を記録した。

| ダミーの状態 | 方法 | 結果 |
|--------------|------|------|
| 通常 | 隠す | 不可視になり、3 秒後に可視に戻った |
| 最大化 | 隠す | 不可視になり、戻したあとも最大化のまま（`IsZoomed`） |
| 最小化済み | 隠す | 不可視になり、戻したあとも最小化のまま |
| 通常 | 最小化 | 最小化され（可視のまま）、3 秒後に通常に戻った |

可視の判定・隠す・戻す・元の状態（通常 / 最小化 / 最大化）の記録は、実際のウィンドウで動く。**Teams / Outlook 自身が、隠されたあとに勝手に前面へ出てこないかは、未確認**（下の 1）。

## 2. 実機で確かめること（未実施）

| # | 確認 | 結果 |
|---|------|------|
| 1 | Teams / Outlook を前面に出した状態で `-apply -hold 10s`。隠れるか。相手が勝手に前面へ出てこないか。戻したあとに正常か（最大化していたものは最大化に戻るか） | 未 |
| 2 | 最小化（`-method minimize`）でも同様か | 未 |
| 3 | 新着メール・通話の呼び出しのポップアップが、どのウィンドウで出るか（クラス・所有者・可視）。`-apply` の間に再列挙で隠れるか（最大 1 秒、一瞬見える） | 未 |
| 4 | `-apply -notif -hold 30s` の間に、新着メール・チャットが来たとき、**通知（トースト）が出ないか**。反映の遅れ、Teams / Outlook の再起動が要るか。戻すと出るようになるか | 未（**通知の抑止が実際に効くかは未確認**） |
| 5 | Teams の通知設定の子キーが、通知を一度出したあとにできるか。できる場合、名前に `teams` を含むか（`MSTeams_8wekyb3d8bbwe!MSTeams` か） | 未 |
| 6 | 勤務先の管理された PC で、`HKCU` の通知設定の書き込みが、ポリシーで拒否されないか（拒否されると、その子キーは記録せず、ウィンドウだけ隠す） | 未 |
| 7 | 従来の Outlook（`OUTLOOK.EXE`）・従来の Teams（`Teams.exe`）のウィンドウのクラスと、通知の子キー名 | 未 |
| 8 | 通話の呼び出しの音（鳴る想定。止められない） | 未 |

実機の結果は、この表に書き足す。通知の抑止が効かない場合は、README の「できないこと」に結果を明記し、ウィンドウの非表示だけの機能として扱う
（通知のポップアップのウィンドウを隠す方式は、Windows のシェルのウィンドウを触るので採用しない — 計画のとおり）。

## 3. 代用アプリでの通知スイッチの観測（2026-11-28。Windows 10.0.26300 / 26H2）

この PC には Teams が無いので、使い捨ての AUMID（`WidgetGo.ProbeToast` / `WidgetGo.ProbeToast2`。実験用に自作し、終了時に消した）を PowerShell から通知させて、**通知スイッチの仕組みそのもの**を観測した（スクリプトは製品に含まれない）。Teams 固有の挙動（キー名、独自描画か、メンション通知の経路）は**確認できていない**。

| 観測 | 結果 |
|------|------|
| 通知スイッチの子キーの作られ方 | 自作の AUMID は、**最初のトーストを出したあとに** Windows が `Notifications\Settings\<AUMID>` を作った（それまでは無い）。作られた直後の値は `LastNotificationAddedTime` などで、`Enabled` は無い。この PC の既存 73 件の子キーの大半も `Enabled` を持たない。**通知を出したことのないアプリにはキーが無い**という見立てと合う |
| `SetEnabled` の前提 | `focus/win32.go` の `SetEnabled` は `registry.OpenKey`（作成しない）なので、キーが無いアプリには何もできない（コードの事実） |
| `Enabled=0` を直接書いたときの反映 | `ToastNotifier.Setting` は、書いた直後（1 回目は 2 秒後、2 回目は **30 秒間ポーリング**）に `Enabled` のままだった。`DisabledForApplication` に変わったのは、どちらの実行でも、**その後にトーストを 1 つ送ったあと**だった（時間の経過だけで変わったのか、トーストの送信が契機なのかは**未特定**。測定のしかたでは区別できていない） |
| 値を削除して戻したとき | `DisabledForApplication` から `Enabled` に戻るのは、**一度も観測できなかった**（30 秒ポーリングでも戻らず、その後の確認もしていない） |
| 状態の保持 | レジストリのキーを消しても、通知サービス側が `DisabledForApplication` を覚えていた（同じ AUMID で再実験すると、キーが再作成されず、`Setting` が `DisabledForApplication` のまま） |

### この観測からわかったこと

- `Enabled=0` の直接書き込みは、**最終的に Windows に読まれている可能性がある**（`Setting` が `DisabledForApplication` に変わった）。ただし、**書いた直後には反映されず、いつ・何を契機に反映されるかは未特定**。短い保持（`-hold 30s` など）では、効いているのに止まらなかったように見える（偽陰性）恐れがあるので、実機確認は 5 分程度保持し、`Setting` の変化の時刻とトーストの送信時刻を併せて記録する
- 戻すときは、元に戻る様子を観測できていない。**集中を終えたあとも通知が出ないままになる可能性**があり、実装前に、戻り方（時間か、何かの契機か）を測る必要がある
- 実験の 2 回目は、1 回目の後始末（レジストリキーの削除）の後も通知サービス側が状態を覚えていて、AUMID を変えるまで再現できなかった。**状態はレジストリだけでなく、サービス側にも保持される**
- これは**トーストが実際に画面へ出たか／出なかったかを確認したものではない**（`Setting` の値のみ）。画面の確認は未実施
- 自作 AUMID `WidgetGo.ProbeToast` は、通知サービス側に `DisabledForApplication` が残っている。自作の使い捨てなので害は無い（再起動で消える見込みだが未確認）

## 4. Teams が入った PC での観測（2026-11-28。Windows 10.0.26300.9974。Issue #71）

`docs/focus-toast-probe-procedure.md` を、新しい Teams（`ms-teams.exe`）が起動中の本機で、**実施できた範囲だけ**行った。メンション付きメッセージを送る相手がおらず、**トーストが出る／止まるかの確認（手順 3・5・6 のトースト観察）は未実施**。`Get-StartApps` / `Snapshot-NotifSettings.ps1`（PowerShell）も使えなかったため、AUMID の取得、設定アプリのオフ前後の差分（手順 2・4）も未実施。

| # | 観測 | 結果 |
|---|------|------|
| 4 | `Enabled=0` で実際にトーストが止まるか | **未確認**（メンションを送る相手がいない） |
| 5 | 通知後に Teams の子キーができるか | **未確認**（通知を出させていない）。通知前の時点では、`reg query` でも `focusprobe` でも、`Notifications\Settings` に名前が `teams` を含む子キーは**無かった**（Outlook の子キーは 2 つ: `Microsoft.Office.OUTLOOK.EXE.15`、`Microsoft.OutlookForWindows_8wekyb3d8bbwe!Microsoft.OutlookforWindows`） |
| 6 | `focusprobe -apply -notif -targets ms-teams.exe -hold 20s` | ウィンドウ 1 個（`TeamsWebView`、可視・所有者なし）を隠して戻した。**止めた通知: 0 個**（書き込み先の子キーが無いため。コードの仕様どおり）。書き込みの失敗は出なかったが、書き込み自体をしていないので、ポリシーでの拒否の有無は**判断できない**。戻せなかった通知: 0。`-restore` で「記録の無い隠れたウィンドウ 1 個」を表示へ戻した（実行前から最小化されていた Teams のウィンドウ。元の状態は不明） |

### この観測からわかったこと

- 本機では、**Teams に対して通知スイッチの抑止は何も行われない**（子キーが無い）。Issue #71 の原因候補 1 と一致する。ただし、これでトーストが止まらない原因が確定したわけではない（トーストが Windows のものか、`Enabled=0` が効くかは未確認）
- `focusprobe` の対象ウィンドウは、`ms-teams.exe` のうち可視・所有者なしの 1 個だけ。Teams の他のウィンドウ（`TeamsMessageWindow` など）は不可視
- 残りの確認（#4・#5・#6 の本来の目的）は、メンションを送る相手を用意して再実施する。まず、設定 > システム > 通知 に Teams が出るか（出ればオフ→オンで子キーができるか。出なければ Windows のトーストではない可能性。手順 3 の分岐）

### 4b. ウィジェット本体で集中モードを開始したときの観測（2026-11-28。同じ PC）

`main`（`2ad964b`）から自分でビルドしたウィジェットで、利用者が集中モードを開始した。**この節は、集中中に `focusprobe`（読み取りのみ）で見えた状態だけ**を書く。トーストの出方（メンションを送る相手がいない）と、休憩・一時停止・停止・リセット・終了での戻りは、**観測の報告を受けていないので未記録**。

| 観測 | 結果 |
|------|------|
| 集中中の Teams のウィンドウ | `focusprobe` の「集中モードで隠す対象（可視・所有者なし）」が **(なし)**。開始前は `TeamsWebView` が 1 個あったので、**隠れている**（ウィンドウを隠す機能は働く） |
| 集中中の通知スイッチ | Teams の子キーは**依然として無い**（抑止は Teams に対して何もしていない）。`Microsoft.OutlookForWindows_8wekyb3d8bbwe!Microsoft.OutlookforWindows` は `Enabled=0`（**利用者が元から切っていた設定**。集中の書き込みではない。利用者に確認済み。当初「集中が書いた値とみられる」と書いたのは誤り）。`Microsoft.Office.OUTLOOK.EXE.15` は `Enabled` の値なし |

未記録（利用者の確認待ち）: 集中の終了・休憩・一時停止・停止・リセットで、Teams のウィンドウと Outlook の `Enabled` が元に戻るか。

### 4c. 設定アプリの通知一覧と、#71 の実装見送り（2026-11-28）

| 観測 | 結果 |
|------|------|
| 設定 > システム > 通知 のアプリ一覧に Teams が出るか | **出ない**（利用者のスクリーンショットで確認。Outlook、Outlook (classic)、Snipping Tool、System Widget などは出る）。Teams の AUMID は `MSTeams_8wekyb3d8bbwe!MSTeams`（`Get-StartApps` で確認） |

- 新しい Teams は、Windows の通知設定（アプリ別スイッチ）の対象になっていない。子キーを作って `Enabled=0` を書いても、効く根拠が無い。**案 A' は成り立たない**
- 案 B（Windows 全体の「応答不可」）は、公式の API・文書が無く、ウィジェット自身のトレイ通知も止まる可能性があるため採らない
- トーストが Windows のものか Teams 独自の描画かは、実際のメンション通知で確認していない（送信者がいない）。確定はしていない
- 利用者の判断で **#71 の実装は見送り**
