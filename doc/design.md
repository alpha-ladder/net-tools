# net-tools 设计文档

> Pod 内受控网络调试工具：LDAP 登录、PTY 受限 shell、asciinema 录制、WebSocket 实时回传服务端审计、零本地写盘。

## 1. 背景与目标

### 1.1 背景
- SRE/开发需要进入 K8s Pod 排查网络问题（DNS、连通性、抓包等）。
- 业务镜像通常最小化，缺少 `ping/dig/curl/nc/tcpdump` 等工具。
- 现状缺少**身份归属**与**操作审计**：谁、何时、在哪个 Pod、跑了什么、看到了什么。

### 1.2 目标
- 提供静态二进制 `net-tools`，进入 Pod 后启动即可使用。
- **强制 LDAP（AD）登录** —— 登录成功才能使用功能；登录与命令操作均在同一 PTY 内完成。
- **构建期注入** ops-api 地址、版本号、commit、build time，二进制运行时零配置文件。
- **采集容器信息**（hostname / pod / namespace / node 等）随 login 一并上报。
- **全程 PTY 录制**（asciinema cast v2 格式），覆盖从启动到退出的完整会话。
- **WebSocket 长连接实时回传**，每帧立即推送服务端，避免客户端异常退出导致操作丢失。
- **服务端唯一真相源**：cast 文件由服务端落盘，客户端零本地写。
- 服务端落库 + 对象存储，前端（ops-fe）提供 `asciinema-player` 回放页面（暂不实现）。

### 1.3 非目标（明确不做）
- 不做 Web 终端 / WebSSH。
- 不做命令白名单 / 命令审批（P1+ 再考虑）。
- 不做 sandbox / 额外隔离（依赖 Pod / ephemeral container 自身的隔离）。
- 不做自实现 shell（直接包装容器内 `/bin/bash` 或 `/bin/sh`）。
- 不集成 asciinema 二进制（自实现 cast v2 writer，~100 行）。
- **不在 Pod 内写任何文件**（无 cast、无 token、无 history、无元数据）。
- 不做客户端孤儿会话补传（取消，因为不允许本地落盘）。

## 2. 部署形态

### 2.1 MVP 阶段（手工分发）
```
开发本机：编译 net-tools (linux/amd64, linux/arm64) 静态二进制
            ↓
SRE 操作：kubectl cp net-tools <pod>:/tmp/net-tools
          kubectl exec -it <pod> -- /tmp/net-tools
```

### 2.2 P1 阶段（ephemeral container）
```
SRE 本机：kubectl debug -it <pod> --image=net-tools-toolbox:vX
          --target=<container>
          # 镜像 entrypoint 即 net-tools，预装 ping/dig/curl/nc/tcpdump/lsof/ss/mtr 等工具
```
共享业务 Pod 的网络命名空间，零侵入业务镜像。

### 2.3 P2 阶段（kubectl 插件）
`kubectl net-tools <pod>` —— 包装 ephemeral container 调用 + 客户端态会话管理。

## 3. 整体架构

```
┌────────────────────────────────────────────────────────────────┐
│  Pod 内 (kubectl exec 提供宿主 PTY, TTY=true)                  │
│                                                                │
│  ┌────────────────── net-tools 进程 ──────────────────┐         │
│  │                                                    │         │
│  │  ① 录制器启动（cast v2 writer + WS 推送协程）      │         │
│  │  ② 横幅 + Username 输入                            │         │
│  │  ③ Password 输入（mask 显示，录到 cast 仅星号）    │         │
│  │  ④ POST /login → session_id + token (内存)         │ ─┐      │
│  │  ⑤ WS Dial /sessions/:id/stream                    │ ─┤      │
│  │  ⑥ pty.Start("bash --restricted") + 注入干净 env   │ ─┤      │
│  │  ⑦ 三向转发：宿主 PTY ↔ net-tools ↔ 子 PTY ↔ shell │ ─┤      │
│  │     PTY → MultiWriter(stdout, recorder)            │ ─┤      │
│  │     recorder → 内存 ringbuffer → WS 立即 flush     │ ─┤      │
│  │  ⑧ 信号处理 / panic recover / 超时 → abort 帧      │ ─┤      │
│  │  ⑨ shell 退出 → end 帧 → WS close                  │ ─┘      │
│  │                                                    │         │
│  │  全程零本地写：无 cast、无 token、无 history       │         │
│  └────────────────────────────────────────────────────┘         │
└────────────────────────────────────────────────────────────────┘
                                                                 │
                            HTTPS + WSS (Bearer token)           │
                                                                 ▼
                         ┌─────────────────────────────────────────┐
                         │  ops-api (新增 net-tools 模块)           │
                         │   ├─ POST  /login           → LDAP bind │
                         │   ├─ WSS   /sessions/:id/stream         │
                         │   │         (边收边落盘 + ack)          │
                         │   └─ GET   /sessions/:id/cast (回放)    │
                         │                                          │
                         │   落盘：本地 PVC → 收尾归档 OSS         │
                         │   元数据：MySQL                         │
                         └─────────────────────────────────────────┘
                                                                 │
                                                                 ▼
                                          ops-fe /net-tools/sessions/:id
                                          asciinema-player 内嵌回放
```

