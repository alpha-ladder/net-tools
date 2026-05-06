// Package version 暴露由 Makefile 在编译期通过 -ldflags -X 注入的元信息。
//
// 运行时这些变量都是只读的，未注入则保留默认值（"dev" / "unknown" / ""）。
// OpsAPIURL 必须注入，否则 main 在 init 阶段会拒绝启动，避免误用 dev 二进制
// 连错环境。
package version

// 由 Makefile 通过 -ldflags -X 注入。
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
	BuildUser = "unknown"
	OpsAPIURL = ""
	MinTLS    = "1.2"
)

// String 返回单行版本描述，供 --version 与 banner 使用。
func String() string {
	return "net-tools " + Version + " (commit " + Commit + ", built " + BuildTime + " by " + BuildUser + ")"
}
