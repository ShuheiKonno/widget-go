package main

import (
	"runtime"
	"syscall"
	"unsafe"
)

// ログオフ・シャットダウンの通知（WM_QUERYENDSESSION / WM_ENDSESSION）を受けて、集中モードで変えたものを戻す。
//
// この 2 つは最上位ウィンドウにだけ届く。トレイのウィンドウはメッセージ専用ウィンドウ（HWND_MESSAGE）で、
// メインのウィンドウは go-webview2 のものなので、専用の非表示の最上位ウィンドウを、専用のスレッドで持つ。
// 隠したウィンドウ自体は、ログオフでプロセスごと消えるので問題にならない。戻すのは、レジストリに残る通知スイッチ
// （止めたまま次回のログオンまで残ってしまう）が主な目的。

const (
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wsPopup           = 0x80000000

	// endSessionCloseApp は WM_ENDSESSION の lParam の ENDSESSION_CLOSEAPP。Restart Manager が、置換が要るファイルを
	// 使っているアプリなどに、終了を求めるときに付ける。ビットマスクなので、等値ではなく & で調べる。
	endSessionCloseApp = 0x1
)

// endSessionAction は WM_ENDSESSION への対応を決める（純関数）。
//   - restore: 集中モードで変えたものを戻す。セッションの終了が確定したとき（wParam != 0）。
//   - quit: 自分で終了する。更新などによる終了要求（ENDSESSION_CLOSEAPP）が確定したとき。
//     ログオフ・シャットダウンは OS がプロセスを終わらせるので、自分では終了しない。
//
// 出典: https://learn.microsoft.com/en-us/windows/win32/shutdown/wm-endsession
func endSessionAction(wParam, lParam uintptr) (restore, quit bool) {
	if wParam == 0 {
		return false, false
	}
	return true, lParam&endSessionCloseApp != 0
}

var sessionWndProc uintptr // syscall.NewCallback は数に上限があるので、一度だけ作って保持する

func sessionWndProcFunc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmQueryEndSession:
		// MSIX の更新などで、どのメッセージが届くかを実機で確かめるための記録（発生はまれで、害は無い）。
		appLogf("WM_QUERYENDSESSION wParam=%#x lParam=%#x", wParam, lParam)
		return 1 // 終了を妨げない
	case wmEndSession:
		appLogf("WM_ENDSESSION wParam=%#x lParam=%#x", wParam, lParam)
		restore, quit := endSessionAction(wParam, lParam)
		if quit {
			quitApp() // 戻す処理も含む。os.Exit で戻らない
		}
		if restore { // 終了が確定した
			pomodoroShutdown()
		}
		return 0
	}
	ret, _, _ := procDefWindowProc.Call(hwnd, msg, wParam, lParam)
	return ret
}

// startSessionWatcher は、セッション終了の通知を受ける非表示のウィンドウを作る。起動時に 1 回だけ呼ぶ。
// 作れなくても、ほかの機能には影響させない（次の起動時の復元が、これを補う）。
func startSessionWatcher() {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		className, _ := syscall.UTF16PtrFromString("SystemWidgetSessionClass")
		hInstance, _, _ := procGetModuleHandle.Call(0)
		sessionWndProc = syscall.NewCallback(sessionWndProcFunc)
		wcx := WNDCLASSEXW{LpfnWndProc: sessionWndProc, HInstance: hInstance, LpszClassName: className}
		wcx.CbSize = uint32(unsafe.Sizeof(wcx))
		procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wcx)))
		hwnd, _, _ := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(className)), 0, wsPopup, 0, 0, 0, 0, 0, 0, hInstance, 0)
		if hwnd == 0 {
			return
		}
		var m MSG
		for {
			ret, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(ret) <= 0 {
				return
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
}