## 4. 用户使用流程

```
$ kubectl exec -it my-app-7c5f-xyz -- /tmp/net-tools
Net-Tools v0.1
Username: alex.liu
Password: **********

会话: a3f2c1d9
可用: ping  dig  curl  nc  traceroute  mtr  ss  lsof  tcpdump
exit / Ctrl-D 退出

[net-tools] $ ping -c 3 1.1.1.1
PING 1.1.1.1 (1.1.1.1) 56(84) bytes of data.
64 bytes from 1.1.1.1: icmp_seq=1 ttl=58 time=2.31 ms
...
[net-tools] $ exit

回放: https://ops-fe/net-tools/sessions/a3f2c1d9
```

设计原则：**简单，不堆砌提示**。登录前仅版本号 + 用户名/密码提示；登录后一行工具清单 + 一行退出说明。错误/异常时再用必要提示。

## 5. 模块设计

### 5.1 PTY 与终端会话

**依赖**：
- `github.com/creack/pty` —— PTY master/slave、resize
- `golang.org/x/term` —— 宿主 stdin 切 raw mode、SIGWINCH 检测
- `golang.org/x/sys/unix` —— 信号、ioctl、prctl

**流程**：
1. 宿主 stdin 切 raw mode（`term.MakeRaw`），defer 还原
2. 监听 `SIGWINCH`，转发新尺寸到子 PTY（`pty.Setsize`）
3. `pty.Start(exec.Command("/bin/bash", "--restricted", "--noprofile", "--norc"))`
4. 三向 IO：
   - `os.Stdin → ptmx`（用户输入）
   - `ptmx → io.MultiWriter(os.Stdout, recorder)`（程序输出 → 屏幕 + cast）
5. 子进程退出 → 关闭 ptmx → recorder 发 `end` 帧 → 关 WS

**受限 shell 选型**：
- 容器有 bash → `bash --restricted --noprofile --norc`
- 仅 ash（alpine） → `/bin/sh`，靠 PATH 锁定 + 工具白名单
- toolbox 镜像（P1）固定打入 bash + 锁定 PATH

### 5.2 LDAP 登录（via ops-api 代理）

**为什么走 ops-api 代理**：
- LDAP 配置（地址 / CA / bind DN）集中在 ops-api，二进制零配置
- 二进制不带 LDAP 客户端代码，体积更小
- Pod 出网只需放通 ops-api 一个目标
- 密码 HTTPS 即用即弃，从不写本地

**接口**：
```
POST https://ops-api/api/v1/net-tools/login
Body: {
  "username": "alex.liu",
  "password": "***",
  "client": {                 // 自动收集，详见 §5.2.1
    "hostname":         "my-app-7c5f-xyz",
    "pod_name":         "my-app-7c5f-xyz",
    "pod_namespace":    "default",
    "pod_ip":           "10.244.3.27",
    "pod_uid":          "abc-123-...",
    "node_name":        "ip-10-0-1-23",
    "container_name":   "main",
    "cluster_name":     "prod-us-east-1",
    "kernel_version":   "5.15.0-78-generic",
    "os":               "linux",
    "arch":             "amd64",
    "net_tools_version":"v0.1.0"
  }
}
Resp: {
  "session_id":        "uuid",
  "token":             "jwt",        // 客户端只放内存
  "expires_at":        "...",
  "max_duration_sec":  7200,
  "idle_timeout_sec":  600,
  "stream_url":        "wss://ops-api/api/v1/net-tools/sessions/<id>/stream"
}
```

**失败策略**：
- 同一 username 5 分钟内 5 次失败 → ops-api 端拒绝
- 单次进程内连续输错 3 次 → 退出
- 失败原因（无此用户/密码错/LDAP 不可达）回写 banner

### 5.2.1 容器信息收集

启动后、登录前自动采集，作为 login body 的 `client` 字段提交，并在 WS `hdr` 帧的 `env` 字段中再带一份（落到 cast 文件方便回放上下文）。

**字段来源（按优先级 fallback）**：

| 字段 | 来源链 | 必拿到 |
|---|---|---|
| hostname | `os.Hostname()` | ✅ |
| pod_name | `$POD_NAME` → hostname | ✅（K8s 默认 hostname = pod 名） |
| pod_namespace | `$POD_NAMESPACE` → `/var/run/secrets/kubernetes.io/serviceaccount/namespace` | ✅（sa 文件几乎一定挂） |
| pod_ip | `$POD_IP` → 主网卡 IPv4 | ✅ |
| pod_uid | `$POD_UID` | ❌ 需 downward API |
| node_name | `$NODE_NAME` | ❌ 需 downward API |
| container_name | `$CONTAINER_NAME` → `$HOSTNAME` | ⚠️ 未必有 |
| cluster_name | `$CLUSTER_NAME` / `$KUBE_CLUSTER` | ❌ 业务自定义 |
| kernel_version | `unix.Uname().Release` | ✅ |
| os / arch | `runtime.GOOS` / `runtime.GOARCH` | ✅ |
| net_tools_version | 编译期 `-ldflags "-X main.version=..."` | ✅ |

**不收集**：不抓 `/proc/<pid>/environ`、不读 `/etc/passwd`、不扫描挂载点、不发宿主机网卡列表。

