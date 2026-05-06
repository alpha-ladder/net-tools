//go:build !linux

package signals

// 非 Linux 平台上无 PR_SET_PDEATHSIG 等价物，no-op。
// 二进制目标平台是 linux/amd64 与 linux/arm64；本文件仅服务于本地开发期 vet/test。
func setParentDeathSignal() {}
