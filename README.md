<div align="center">
  <img src="resources/icon.png" width="84" height="84" alt="TokBar App Icon" />
  <h1>TokBar</h1>
  <p>原生 macOS 菜单栏 &amp; 独立窗口 AI Coding Agent Token 统计与 <code>⌘K</code> 会话检索工具</p>
  <p>
    <a href="https://tokbar.pages.dev"><strong>官网主页</strong></a>
    ·
    <a href="https://github.com/charlzyx/tokbar/releases"><strong>下载 DMG</strong></a>
  </p>
</div>

基于纯 Go + [MyGo](https://mygo.run) 原生 GPU 渲染（零 WebView），支持系统级 `VibrancyGlass` 液态玻璃与浅色/深色自动跟随。

## 界面预览

<p align="center">
  <img src="site/screenshots/comfy-dashboard.png" width="824" alt="TokBar 独立舒适窗口" />
</p>

<table>
  <tr>
    <td align="center" width="33%">
      <img src="site/screenshots/compact-heat.png" alt="菜单栏紧凑卡片 · 热力图（浅色）" /><br />
      <sub>菜单栏卡片 · 热力图</sub>
    </td>
    <td align="center" width="33%">
      <img src="site/screenshots/compact-trend.png" alt="菜单栏紧凑卡片 · 趋势曲线（深色）" /><br />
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
- **双窗口形态**：
  - 菜单栏紧凑卡片（`436 × 612`）：支持顶栏拖动、点击外部自动收起、状态栏实时显示今日/总计 Token。
  - 独立舒适窗口（`824 × 736`）：原生红绿灯、自由缩放、失焦不关闭、可选显示 Dock 图标。
- **可视化图表与交互**：
  - 活跃热力图（日历 / 星期 × 时段，支持 Token / 次数切换与悬浮详情提示）。
  - 每日趋势（入/出/缓堆叠柱状图 / 平滑曲线面积图切换）。
  - 模型用量排行：顶栏吸顶 + 主体无滚动条流畅滚动浏览全部模型。
- **`⌘K` 会话全文检索**：
  - 基于本地 SQLite FTS5 + BM25（自动中英文分词，用户提问与 AI 回复权重优先）。
  - 支持按「相关 / 最近 / 用量」排序、按需预览对话原文、一键复制对应 CLI 恢复命令或打开工作目录。

## macOS 安装

### 方式一：Homebrew（推荐）

```bash
brew install --cask charlzyx/tap/tokbar
```

（Cask 已内置 `postflight` 自动清除隔离属性，安装完成后可直接从应用程序或聚光灯启动。）

### 方式二：手动下载 DMG

1. 从 [Releases](https://github.com/charlzyx/tokbar/releases) 下载最新的 `.dmg` 镜像并打开，将 `TokBar.app` 拖入 `/Applications`（应用程序）目录。
2. 由于本地构建使用 ad-hoc 签名、未经过 Apple 公证，首次打开若系统提示**“TokBar 已损坏，无法打开”**或**“无法验证开发者”**，请在终端执行以下命令清除隔离属性：

   ```bash
   xattr -cr /Applications/TokBar.app
   ```

3. 启动 **TokBar**：默认常驻顶部菜单栏；右键菜单栏图标可切换显示内容、开启 Dock 图标或打开独立窗口。

## 本地开发与构建

```bash
# 运行全部测试
go test -v ./...

# 启动热重载开发模式
go tool mygo dev

# 仅在终端输出统计摘要与索引状态
go run . --print-stats

# 打包 macOS 通用版本 (.app + .dmg，输出至 ./build)
go tool mygo build -platform darwin/universal
```