**服务端用途**：
- `net_tools_sessions` 表落字段，便于按 pod / cluster / node 检索会话
- 校验 `net_tools_version` ≥ 服务端最低版本，过低拒绝登录

### 5.3 密码 mask 输入

**选择**：自实现 mask 读取，每个字符回显 `*`。**不使用** `term.ReadPassword`（不回显，体验差）。

```go
// 关闭 echo，自己读字符，每收到一个回显 '*'
// cast 只录 'o' 帧 → 录到的是 "Password: ***********\r\n"，无明文
func readPasswordMasked(prompt string) (string, error) {
    fmt.Print(prompt)
    oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
    if err != nil { return "", err }
    defer term.Restore(int(os.Stdin.Fd()), oldState)

    var pwd []byte
    buf := make([]byte, 1)
    for {
        if _, err := os.Stdin.Read(buf); err != nil { return "", err }
        switch c := buf[0]; c {
        case '\r', '\n':
            fmt.Print("\r\n")
            return string(pwd), nil
        case 0x7f, 0x08:                // backspace / DEL
            if len(pwd) > 0 {
                pwd = pwd[:len(pwd)-1]
                fmt.Print("\b \b")
            }
        case 0x03:                      // Ctrl+C
            return "", errors.New("interrupted")
        default:
            if c < 0x20 { continue }    // 忽略其他控制符
            pwd = append(pwd, c)
            fmt.Print("*")
        }
    }
}
```

**长度泄漏接受**：cast 中可推算密码长度。如不接受可改定长 8 个 `*`，输错时整行 erase 重画。

### 5.4 录制器（cast v2，仅内存）

**cast v2 格式**（asciinema 官方规范）：
```
{"version":2,"width":120,"height":40,"timestamp":1714638000,"env":{"SHELL":"/bin/bash","TERM":"xterm-256color"}}
[0.123456, "o", "ping 1.1.1.1\r\n"]
[0.234567, "o", "PING 1.1.1.1 ...\r\n"]
```
- 第一行：JSON header
- 后续每行：`[相对秒数, "o"|"i"|"m", utf8 字符串]`
- **MVP 只录 `o` 帧 + 关键 `m` (marker) 帧**

**实现要点**：
- 时间用 monotonic clock 算相对帧时间（防 NTP 跳变）
- UTF-8 边界：PTY 来的 byte 流可能切断多字节字符，buffer 半字符到下一帧
- 单帧字符串大小封顶（如 16KB），超出拆多帧
- 单会话录像总大小封顶（如 50MB），超出写入超限标记 `m` 帧 + 终止录制

**核心接口（仅内存，无文件操作）**：
```go
type Recorder interface {
    Header(width, height int, env map[string]string) error
    Write(p []byte) (int, error)              // PTY 输出 → 自动打帧 → 入 ringbuffer → 推 WS
    Marker(label string) error                // 写 'm' 帧（如 abort 标记）
    WriteAbort(reason AbortReason) error      // 紧急 abort 帧（带紧急 flush）
    FlushUrgent(timeout time.Duration) error  // 等所有未 ack 帧发完或超时
    End(exitCode int) error                   // 收尾发 end 帧
    Close() error
}
```

**关键约束**：
- 内部 ringbuffer **仅内存**（默认 1MB / 1000 帧）
- 进程退出 → 队列内未发出帧丢失（已被服务端 ack 的不丢）
- 不写任何本地文件

### 5.5 WebSocket 实时推帧

**协议**：WSS over HTTPS，与 ops-api 同入口、同证书。

**库选型**：
- 客户端、服务端均使用 `github.com/gorilla/websocket`

**握手**：
```
GET wss://ops-api/api/v1/net-tools/sessions/<id>/stream HTTP/1.1
Authorization: Bearer <token>
Sec-WebSocket-Protocol: net-tools.v1
```

**上行帧**（客户端 → 服务端，TextMessage，单行 JSON）：

```jsonc
// 1. header（连接建立后第一帧）
{"k":"hdr","seq":0,"width":120,"height":40,"env":{"SHELL":"/bin/bash","TERM":"xterm-256color"}}

// 2. output 帧（绝大多数）
{"k":"o","seq":1,"t":0.123,"d":"PING 1.1.1.1...\r\n"}

// 3. resize 帧
{"k":"r","seq":2,"t":1.456,"w":140,"h":50}

// 4. marker 帧（写入 cast，回放可视化）
{"k":"m","seq":3,"t":2.0,"label":"login_ok"}

// 5. 心跳
{"k":"hb","seq":4,"t":5.0}

// 6. abort 帧（异常退出）
{"k":"abort","seq":42,"t":67.8,"reason":"signal","signal":"SIGTERM","detail":"...","exit":143,"pending":3}

// 7. 收尾
{"k":"end","seq":999,"t":120.5,"exit":0,"bytes":12345,"frames":420}
```

**下行帧**（服务端 → 客户端）：
```jsonc
{"k":"ack","last_seq":42}                     // 累计 ack
{"k":"hb"}                                     // 心跳
{"k":"stop","reason":"account_disabled"}      // 强制终止
{"k":"warn","msg":"录像将在 30s 后达到大小上限"}
```

