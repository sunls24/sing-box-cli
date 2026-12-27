# sing-box-cli (`sb`)

面向 [sing-box](https://sing-box.sagernet.org/) 原生 `services[type=api]`（gRPC）的轻量 TUI / CLI 控制工具，支持多后端管理、节点切换、延迟测试与模式切换。

## 服务端配置

在 `sing-box` 配置中启用原生 `api` 服务：

```json
{
  "services": [
    {
      "type": "api",
      "tag": "api",
      "listen": "127.0.0.1",
      "listen_port": 9090,
      "secret": "your-secret"
    }
  ]
}
```

## 安装

从 [Releases](https://github.com/sunls24/sing-box-cli/releases/latest) 下载预编译二进制（按需替换为 `darwin_amd64` / `linux_amd64` / `linux_arm64`）：

```bash
mkdir -p ~/.local/bin
curl -fsSL https://github.com/sunls24/sing-box-cli/releases/latest/download/sb_darwin_arm64.tar.gz | tar -xzf - -C ~/.local/bin sb
```

确保 `~/.local/bin` 已加入 `$PATH`。或使用 Go 安装：

```bash
go install github.com/sunls24/sing-box-cli/cmd/sb@latest
```

## 交互界面 (TUI)

直接运行 `sb`（可用 `-b <名称>` 指定启动后端）：

```bash
sb
```

首次运行若未找到配置文件，会弹出初始配置表单；配置保存在 `~/.config/sing-box-cli/config.json`（支持 `$XDG_CONFIG_HOME`）。

| 快捷键 | 说明 |
|---|---|
| `j/k` · `↑/↓` | 移动节点 |
| `h/l` · `←/→` | 切换分组 |
| `enter` / `space` | 切换选中节点 |
| `t` / `T` | 测速当前组 / 当前节点 |
| `m` | 切换运行模式 |
| `tab` / `shift+tab` | 切换后端 |
| `a` / `e` / `d` | 新增 / 编辑 / 删除后端 |
| `r` | 重新连接 |
| `?` / `q` | 帮助 / 退出 |

## 命令行控制 (CLI)

适合脚本与 AI 调用，全局参数 `-b <名称>`（临时指定后端，不改写默认配置，适用于除 `backends` 外的子命令）与 `-json` 可放在子命令前或后：

```bash
sb backends [-json]                # 列出已配置后端（不输出密钥）
sb status [-json]                  # 查看版本、模式、分组与节点延迟
sb select [分组] <节点> [-json]    # 切换节点（单可选分组时可省略分组）
sb mode [模式] [-json]             # 查看或切换模式
sb test [分组|节点] [-json]        # 测速并等待延迟结果（单分组时可省略目标）
```
