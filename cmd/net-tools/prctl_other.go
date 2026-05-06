//go:build !linux

package main

// 非 Linux 平台无等价 API，no-op。仅服务于本地开发 vet/test。
func disableCoreDump() {}