**心跳与超时**：
- 客户端每 5s 发一帧（无业务流量时也发 `hb`）
- 服务端 10s 内未收到任何帧 → 关闭连接
- 客户端 10s 内未收到 ack 或 server hb → 视为断开

**ack 模式（累计）**：
- 服务端每 10 帧或每 200ms 回一个 `ack{last_seq}`
- 客户端维护 `last_acked_seq`，ringbuffer 中 ≤ last_acked_seq 的帧可丢弃

**ringbuffer 反压**：
- 队列满（默认 1MB） → `recorder.Write` 阻塞 → PTY 反压到 bash → 用户输入卡住
- 不丢帧、不本地落盘
- 配合超时机制：阻塞超过 N 秒视为断开

### 5.6 异常退出与信号处理

**退出类型分类**：

| 退出类型 | 能否捕获 | 处理 |
|---|---|---|
| `exit` / Ctrl-D | ✅ 正常 | 走 `end` 帧 |
| Ctrl-C (SIGINT) | ✅ | abort 帧 + flush + 退 130 |
| `kill -TERM` / k8s 优雅停止 | ✅ | abort 帧 + flush + 退 143 |
| `kill -HUP` / 终端关闭 | ✅ | abort 帧 + flush + 退 129 |
| Ctrl-\\ (SIGQUIT) | ✅ | abort 帧 + flush |
| panic / runtime error | ✅（recover） | abort 帧 + flush + re-panic |
| WS 写错误 / 服务端不可达 | ✅ | 重连倒计时 30s，超时 abort 退出 |
| 父进程死亡 (`kubectl exec` 断开) | ✅（PR_SET_PDEATHSIG） | 收 SIGTERM 走信号路径 |
| **SIGKILL / OOMKill** | ❌ | 内核直杀；服务端检测 WS 断开 → 标 `aborted` |
| **段错误 (SIGSEGV)** | ⚠️ best effort | 同上 |

**信号处理器**：

```go
func installSignalHandler(rec *Recorder, ptmx *os.File, child *exec.Cmd) {
    sigCh := make(chan os.Signal, 4)
    signal.Notify(sigCh,
        syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP,
        syscall.SIGQUIT, syscall.SIGPIPE,
        syscall.SIGUSR1, syscall.SIGUSR2,
    )
    // Linux：父进程异常退出时让自己也收到 SIGTERM
    _ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGTERM), 0, 0, 0)

    go func() {
        sig := <-sigCh
        // 第一次信号：尝试优雅收尾
        rec.WriteAbort(AbortReason{
            Type: "signal", Signal: sig.String(), Time: time.Now(),
        })
        rec.FlushUrgent(2 * time.Second)        // 紧急 flush，2s 超时
        if child.Process != nil {
            _ = child.Process.Signal(sig)       // 转发给子 shell
        }
        done := make(chan struct{})
        go func() { _ = child.Wait(); close(done) }()
        select {
        case <-done:
        case <-time.After(1 * time.Second):
        }
        ptmx.Close()
        os.Exit(128 + sigNum(sig))

        // 第二次信号：硬退出（不再 flush）
        sig2 := <-sigCh
        os.Exit(128 + sigNum(sig2))
    }()
}
```

**panic 兜底**（main 顶层 defer）：
```go
defer func() {
    if r := recover(); r != nil {
        rec.WriteAbort(AbortReason{
            Type: "panic", Detail: fmt.Sprint(r),
            Stack: string(debug.Stack())[:min(4096, len(debug.Stack()))],
        })
        rec.FlushUrgent(2 * time.Second)
        cleanup()
        panic(r)
    }
}()
```

**网络断开兜底**：
- WS write 失败或心跳超时 → 进入 reconnect 流程
- 屏幕显示 `⚠ 服务端连接中断，重连中... (剩余 28s)`
- 最长 30s 重连窗口；期间 PTY 正常运行，新帧入 ringbuffer
- 重连成功 → 用 session_id + token 重新 dial → 从 `last_acked_seq+1` 重发
- 重连失败超时 → 客户端立即终止 PTY 并退出，提示「会话因连接丢失已终止」

### 5.7 会话超时

| 维度 | 默认值 | 实施 |
|---|---|---|
| Idle timeout | 10 分钟 | 客户端监听 PTY input；每次按键重置计时；到时发 abort{reason:idle} |
| 绝对最大时长 | 2 小时 | 客户端启动定时器；到时发 abort{reason:max_duration} |
| 服务端 token 有效期 | 与会话上限一致 | JWT exp = login + max_duration_sec |

服务端同时做兜底：超过 max_duration 后 ack `stop{reason:expired}`，强制下线。

### 5.8 工具集

**MVP 工具**（依赖容器内是否预装）：
- 网络基础：`ping`、`dig`/`nslookup`、`curl`、`wget`、`nc`
- 路由：`traceroute`、`mtr`、`ip`、`ss`、`netstat`
- 抓包/进程：`tcpdump`、`lsof`、`strace`（需 capability）

**MVP 不预装**（依赖容器自带）。**P1 toolbox 镜像**固定打入全套并锁定 PATH。

## 6. 服务端设计

### 6.1 接口列表

