# chatd

单文件局域网网页聊天服务。Go 后端 + SolidJS 前端，前端构建产物嵌入 Go 二进制。

## 构建

```bash
cd frontend && pnpm build   # Vite → frontend/dist/
go build -o chatd.exe .     # //go:embed frontend/dist/...
```

发布时注入版本号：

```bash
go build -ldflags "-X main.version=v0.1.0 -X main.commit=$(git rev-parse --short HEAD)" -o chatd.exe .
```

无测试、无 lint、无类型检查。`go test ./...` 和 `npm run lint` 均无配置。

## 用法

```bash
chatd                   # 默认 @channel，后台运行（fork 自身）
chatd @xxx @yyy         # 创建频道（首次启动 或 对运行中实例动态添加）
chatd -p 8080           # 默认 80，被占用则报错退出
chatd --foreground      # 前台阻塞
chatd --verbose         # 日志到 stderr
chatd -v, --version     # 显示版本
chatd -h, --help        # 显示帮助
chatd exit              # 优雅关闭（等用户离开后退出）
chatd exit -f           # 强制关闭
chatd exit -a           # 关闭所有实例（通过 glob PID 文件发现）
chatd exit -a -f        # 强制关闭所有实例
chatd exit @xxx         # 关闭指定频道
```

`chatd @xxx @yyy` 自动检测运行中的实例。如果实例已运行，则通过 HTTP 请求动态添加频道；否则启动新实例。

## 开发服务器

```bash
go run . -p 8080 --foreground --verbose & cd frontend && pnpm dev
```

Go 提供 WebSocket（`/ws`）。Vite 仅提供 UI 热更新——没有 WS 代理。必须先 `pnpm build` 一次，否则 `go run` 报错退出。

## PID 文件

- Linux/macOS: `/tmp/chatd-{port}.pid`
- Windows: `%TEMP%\chatd-{port}.pid`

文件名包含端口号，支持同一台机器多个实例共存。`exit -a` 通过 glob 匹配所有 PID 文件来发现实例，不再依赖固定端口列表。

启动时检查 PID 文件检测是否已在运行。Windows 上使用 `OpenProcess` + `GetExitCodeProcess`（不会误杀进程）。Unix 使用 `os.FindProcess` + `Signal(0)`。

## 进程隔离

启动时默认后台运行（无 `--foreground`）：
- **Windows**：`os.StartProcess` 重新启动自身，追加 `--foreground` 参数，父进程立即退出。子进程接管 PID 文件。
- **Unix**：`go runServer(...)` 在 goroutine 中启动，`time.Sleep(500ms)` 后父进程退出。

`--foreground` 模式下不写 PID 文件，直接阻塞运行并处理信号。

## 锁规则（防死锁）

- `Server.mu`（RWMutex）保护 `users` 和 `channels` map
- `Channel.mu`（RWMutex）保护 `clients` map
- **绝不在持有 write lock 时调用 `broadcastToChannel`**——它会获取 read lock，导致死锁
- **在 `handleChannels` POST 创建频道后：先 `s.mu.Unlock()`，再收集 channel list，最后 `broadcastToAll`**（`broadcastToAll` 内部获取 `s.mu.RLock()`）

## 架构

- 默认频道 `channel`（内部名称），前端显示为 `@channel`，不可退出
- 频道通过命令⾏ `@xxx` 或 `POST /channels/:name` 创建，前端不可创建
- 频道内部名无 `@`，前端仅在显示时加 `@`
- 用户侧边栏：蓝色=当前频道，绿色=已加入，灰色=未加入
- 用户可加入多个频道，切换不退出旧频道
- `Client.channels` 是 `map[string]bool`；消息按频道独立存储（前端 `Record<string, Message[]>`）
- 用户名全局唯一，重复则返回 `"username already taken"`，服务端确认后才设置 `joined=true`
- 前端是**单组件**（`frontend/src/App.tsx`，含状态/WS/渲染）
- 前端 `connectWebSocket()` 在模块作用域调用（`App.tsx:224`），非 `createEffect` 内——不要移入响应式上下文

## 前端注意事项

- `tsconfig.json` 开启 `noUnusedLocals` / `noUnusedParameters`（严格模式），修改 `App.tsx` 时注意
- 频道列表排序：`channel` 置顶，其余**未排序**（服务端返回 map 迭代顺序），见 `App.tsx:71-75`
- 前端仅存储已加入频道的消息（`state.joinedChannels.includes(ch)` 过滤），新频道系统通知只出现在用户已加入的频道中
- 依赖：SolidJS ^1.8、Tailwind ^3.4、Vite ^5、class-variance-authority、lucide-solid
- **`@solidjs/router` 在 package.json 中声明但未使用**——不要 import 或使用它，所有路由通过 App.tsx 内联状态完成
- **i18n**：前端支持中英文切换（保存在 localStorage），语言切换按钮在登录页右上角和聊天页顶部栏。系统消息通过 `key`+`params` 配对实现本地化

## HTTP API

| 端点 | 方法 | 功能 |
|------|------|------|
| `/` | GET | Web UI（通过 `html/template` 提供） |
| `/ws` | GET | WebSocket 升级 |
| `/exit` | POST | 退出（`?force=true` 强制，`?channel=xxx` 关闭指定频道） |
| `/channels/` | GET | 频道列表 JSON: `{"channels":["channel","xxx"],"users":N}` |
| `/channels/:name` | POST | 创建频道（向所有客户端广播 channel list，向 `@channel` 广播系统通知） |
| `/channels/:name` | DELETE | 删除频道（必须无用户） |
| `/assets/*` | GET | 静态资源（从 embed 读取，按扩展名设置 Content-Type） |

`handleChannels` 在同一函数内处理 GET/POST/DELETE（通过 `r.Method` 分支）。

## WebSocket 协议

客户端 → 服务端：
- `{"type":"join","channel":"xxx","username":"tom"}`
- `{"type":"message","channel":"xxx","content":"hello"}`
- `{"type":"leave","channel":"xxx"}`
- `{"type":"channels"}`

服务端 → 客户端：
- `{"type":"message","username":"tom","channel":"xxx","content":"hello","timestamp":"..."}`
- `{"type":"system","key":"user_joined","params":["tom"],"channel":"xxx"}`
- `{"type":"error","content":"..."}`
- `{"type":"close","key":"server_closing"}`
- `{"type":"channels","channels":["channel","test"]}`

系统消息仅包含 `key` 和 `params`，不含预排版文本。前端根据 locale 自行翻译。

定时 ping 间隔：**54 秒**（`writePump` 中的硬编码值）。消息时间戳使用 `time.RFC3339`。

## 渠道创建路径

1. **启动参数**：`chatd @new1 @new2` → 如果实例已在运行，逐个 `POST /channels/:name` 到运行中实例；否则启动新实例
2. **HTTP API**：`POST /channels/:name` → `handleChannels`（`main.go:532-564`）创建频道，向 `@channel` 广播系统通知，并向所有客户端广播更新后的 channel list
3. **`broadcastToAll` 注意事项**：确保在锁外调用（`POST` handler 中先 `s.mu.Unlock()`，后 `s.mu.RLock()` 收集列表，再调用 `broadcastToAll`）

## 安全

- `CheckOrigin` 返回 true（允许任意来源的 WebSocket 连接）
- 无身份验证
