# chatd

单文件局域网在线网页聊天服务。

## 使用

启动服务：

```bash
chatd
```

浏览器打开 `http://127.0.0.1`，输入用户名即可聊天。默认频道 `@channel`。

创建新频道：

```bash
chatd @games @random
```

浏览器中自动出现新频道，点击切换。

关闭服务：

```bash
chatd exit         # 等人走完再关
chatd exit -f      # 马上关
```

不同端口可同时运行多个实例，互不影响。`exit -a` 会关掉所有。

## 选项

| 选项 | 说明 |
|------|------|
| `-p 8080` | 端口（默认 80） |
| `--foreground` | 前台运行 |
| `--verbose` | 显示日志 |
| `@xxx` | 创建频道 |
| `exit` | 退出服务 |
| `exit -f` | 强制退出 |
| `exit -a` | 退出所有实例 |
| `exit @xxx` | 关闭指定频道|
| `-h`, `--help` | 帮助 |
| `-v`, `--version` | 版本号 |

## 构建

需要 Go 1.21+ 和 pnpm。

```bash
cd frontend && pnpm install && pnpm build
cd .. && go build -o chatd.exe .
```

开发：

```bash
go run . -p 8080 --foreground --verbose & cd frontend && pnpm dev
```