| Method | Path | 说明 |
|---|---|---|
| POST | `/api/v1/net-tools/login` | LDAP 验证 + 创建会话，返回 token + stream_url |
| WSS  | `/api/v1/net-tools/sessions/:id/stream` | 实时帧推送（鉴权 Bearer token） |
| GET  | `/api/v1/net-tools/sessions` | 列表（按用户/Pod/时间筛选） |
| GET  | `/api/v1/net-tools/sessions/:id` | 详情（含元数据） |
| GET  | `/api/v1/net-tools/sessions/:id/cast` | 下载 cast（前端 player 拉取） |

所有接口必须有 swagger 注释（按 CLAUDE.md 要求）。

### 6.2 状态码（待对齐 ops-api 现有规范）
- `0` 成功
- `40001` 参数错误
- `40101` 未登录 / token 失效
- `40301` LDAP 验证失败
- `42901` 限流
- `40901` 会话已关闭
- `41301` 会话过大已截断

### 6.3 服务端落盘与状态机

**边收边落盘**（这是新方案的核心，因为客户端零本地写）：

```
WS 收到帧
   │
   ├─① append 写 /var/lib/ops-api/net-tools/<sid>.cast  (本地 PVC)
   │     - 每帧 write
   │     - 每 100 帧 / 1s fsync 一次
   │
   ├─② 累计 ack 回客户端（每 10 帧 / 200ms）
   │
   └─③ 元数据写 MySQL（首帧时插入 session 行；abort/end 时 update）

会话收尾（end / abort / WS 断开超时）
   │
   ├─ 文件归档到对象存储 OSS
   ├─ MySQL 更新 cast_url、status、abort_reason
   └─ 删本地文件
```

**状态机**：

| 触发 | 状态 |
|---|---|
| 登录成功，未连 WS | `pending` |
| WS 握手 + 首帧 hdr | `active` |
| 收到 `end` 帧 | `closed`，归档 |
| 收到 `abort` 帧 | `aborted`，归档（带 abort_reason） |
| WS 断开但未收 end/abort | `recovering`（等 30s 重连） |
| `recovering` 超时 | `aborted`（reason=`connection_lost`），归档已收部分 |
| 超过 max_duration | `aborted`（reason=`expired`），下发 stop |
| ops-api 重启 | 启动扫描 PVC `*.cast` → 全部归档为 `aborted`（reason=`server_restarted`） |

### 6.4 部署要求

- ops-api 必须挂 PVC：`/var/lib/ops-api/net-tools/`
- 推荐 **StatefulSet + PVC**（多副本时 ReadWriteOnce，按 pod-id 路由会话）
- 或单副本 Deployment + PVC（MVP 接受）
- 对象存储复用 ops-api 现有 SDK

## 7. 数据库 Schema

### 7.1 `net_tools_sessions`
| 字段 | 类型 | 说明 |
|---|---|---|
| id | varchar(36) PK | 会话 UUID |
| username | varchar(64) | LDAP 用户名 |
| client_ip | varchar(45) | 客户端 IP（来自 X-Forwarded-For） |
| hostname | varchar(255) | 容器 hostname |
| pod_name | varchar(255) | k8s pod 名 |
| pod_namespace | varchar(64) | k8s namespace |
| pod_ip | varchar(45) NULL | Pod IP |
| pod_uid | varchar(64) NULL | Pod UID（downward API） |
| node_name | varchar(255) NULL | 所在节点 |
| container_name | varchar(255) NULL | 容器名 |
| cluster_name | varchar(64) NULL | 集群名（业务自定义 env） |
| kernel_version | varchar(64) NULL | uname -r |
| os | varchar(16) | linux |
| arch | varchar(16) | amd64/arm64 |
| net_tools_version | varchar(32) | 客户端二进制版本 |
| client_commit | varchar(16) NULL | git commit short SHA |
| client_build_time | datetime NULL | 二进制构建时间 |
| started_at | datetime | 登录成功时刻 |
| ended_at | datetime NULL | end/abort 时刻 |
| duration_ms | bigint NULL | 持续时长 |
| status | enum('pending','active','recovering','closed','aborted') | |
| abort_reason | varchar(64) NULL | signal/panic/idle/expired/connection_lost/server_restarted/... |
| abort_signal | varchar(16) NULL | 仅 reason=signal 时填 |
| abort_at | datetime NULL | |
| cast_url | varchar(512) NULL | OSS URL |
| cast_size | bigint DEFAULT 0 | cast 字节数 |
| frame_count | bigint DEFAULT 0 | 帧数 |
| exit_code | int NULL | shell 退出码 |
| terminal_w | int | 初始宽 |
| terminal_h | int | 初始高 |
| ws_reconnect_count | int DEFAULT 0 | WS 重连次数 |
| created_at | datetime | |
| updated_at | datetime | |

索引：`(username, started_at)`、`(pod_name, started_at)`、`(pod_namespace, pod_name)`、`(cluster_name, pod_namespace)`、`(status, started_at)`

### 7.2 `net_tools_login_attempts`
| 字段 | 类型 | 说明 |
|---|---|---|
| id | bigint PK | |
| username | varchar(64) | |
| client_ip | varchar(45) | |
| pod | varchar(255) | |
| result | enum('success','wrong_password','no_user','ldap_error','locked') | |
| reason | varchar(255) NULL | |
| attempted_at | datetime | |

