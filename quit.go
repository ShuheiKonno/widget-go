package main

import "os"

// appExit は終了の実体。テストで差し替える。
var appExit = os.Exit

// quitApp はアプリを終了する（トレイの「終了」・/api/close・更新による終了要求）。
// 隠した Teams / Outlook と止めた通知を戻してから、トレイのアイコンを消して終わる（以後は隠さない）。
// os.Exit は defer を飛ばすので、後始末はここで明示的に行う。
func quitApp() {
	pomodoroShutdown()
	cleanupTray()
	appExit(0)
}
