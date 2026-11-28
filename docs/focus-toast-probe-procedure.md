# 手順書: Teams のメンション通知（トースト）が集中モードで止まらない問題の実機確認（Issue #71）

`docs/plan-focus-toast.md` のフェーズ 0（0-1〜0-5）を、**Teams が入った PC** で行う手順。結果は `docs/focus-probe-report.md` に書き足す。
この手順は読み取りと、設定アプリでの通常の操作が中心。レジストリへの書き込みは、手順 6 の `focusprobe -apply -notif` だけ（終了時に元へ戻す）。

## 0. 準備

| 必要なもの | 内容 |
|------------|------|
| PC | **新しい Teams（`ms-teams.exe`）がサインイン済み**の Windows 11。会社が管理する PC でもよい（その場合は手順 7 の結果が重要） |
| 相手 | Teams で**メンション付きメッセージ**を送ってくれる人（別アカウント・別端末でもよい）。手順 3〜6 で、そのつど送ってもらう |
| 道具 | `dist\focus-toast-probe-kit\` の 2 ファイル（`focusprobe.exe`、`Snapshot-NotifSettings.ps1`）を、その PC の作業フォルダー（例 `C:\temp\probe`）へコピー。Go は不要 |
| 記録 | 下の「記録表」をコピーして、手順ごとに埋める。スクリーンショットも撮る（トーストの見た目と、設定の画面） |

PowerShell を、その作業フォルダーで開く。スクリプトの実行が拒否されるときは、次のように呼ぶ（設定は変えない）。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\Snapshot-NotifSettings.ps1 -Out before.txt
```

## 1. 環境を記録する（0-5）

```powershell
winver                                   # 画面のバージョン・OS ビルドを控える
Get-StartApps | Where-Object { $_.Name -match 'Teams' }   # Teams の AppID（AUMID）を控える
```

記録するもの: OS ビルド、**AUMID**（以降 `<AUMID>` と書く。例の形: `MSTeams_8wekyb3d8bbwe!MSTeams`。実際の値を使う）。

## 2. 通知スイッチの現状を撮る（0-4 の前半）

```powershell
.\Snapshot-NotifSettings.ps1 -Out s1-before-any.txt -Aumid '<AUMID>'
Select-String -Path s1-before-any.txt -Pattern 'teams' -SimpleMatch -CaseSensitive:$false
```

- Teams を含む行が**あるか**を記録する（無ければ「Teams の子キーは無い」）。
- 末尾の `## ToastNotifier.Setting(...)` の値も記録する。

## 3. 通知が Windows のものか確認する（0-1。0-4 の後半）

1. 相手に、**メンション付き**のメッセージを 1 つ送ってもらう。
2. 画面に出たトーストを観察し、**スクリーンショットを撮る**。見るところ:
   - 出た場所と形は、Windows 標準のトースト（右下、アプリ名の見出し、右上の「…」）か、Teams 独自のポップアップか。
   - **Win+N で通知センターを開く**と、同じ通知が残っているか。
3. 設定 > システム > 通知 を開き、一覧に Teams が出ているか確認する。
4. もう一度スナップショットを撮り、手順 2 との差を見る（0-4 の後半: 通知後に子キーができるか）。

```powershell
.\Snapshot-NotifSettings.ps1 -Out s2-after-first-toast.txt -Aumid '<AUMID>'
.\Snapshot-NotifSettings.ps1 -Diff s1-before-any.txt,s2-after-first-toast.txt
```

記録: 独自ポップアップか Windows トーストか / 通知センターに残るか / 一覧に Teams が出るか / 子キーができたか（キー名・値）。

**「Windows のトーストでなかった」場合は、ここで止めて結果を知らせる**（アプリ別の通知スイッチも案 B も効かない話になる。`docs/plan-focus-toast.md` §4）。

## 4. 設定アプリの公式スイッチで、キーの変化を取る（0-2）

1. スナップショット（前）:
   ```powershell
   .\Snapshot-NotifSettings.ps1 -Out s3-before-off.txt -Aumid '<AUMID>'
   ```
2. **設定 > システム > 通知** の一覧で、**Teams を「オフ」**にする。
3. スナップショット（後）と差分:
   ```powershell
   .\Snapshot-NotifSettings.ps1 -Out s4-after-off.txt -Aumid '<AUMID>'
   .\Snapshot-NotifSettings.ps1 -Diff s3-before-off.txt,s4-after-off.txt
   ```
4. 差分の全行を、そのまま記録する。**`Enabled` 以外の値が書かれていれば、それも全部**（アプリの直接書き込みと同じかを後で判断するため）。`ToastNotifier.Setting` の値も記録する。
5. ここではまだオンに戻さない（手順 5 で使う）。

## 5. 公式スイッチをオフにすると、トーストが止まるか（0-3）

