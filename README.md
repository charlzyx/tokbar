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

基于纯 [Blood](https://github.com/anomalyco/blood)（`v0.0.28`）+ `pkg/ui` 原生 Metal GPU 渲染 + 纯 Blood `bsqlite` FTS5 引擎与薄层 Objective-C `NSStatusItem` 托盘桥接（零 WebView、零 Electron、零 Go runtime），采用 macOS 26 Tahoe Liquid Glass (`NSGlassEffectView`) 视觉语言与浅色/深色自动跟随，并已通过 **Apple Developer ID 签名**。

> 原 Go / MyGo 实现完整保留在 `go-legacy` 分支与 `go-v0.3.1` tag。

## 主要特性

- **15 款多客户端汇总**：支持 Antigravity、Codex（含 `std.compress.zstd` `.jsonl.zst` 归档流式解包）、Claude Code、Cursor、GitHub Copilot、Zed、Gemini CLI、Cline、Roo Code（含 Kilo Code）、OMP、Pi、OpenCode、Qwen Code、Factory Droid、Amp；顶栏按用量排序自动折叠至 `+N`，保持清爽。
- **原生 Metal GPU 液态玻璃 & 双窗口形态**：
  - 菜单栏紧凑卡片（`436×612`）：无边框 `FloatingPanel` + 原生 `NSGlassEffectView` 液态玻璃、状态栏实时显示今日/总计 Token、点击外部自动收起、右键原生 `NSMenu`（主题 / 6 套强调色 / 状态栏模式 / Dock 图标切换）。
  - 独立舒适窗口（`824×736`）：按需懒加载、原生红绿灯、自由缩放、热力图与趋势图并排展示、搜索页 Master-Detail 双栏预览。
- **极致轻量与低资源占用**：
  - Apple Silicon (`arm64`) 原生单二进制（**7.4 MB**，`.app` 包 **9.5 MB**）；增量 `bsqlite` 汇总缓存（8,000+ 会话热扫描 ~230–330ms）；窗口隐藏时通过 `Window.watch_fd` + 托盘 wake pipe 挂起，空闲 CPU ~0.1%、常驻内存 ~102 MB。
- **`⌘K` 会话全文检索**：
  - 基于纯 Blood `bsqlite` FTS5 v4 + BM25（CJK 双字 + CamelCase/缩写拆分分词，`HeadTailBuf` 48KB/24KB 截断，多 chunk 聚合与 Antigravity 实时 `transcript.jsonl` 兜底，流式分批后台建索引）。
  - 支持按「相关 / 最近 / 用量」排序、按需预览对话原文、一键复制对应 CLI 恢复命令 / Session ID 或在 Finder 中打开工作目录。

## 本地开发与构建（Blood `v0.0.28` / macOS Apple Silicon）

```bash
export PATH="$HOME/.blood/bin:$PATH"

# 类型检查、静态 Lint 与全部单元测试（31 项）
blood check && blood lint && blood test

# 终端直接输出本机真实扫描摘要与 FTS5 索引状态
blood build -o build/blood-arm64/TokBar
./build/blood-arm64/TokBar --print-stats

# 终端命令行全文检索
./build/blood-arm64/TokBar --search "感觉蛮卡的"

# 无头 Metal GPU 渲染全套浅/深色 & 搜索截图（--live-data 使用本机真实数据）
./build/blood-arm64/TokBar --screenshot build/screenshots --live-data

# 编译、Developer ID 签名、校验并安装到 /Applications/TokBar.app
bash scripts/build_blood_macos.sh --install

# 无开发者证书时使用 ad-hoc 签名打包测试
bash scripts/build_blood_macos.sh --allow-adhoc
```

## 架构概览

| 模块 | 说明 |
|---|---|
| `src/types.blood` | 公共领域模型、15 款客户端枚举与格式化工具 |
| `src/proto.blood` | Antigravity Protobuf 零拷贝线协议解析 |
| `src/scanners_core.blood` / `src/scanners_extra.blood` | 15 款 AI 编码工具扫描器与流式 JSONL/Zstd/SQLite 读取 |
| `src/aggregator.blood` | `bsqlite` 增量汇总缓存（`scan_cache_blood_v1.sqlite`）与并发聚合器 |
| `src/segment.blood` / `src/search_index.blood` / `src/preview.blood` | CJK+CamelCase 分词、流式分批 FTS5+BM25 引擎与按需对话预览 |
| `mac/tray_mac.m` / `src/tray_ffi.blood` / `src/prefs.blood` | 原生 Objective-C ARC `NSStatusItem` 托盘/右键菜单 FFI 与偏好持久化 |
| `src/theme.blood` / `src/charts.blood` / `src/search_view.blood` / `src/view.blood` / `src/main.blood` | Metal GPU Liquid Glass 界面、热力图/曲线图/柱状图、⌘K 搜索与多窗口事件循环 |
| `scripts/build_blood_macos.sh` | Apple Silicon `.app` 组装、`AppIcon.icns` 生成、签名校验与安装脚本 |

## License

This project is licensed under the **[MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)** (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`, see [mitnoclaude.org](https://mitnoclaude.org)).