索引：`(username, attempted_at)`、`(client_ip, attempted_at)`

## 8. 安全加固

### 8.1 零本地写清单

| 类别 | 不写 | 实施 |
|---|---|---|
| Token | 不写文件 | 仅在内存（`Recorder` 字段），进程退出 GC |
| Session ID | 不写文件 | 同上 |
| Cast 数据 | 不写文件 | 内存 ringbuffer → WS，**仅服务端落盘** |
| 元数据 (.meta) | 完全不存在 | 已删，无孤儿补传 |
| 用户名缓存 | 不写文件 | 每次启动从 0 输入 |
| bash 历史 | 不写 ~/.bash_history | env 注入（见 8.2） |
| less / vi 历史 | 不写 ~/.lesshst, ~/.viminfo | 同上 |
| Python / MySQL / Redis-cli 历史 | 不写 | 同上 |
| readline 历史 | 不写 ~/.history | INPUTRC=/dev/null |

### 8.2 bash 启动环境注入

**策略：完全继承容器现有环境变量，仅覆盖 history 相关 + 注入工具 PATH 前缀。**

进 Pod 排障需要看到业务的真实环境（应用配置、PATH、LANG 等）。net-tools 不假装防御 Pod 内已存在的敏感数据 —— 用户退出 net-tools 后在容器里 `env` / `cat` 一样能看到，假装防御反而误导。

```go
cmd := exec.Command("/bin/bash", "--restricted", "--noprofile", "--norc")

// 1. 完全继承当前进程环境（来自 kubectl exec 注入的容器 env）
env := os.Environ()

// 2. 移除本工具自身的敏感变量，避免误传给子 shell（理论上 main 也不会塞这些到 env）
env = filterOut(env, "OPS_NET_TOOLS_TOKEN", "OPS_NET_TOOLS_SESSION_ID")

// 3. 强制覆盖 history 相关 + 注入工具 PATH 前缀 + 提示符
overrides := map[string]string{
    "HOME":              "/dev/null",        // 各类工具的 dotfile 写入失败
    "HISTFILE":          "/dev/null",
    "HISTSIZE":          "0",
    "HISTFILESIZE":      "0",
    "LESSHISTFILE":      "-",
    "PYTHONHISTFILE":    "/dev/null",
    "MYSQL_HISTFILE":    "/dev/null",
    "REDISCLI_HISTFILE": "/dev/null",
    "NODE_REPL_HISTORY": "",
    "INPUTRC":           "/dev/null",
    "PATH":              "/usr/local/net-tools/bin:" + os.Getenv("PATH"),
    "PS1":               "[net-tools] \\$ ",
}
cmd.Env = mergeOverride(env, overrides)
```

**严禁**：token / session_id 这些本工具自身的敏感数据**绝对不能**通过 env 传给 bash child（避免被 `/proc/<bash_pid>/environ` 读到）。

### 8.3 内存与 token 加固

```go
// 1. 禁止 core dump（防止内存被 dump 出 token）；同时阻止 ptrace
unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)

// 2. token 用 []byte 持有，进程退出主动覆盖
defer func() {
    for i := range tokenBytes { tokenBytes[i] = 0 }
}()

// 3. （可选，需 CAP_IPC_LOCK，常无）锁定内存防 swap
// unix.Mlockall(unix.MCL_CURRENT | unix.MCL_FUTURE)
```

> Go 的 string 不可变 + GC 会复制，token 真正擦除是 best effort；防 dump 是兜底。

### 8.4 攻击模型

| 攻击场景 | 是否能防 | 备注 |
|---|---|---|
| 第三人后续进容器，跳过登录用 net-tools | ✅ | 无缓存，必登录 |
| 第三人翻 shell 历史看上一次执行的命令 | ✅ | HISTFILE=/dev/null + HOME=/dev/null |
| 第三人 dump net-tools 内存抓 token | ⚠️ 部分防 | PR_SET_DUMPABLE=0；root + ptrace_scope=0 仍可 ptrace |
| 第三人在 net-tools 进程还活着时 attach 同一 PTY | ❌ | 容器内 root 可 ioctl PTY；靠 idle timeout 缓解 |
| 第三人 `ps` / `ls /proc/<pid>/fd` 见 net-tools 在跑 | ❌ 接受 | 无敏感信息 |
| 用户离开后 bash child 仍活 | ❌ | 靠 idle timeout 缓解 |
| 网络层中间人 | ✅ | 强制 HTTPS/WSS + token |
| ops-api 重启丢正在录的会话 | ⚠️ | 已 fsync 帧不丢；reason=server_restarted 标记 |

> **流程保证**：用户离开容器前必须 `exit` 退出 net-tools。Idle timeout 是兜底。

## 9. 风险与优化点