1. 手順 4 の状態（Teams の通知がオフ）で、相手に**メンション付きメッセージ**を送ってもらう。
2. トーストが**出たか／出なかったか**、通知センターに入ったか、を記録する。
3. 数十秒待ち、もう 1 回送ってもらう（反映に遅れがあるかを見る）。出方が変わったら、それも記録する。
4. 続けて、`Setting` の値を読み直す:
   ```powershell
   .\Snapshot-NotifSettings.ps1 -Aumid '<AUMID>' | Select-Object -Last 1
   ```
5. **設定アプリで Teams をオンに戻す**。戻した後に、メンションを 1 つ送ってもらい、トーストが**また出る**ことを確認する（対照）。

止まった場合、アプリ別の方式が有効（照合の修正か、確定した AUMID でのキー作成で足りる可能性）。止まらなかった場合は、アプリ別の方式は不可（案 B の検討になる）。

## 6. アプリと同じ書き込み方式で止まるか（0-3b）

手順 5 の末尾でオンに戻した状態から始める。**この手順だけ、レジストリに書き込む**（既にあるキーの `Enabled` を 0 にし、終了時に元へ戻す）。

注意:
- **Teams のウィンドウも一緒に隠れる**（集中モードと同じ動作）。保持の間、Teams が見えなくなり、終了時に戻る。
- 手順 4 でキーができていないと、書き込みは何もしない（キーを新しく作らない仕様）。
- Ctrl+C などで途中で止めたら、必ず `-restore` を実行する。

```powershell
# 対象を Teams だけにする。300 秒間、通知スイッチを止める。
.\focusprobe.exe -apply -notif -targets ms-teams.exe -hold 300s
```

実行中に、次を行う。

1. 開始から **30 秒、2 分、4 分**ごとに、相手にメンション付きメッセージを送ってもらい、トーストが出たか／出なかったかを、**時刻つき**で記録する（反映の遅れ・契機の確認）。
2. 別の PowerShell で、`Setting` の変化を 10 秒おきに記録する（時刻つき）:
   ```powershell
   1..30 | ForEach-Object { '{0:HH:mm:ss} {1}' -f (Get-Date), (.\Snapshot-NotifSettings.ps1 -Aumid '<AUMID>' | Select-Object -Last 1); Start-Sleep 10 }
   ```
3. `focusprobe` が「戻しました」と出た後に、もう一度メンションを送ってもらい、**トーストが出るようになるまでの時間**を記録する。出ないままなら、5 分後・10 分後も試す。
4. 終了後、念のため:
   ```powershell
   .\focusprobe.exe -restore
   .\Snapshot-NotifSettings.ps1 -Out s5-after-probe.txt -Aumid '<AUMID>'
   .\Snapshot-NotifSettings.ps1 -Diff s3-before-off.txt,s5-after-probe.txt
   ```
   差分が無い（元に戻っている）ことを確認する。

背景: 代用アプリでの観測では、`Enabled=0` を書いた直後には反映されず、反映の契機が未特定だった（`docs/focus-probe-report.md` §3）。そのため、**トーストの出方と `Setting` の変化を、時刻つきで**記録する。

## 7. 管理された PC での書き込み（#6）

手順 6 で、`focusprobe` の出力に書き込みの失敗（アクセス拒否など）が出なかったかを記録する。ポリシーで拒否される環境では、ウィンドウだけが隠れ、通知の抑止は何も起きない。

## 8. 後片付け

- 設定アプリで、Teams の通知を**元の状態（手順 2 の時点）**に戻す。
- `focusprobe.exe -restore` を実行して、「戻せなかった通知: 0」であることを確認する。
- 作業フォルダーのスナップショット（`s*.txt`）は、必要な部分を記録表に写してから消してよい。

## 記録表（コピーして使う）

| # | 項目 | 結果 |
|---|------|------|
| 1 | OS ビルド / Teams の AUMID | |
| 2 | 通知前: Teams の子キー / `Setting` | |
| 3 | 独自ポップアップか Windows トーストか / 通知センターに残るか / 設定の一覧に Teams が出るか | |
| 3b | 通知後: 子キーができたか（キー名・値） | |
| 4 | 設定アプリでオフにした差分（全行）/ `Setting` | |
| 5 | オフ中のメンション: 出た・出ない（時刻）/ オンに戻した後は出たか | |
| 6 | `focusprobe -apply -notif`: 30 秒・2 分・4 分のトースト（時刻つき）/ `Setting` の変化の時刻 | |
| 6b | 戻した後に、出るようになるまでの時間 | |
| 7 | 書き込みの失敗の有無（管理された PC） | |
| 8 | 後片付け後の差分（無ければ「なし」） | |

結果は、`docs/focus-probe-report.md` の表（確認 #1〜#8 のうち #4・#5・#6）と、`docs/plan-focus-toast.md` の分岐（§4）に反映する。
