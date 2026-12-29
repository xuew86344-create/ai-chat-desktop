//go:build !native

package main

import "errors"

// nativeAvailable 表示本構建不含原生窗口，啟動時改用系統瀏覽器。
// 原生窗口構建：go build -tags native（見 README）。
const nativeAvailable = false

func runNativeWindow(url string) error {
	return errors.New("此構建未包含原生窗口")
}