| # | 风险 / 限制 | 缓解 |
|---|---|---|
| 1 | 用户 redirect `dig > /tmp/x` 内容不进 PTY | 接受。命令本体已录 |
| 2 | tcpdump 等需 CAP_NET_RAW/ADMIN | 依赖 Pod 现有权限；P1 toolbox 镜像 securityContext 显式声明 |
| 3 | 大量输出爆 cast | 单会话 50MB 上限 + warn 帧提示用户 `-w` 落文件 |
| 4 | UTF-8 字节切断 | recorder 维护跨帧 buffer |
| 5 | 时钟漂移 | monotonic clock 计算相对时间 |
| 6 | 多会话并发 | session_id 维度隔离，元数据带 pod/ns/node |
| 7 | 终端 resize 不同步 | SIGWINCH 转发 + cast resize 帧 |
| 8 | 二进制版本与 server 不兼容 | login 接口校验 `net_tools_version` ≥ 服务端最低版本 |
| 9 | **SIGKILL/OOMKill 客户端帧丢失** | 接受。已 ack 部分由服务端保留；ringbuffer 中未发的丢失 |
| 10 | **WS 长断（>30s）会话被强制终止** | 接受。零本地写策略下不允许长断 |
| 11 | **同 PTY 被第三人 attach** | 流程 + idle timeout 缓解，技术不可根除 |
| 12 | **ops-api 节点宕机** | 已 fsync 帧不丢；MVP 阶段单副本接受会话标 aborted |

## 10. 构建与版本注入

### 10.1 设计原则

- 所有部署/运行所需的"环境敏感参数"在**构建期**通过 `-ldflags -X` 注入二进制
- 二进制运行时**零配置文件、零环境变量依赖**，直接 `kubectl cp` 进 Pod 即可运行
- Makefile 留好 `?=` 默认值与覆盖口子，便于按环境（dev / staging / prod）出多份构建
- 版本/commit/build time 也注入，`net-tools --version` 可查；登录时上报服务端

### 10.2 注入字段

二进制 `package main` 中声明：

```go
package main

// 以下变量由 Makefile 在构建时通过 -ldflags -X 注入；运行时只读
var (
    version    = "dev"        // 语义化版本，如 v0.1.0；dirty 时带 -dirty 后缀
    commit     = "unknown"    // git short SHA
    buildTime  = "unknown"    // ISO 8601 UTC，如 2026-05-02T15:04:05Z
    buildUser  = "unknown"    // who built（CI 环境为 ci）
    opsAPIURL  = ""           // ops-api 基础 URL，如 https://ops-api.internal/
    minTLS     = "1.2"        // 最低 TLS 版本（"1.2" / "1.3"），可选
)

func init() {
    if opsAPIURL == "" {
        // 防御性退出：未注入则拒绝运行（避免误用 dev 二进制连错环境）
        fmt.Fprintln(os.Stderr, "fatal: opsAPIURL not injected at build time")
        os.Exit(2)
    }
}
```

### 10.3 Makefile

```makefile
# ==== net-tools build ====

# ---- 版本与构建元信息（自动）----
VERSION    := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILD_USER := $(shell whoami 2>/dev/null || echo ci)

# ---- 环境敏感参数（构建时覆盖）----
# 用法：make build OPS_API=https://ops-api.staging.example.com
OPS_API    ?= https://ops-api.internal.example.com
MIN_TLS    ?= 1.2

# ---- ldflags ----
PKG := net-tools
LDFLAGS := -s -w \
  -X '$(PKG)/cmd/net-tools.version=$(VERSION)' \
  -X '$(PKG)/cmd/net-tools.commit=$(COMMIT)' \
  -X '$(PKG)/cmd/net-tools.buildTime=$(BUILD_TIME)' \
  -X '$(PKG)/cmd/net-tools.buildUser=$(BUILD_USER)' \
  -X '$(PKG)/cmd/net-tools.opsAPIURL=$(OPS_API)' \
  -X '$(PKG)/cmd/net-tools.minTLS=$(MIN_TLS)'

# ---- 目标 ----
.PHONY: build build-amd64 build-arm64 build-all clean version

build: build-amd64

build-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
	  go build -trimpath -ldflags="$(LDFLAGS)" \
	  -o bin/net-tools-linux-amd64 ./cmd/net-tools

build-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
	  go build -trimpath -ldflags="$(LDFLAGS)" \
	  -o bin/net-tools-linux-arm64 ./cmd/net-tools

build-all: build-amd64 build-arm64

version:
	@echo "version=$(VERSION)"
	@echo "commit=$(COMMIT)"
	@echo "build_time=$(BUILD_TIME)"
	@echo "ops_api=$(OPS_API)"

clean:
	rm -rf bin/
```

### 10.4 多环境出包

```bash
# 默认（prod）
make build-all

# staging
make build-all OPS_API=https://ops-api.staging.example.com

# dev（本地 ops-api）
make build-all OPS_API=https://ops-api.dev.example.com
```

每个环境的二进制独立产物，不会运行时切换 ops-api 地址（避免被攻击者篡改运行时变量绕过审计目标）。

### 10.5 `--version` 子命令

```
$ ./net-tools --version
net-tools v0.1.0 (commit abc1234, built 2026-05-02T15:04:05Z by ci)
ops-api: https://ops-api.internal.example.com
```

### 10.6 服务端版本兜底

- `POST /login` 校验 client.net_tools_version 是否 ≥ 服务端配置的 `min_client_version`
- 过低 → 返回 `40001` + 升级提示
- 防止旧客户端协议不兼容导致 cast 损坏

## 11. MVP 路径与里程碑

