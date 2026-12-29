<div align="center">
  <img src="resources/icon.png" width="84" height="84" alt="TokBar App Icon" />
  <h1>TokBar</h1>
  <p>原生 macOS 菜单栏 &amp; 独立窗口 AI Coding Agent Token 统计与 <code>⌘K</code> 会话检索工具</p>
  <p>
    <a href="https://tokbar.litechao.com"><strong>官网主页</strong></a>
    ·
    <a href="https://github.com/charlzyx/tokbar/releases"><strong>下载 DMG</strong></a>
    ·
    <a href="https://popleap.app">PopLeap</a>
    ·
    <a href="https://otpbar.litechao.com">OtpBar</a>
  </p>
</div>

基于纯 Go + [MyGo](https://mygo.run) 原生 GPU 渲染（零 WebView），采用 Bar 系列 Tahoe Liquid Glass 视觉语言，支持 macOS 26/27 原生 `NSGlassEffectView` 液态玻璃与浅色/深色自动跟随，并已通过 **Apple Developer ID 签名与苹果官方公证**。

## 界面预览

<p align="center">
  <img src="site/screenshots/comfy-dashboard.png" width="824" alt="TokBar 独立舒适窗口" />
</p>

<table>
  <tr>
    <td align="center" width="33%">
      <img src="site/screenshots/compact-heat.png" alt="菜单栏紧凑卡片 · 热力图" /><br />
      <sub>菜单栏卡片 · 热力图</sub>
    </td>
    <td align="center" width="33%">
      <img src="site/screenshots/compact-trend.png" alt="菜单栏紧凑卡片 · 趋势曲线" /><br />
      <sub>菜单栏卡片 · 曲线视图</sub>
    </td>
    <td align="center" width="33%">
      <img src="site/screenshots/compact-search.png" alt="⌘K 全文会话搜索" /><br />
      <sub>⌘K 会话全文检索</sub>
    </td>
  </tr>
</table>

## 主要特性

- **15 款多客户端汇总**：支持 Antigravity、Codex（含 `.zst` 归档解包）、Claude Code、Cursor、GitHub Copilot、Zed、Gemini CLI、Cline、Roo Code（含 Kilo Code）、OMP、Pi、OpenCode、Qwen Code、Factory Droid、Amp；顶栏自动隐藏本机无数据的客户端，保持清爽不拥挤。
- **原生液态玻璃 & 双窗口形态**：
  - 菜单栏紧凑卡片：原生 `NSGlassEffectView` 液态玻璃、顶栏拖动、点击外部自动收起、状态栏实时显示今日/总计 Token；主题与强调色收纳于右键菜单。
  - 独立舒适窗口：按需懒加载、原生红绿灯、自由缩放、失焦不关闭、可选显示 Dock 图标。
- **极致轻量与低资源占用**：
  - 纯 Go Universal 二进制（零 WebView），增量汇总缓存与空闲自适应轮询，大幅降低常驻内存与后台 CPU 占用。
- **`⌘K` 会话全文检索**：
  - 基于本地 SQLite FTS5 v3 + BM25（自动中英文分词，用户提问与 AI 回复权重优先）。
  - 支持按「相关 / 最近 / 用量」排序、按需预览对话原文、一键复制对应 CLI 恢复命令或打开工作目录。

## macOS 安装

> 正式发布的安装包（macOS Universal，支持 Apple Silicon 与 Intel）已使用 Apple Developer ID 签名并通过 Apple 官方公证，安装后可直接打开，无需手动清除隔离属性。

### 方式一：Homebrew（推荐）

```bash
brew install --cask charlzyx/tap/tokbar

# 已安装用户升级
brew upgrade --cask tokbar
```

### 方式二：手动下载 DMG

1. 从 [tokbar.litechao.com](https://tokbar.litechao.com/download/dmg) 或 [GitHub Releases](https://github.com/charlzyx/tokbar/releases) 下载最新的 `tokbar-<version>.dmg` 并打开，将 `TokBar.app` 拖入 `/Applications`（应用程序）目录。
2. 启动 **TokBar**：默认常驻顶部菜单栏；右键菜单栏图标可切换显示内容、浅色/深色主题、强调色、Dock 图标或打开独立窗口。

## 本地开发与构建

```bash
# 运行全部测试
go test -v ./...

# 启动热重载开发模式
go tool mygo dev

# 仅在终端输出统计摘要与索引状态
go run . --print-stats

# 本地 ad-hoc 打包测试（无需 Apple 开发者证书）
go tool mygo build -platform darwin/universal

# 使用本机 Keychain Developer ID 签名、公证并打包 DMG（通过 Keychain profile 或运行时环境变量鉴权）
TOKBAR_NOTARY_PROFILE=tokbar-notary bash scripts/release_macos.sh 0.3.1
```

## Bar 系列

- **[PopLeap](https://popleap.app)** — 纯 Swift 原生 macOS 效率套件（原 LiteBar）：菜单栏收纳、智能截屏与 60fps 录屏、剪贴板、文件暂存架、快速笔记与平滑滚动
- **[OtpBar](https://otpbar.litechao.com)** — 开源纯本地 macOS 邮箱验证码、2FA TOTP 与 AI 安全凭据菜单栏与 CLI
- **[TokBar](https://tokbar.litechao.com)** — 开源纯本地 AI Coding Agent Token 统计与 `⌘K` 会话检索工具

## License

This project is licensed under the **[MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)** (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`, see [mitnoclaude.org](https://mitnoclaude.org)).
