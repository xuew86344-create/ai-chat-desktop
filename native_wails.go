//go:build native

package main

import (
	"github.com/wailsapp/wails/v3/pkg/application"
)

// nativeAvailable 表示本構建包含原生窗口（Wails v3，MIT）。
// Windows 使用系統 WebView2，macOS 使用 WKWebView，Linux 使用 WebKitGTK。
const nativeAvailable = true

func runNativeWindow(url string) error {
	app := application.New(application.Options{
		Name:        appName,
		Description: "多平台 AI 聊天 · 多賬號 · 分組 · 主號指揮",
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "main",
		Title:     appName,
		Width:     1320,
		Height:    860,
		MinWidth:  940,
		MinHeight: 640,
		URL:       url,
	})
	return app.Run()
}
