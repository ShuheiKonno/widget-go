package main

import "testing"

func TestEndSessionAction(t *testing.T) {
	const (
		logoff   = 0x80000000
		critical = 0x40000000
	)
	tests := []struct {
		name           string
		wParam, lParam uintptr
		restore, quit  bool
	}{
		{"中止（wParam=0）", 0, 0, false, false},
		{"中止でも CLOSEAPP は終了しない", 0, endSessionCloseApp, false, false},
		{"シャットダウン / 再起動（lParam=0）", 1, 0, true, false},
		{"ログオフ", 1, logoff, true, false},
		{"強制（CRITICAL）", 1, critical, true, false},
		{"更新などの終了要求（CLOSEAPP）", 1, endSessionCloseApp, true, true},
		{"CLOSEAPP とログオフの併用（ビットマスク）", 1, endSessionCloseApp | logoff, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore, quit := endSessionAction(tt.wParam, tt.lParam)
			if restore != tt.restore || quit != tt.quit {
				t.Errorf("got (restore=%v, quit=%v), want (%v, %v)", restore, quit, tt.restore, tt.quit)
			}
		})
	}
}