### 11.1 MVP（2-3 周）
- [ ] **Makefile + `--version` + 构建期注入**（version / commit / buildTime / opsAPIURL）
- [ ] net-tools 二进制：登录 + PTY + cast v2 + WS 推帧 + 信号处理 + 会话超时
- [ ] 密码 mask 输入
- [ ] 容器信息收集（hostname / pod / namespace / node / kernel / os / arch）
- [ ] 零本地写（bash env 继承 + history 覆盖、PR_SET_DUMPABLE）
- [ ] ops-api `POST /login` + `WSS /sessions/:id/stream`
- [ ] LDAP 集成（go-ldap）
- [ ] DB 表：`net_tools_sessions`、`net_tools_login_attempts`
- [ ] 服务端 PVC 落盘 + 收尾归档 OSS
- [ ] swagger 注释完整
- [ ] 联调脚本：`kubectl cp` + `kubectl exec` 一键体验

### 11.2 P1（1-2 周）
- [ ] toolbox 镜像（alpine + 工具集 + net-tools 二进制）
- [ ] ephemeral container 接入（`kubectl debug`）文档
- [ ] ops-fe 回放页面（`asciinema-player` 嵌入）
- [ ] 会话列表 + 检索（按用户/Pod/时间）

### 11.3 P2（1-2 周）
- [ ] kubectl 插件 `kubectl-net-tools`
- [ ] 命令分级（L1 自助 / L2 审批 / L3 禁止）
- [ ] 审批流接入
- [ ] cast 帧解析索引（敲过的命令 → 全文检索）

## 12. 开源依赖清单

| 依赖 | 用途 | 选型理由 |
|---|---|---|
| `github.com/creack/pty` | PTY master/slave | Go 生态事实标准 |
| `github.com/gorilla/websocket` | WebSocket 客户端/服务端 | 老牌、稳定、文档全 |
| `golang.org/x/term` | termios、raw mode、SIGWINCH | 标准库扩展 |
| `golang.org/x/sys/unix` | prctl、信号、ioctl | 系统调用 |
| `github.com/go-ldap/ldap/v3` | ops-api 端 LDAP bind | 主流方案 |
| `github.com/google/uuid` | session_id | |
| `github.com/golang-jwt/jwt/v5` | 短期 token 签发/校验 | |
| asciinema-player (npm, ops-fe) | 回放 | 官方播放器 |

**不引入**：asciinema 二进制、mvdan/sh、bubbletea、readline 库等。

## 13. 决策记录与待办

### 13.1 已定决策

| # | 项 | 结论 |
|---|---|---|
| 1 | 错误码体系 | 适配 ops-api 现有规范：`40101` / `40301` / `40901` / `41301` |
| 2 | 对象存储 | 服务端实现细节，客户端不参与；服务端复用 ops-api 现有 SDK |
| 3 | LDAP 配置 | 服务端定义配置结构体，**Makefile 留地址参数注入口子**，按环境出多份构建 |
| 4 | WebSocket 库 | `github.com/gorilla/websocket`（客户端 + 服务端） |
| 5 | shell 类型 | 包真实 `bash --restricted`，不自实现 REPL |
| 6 | env 策略 | 完全继承容器现有 env，仅覆盖 history 相关 + 注入 PATH 前缀；**不做敏感 env 屏蔽**，net-tools 不防御 Pod 内已存在数据 |
| 7 | 横幅 | 极简（仅版本号、用户名/密码提示、登录后工具清单与退出说明），不堆砌警告 |
| 8 | 录像存储 | 客户端零本地写；服务端唯一真相源；边收边落 PVC，收尾归档 OSS |
| 9 | 异常退出兜底 | 信号处理 + panic recover + 紧急 flush；SIGKILL 仅依赖已 ack 帧 |
| 10 | 网络断开 | 内存 ringbuffer + 30s 重连窗口；超时即终止会话（不本地落盘） |
| 11 | 工具名 | `net-tools`（二进制 / API / 路径用连字符；DB 字段 / Go 包用下划线） |
| 12 | 构建注入 | 版本号 / commit / build time / ops-api URL 全部 Makefile + ldflags 注入 |

### 13.2 暂时不管（P1+ 再处理）

- ops-fe 回放页面与路由（asciinema-player 嵌入）
- NetworkPolicy 模板与集群放行规则
- ops-api 部署形态（StatefulSet vs Deployment + PVC 等）
- 多副本 ops-api 的会话路由策略（按 session_id 一致性哈希等）

### 13.3 MVP 实现待办

见 §11.1 MVP 范围清单。建议起步顺序：

1. Makefile + `--version` + 构建期注入骨架
2. ops-api 端 `POST /login`（含 LDAP bind + session 创建 + JWT 签发）
3. 客户端登录流程（Username + 密码 mask + login API 调用）
4. WebSocket 协议骨架（client `gorilla/websocket` Dial + server upgrade + ack）
5. cast v2 recorder（仅内存，自实现 ~100 行）
6. PTY 包 bash + 三向 IO + SIGWINCH 转发
7. 信号处理 + panic recover + 紧急 flush
8. 服务端边收边落盘（PVC + 周期 fsync）+ 收尾归档
9. 联调脚本：`kubectl cp` + `kubectl exec` 一键体验
