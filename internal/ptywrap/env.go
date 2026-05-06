package ptywrap

import (
	"os"
	"strings"
)

// historyOverrides 强制覆盖的环境变量（关掉各类工具的历史记录）。
//
// 注意 HOME=/dev/null 让任何 dotfile 写入失败；同时各类工具自己的
// HIST 变量也被显式置空。
var historyOverrides = map[string]string{
	"HOME":              "/dev/null",
	"HISTFILE":          "/dev/null",
	"HISTSIZE":          "0",
	"HISTFILESIZE":      "0",
	"LESSHISTFILE":      "-",
	"PYTHONHISTFILE":    "/dev/null",
	"MYSQL_HISTFILE":    "/dev/null",
	"REDISCLI_HISTFILE": "/dev/null",
	"NODE_REPL_HISTORY": "",
	"INPUTRC":           "/dev/null",
	"PS1":               "[net-tools] \\$ ",
}

// sensitiveOwnVars 是 net-tools 自身可能在父进程持有的敏感变量名，
// 严禁传给 bash child（避免 /proc/<pid>/environ 泄漏）。
var sensitiveOwnVars = []string{
	"OPS_NET_TOOLS_TOKEN",
	"OPS_NET_TOOLS_SESSION_ID",
}

// buildShellEnv 继承当前进程 env，过滤本工具自身敏感变量，注入 PATH 前缀，
// 并强制覆盖 history 相关。
func buildShellEnv(toolsBinDir string) []string {
	out := make([]string, 0, len(os.Environ())+len(historyOverrides))

	skip := make(map[string]struct{}, len(sensitiveOwnVars)+len(historyOverrides))
	for _, k := range sensitiveOwnVars {
		skip[k] = struct{}{}
	}
	for k := range historyOverrides {
		skip[k] = struct{}{}
	}
	skip["PATH"] = struct{}{} // 我们要重写 PATH

	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		if _, drop := skip[kv[:eq]]; drop {
			continue
		}
		out = append(out, kv)
	}

	// PATH：netdebug 工具目录前置，再拼上原 PATH
	origPath := os.Getenv("PATH")
	if origPath == "" {
		origPath = "/usr/bin:/bin"
	}
	out = append(out, "PATH="+toolsBinDir+":"+origPath)

	for k, v := range historyOverrides {
		out = append(out, k+"="+v)
	}
	return out
}
