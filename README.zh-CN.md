# AlayaCore

[English](README.md) | [中文](README.zh-CN.md)

[![Go Version](https://img.shields.io/badge/Go-1.26.1-blue?logo=go)]()
[![License](https://img.shields.io/badge/license-MIT-green)]()
[![Release](https://img.shields.io/github/v/release/alayacore/alayacore?logo=github)](https://github.com/alayacore/alayacore/releases)

一个快速、极简的 AI Agent，适用于终端、脚本和程序化控制。

## 目录

- [模式](#模式)
- [快速开始](#快速开始)
- [功能特性](#功能特性)
- [系统要求](#系统要求)
- [从源码构建](#从源码构建)
- [Anthropic API 说明](#anthropic-api-说明)
- [文档](#文档)
- [许可证](#许可证)

## 模式

**TUI 模式** — 分栏界面，支持流式输出、home 行键盘导航和会话管理。

![AlayaCore demo](misc/alayacore-demo.gif)

**Plain IO 模式** — 无 TUI 的纯文本交互模式，通过 stdin/stdout 工作（任何终端都可用）。

![AlayaCore plainio demo](misc/alayacore-demo-plainio.gif)

**Terse IO 模式** — 读取整个 stdin 作为一个 prompt 或命令，只输出最终答案（stdout 保持纯净，错误走 stderr）。注意：此模式拒绝 `--tool-confirm` —— stdin 被当作提示消耗，工具确认无法应答。

![AlayaCore terseio demo](misc/alayacore-demo-terseio.gif)

**Raw IO 模式** — 完整的控制权，通过原始帧（frame）与其他程序集成（stdin/stdout）。

![AlayaCore rawio demo](misc/alayacore-demo-rawio.gif)

AlayaCore 可连接任何兼容 OpenAI、Anthropic 或 Gemini 的 LLM，并为其提供读取、写入、编辑文件和执行命令的能力——支持会话持久化和多步骤智能工具调用循环。相同的 Agent 核心驱动所有四种模式：**TUI**（交互式终端界面）、**Plain IO**（无 TUI 的交互式纯文本模式）、**Terse IO**（只输出最终答案的管道/脚本模式）和 **Raw IO**（原始帧程序化控制模式）。

**模式速查：** 交互 TUI → 运行 `alayacore` · 无 TUI 的交互 → `--plainio` · 脚本/管道 → `--terseio` · 程序化控制 → `--rawio`

## 快速开始

**方式一：** 从 [GitHub Releases](https://github.com/alayacore/alayacore/releases) 下载对应平台的二进制文件，解压后将其添加到 `PATH` 环境变量中。

**方式二：** 使用 Go 安装：

```sh
go install github.com/alayacore/alayacore@latest
```

然后运行 `alayacore`。

首次运行时，AlayaCore 会自动在 `~/.alayacore/model.conf` 创建默认模型配置，预配置为 Ollama。你可以编辑该文件以指向你偏好的提供商。

脚本和管道用法——一个 prompt 进，只有最终答案出：

```sh
echo "what is 2+2?" | alayacore --terseio
```

> 查看[快速入门指南](docs/getting-started.md)了解 CLI 参数、示例和详细设置。

## 功能特性

### 核心（所有适配器通用）

- 🤖 **自主工具调用循环** — LLM 规划、调用工具并迭代，直到任务完成（默认无步骤限制，可通过 `--max-steps` 可选设限）。
- 🛠️ **五种内置工具** — `read_file`、`edit_file`、`write_file`、`execute_command`、`search_content`。通过 `--builtin-tools` 控制（默认全部启用）。
- 🌐 **跨平台** — 支持 Linux、macOS 和 Windows。`execute_command` 工具可自动检测 shell（Unix 上为 bash/zsh/sh，Windows 上为 PowerShell/cmd）。TUI 通过 ANSI 转义序列渲染；在 Windows 上程序会主动向控制台申请启用该能力，因此 Windows Terminal 与 Windows 10+ 的 `cmd`/PowerShell 均可运行，行为差异见[文档](docs/tui.md#windows-consoles)。
- 🧠 **支持任何 LLM 提供商** — OpenAI（Chat Completions 与 Responses）、Anthropic、Gemini、DeepSeek、Qwen、Ollama、LM Studio。一个配置文件支持多个模型，运行时可切换。
- 🔗 **MCP 支持** — 通过 `mcp.conf` 连接外部 [Model Context Protocol](https://modelcontextprotocol.io) 服务器，扩展数据库查询、API 访问、代码分析等能力。
- 💾 **会话持久化** — 使用 `--session` 时自动保存和恢复对话；随时 `:save`（任务进行中也行）都会快照所有已完成的步骤。
- ✂️ **自动摘要** — 当上下文接近模型上限时，自动压缩较早的对话轮次，让长会话保持在上下文窗口内（`--auto-summarize <百分比>`）。
- 🎯 **技能系统** — 可按照 [Agent Skills](https://agentskills.io) 规范扩展指令包来增强 Agent 能力。
- ✅ **可配置的工具确认** — 通过 `--tool-confirm` 对指定工具要求手动批准。

### TUI（终端界面）

- 🖥️ **流式输出** — 实时显示，支持虚拟滚动、可折叠窗口；光标用 vi 的 `j`/`k`、`H`/`M`/`L` 以及 `G`（带计数即第 N 条窗口）移动，并支持 vi 的计数前缀（`12j`）；方向键、`Ctrl+E`/`Ctrl+Y` 与滚轮移动画面，滚回底部即重新接上自动跟随。
- ⚡ **提供商速度跟踪** — 状态栏实时显示最近一步的端到端 tok/s 与首令牌时间（TTFT）（见 [速度跟踪](docs/speed-tracking.md)）。
- 📊 **Markdown 渲染** — 助手输出的 Markdown（当前为表格）默认渲染；在展开窗口上按 `r` 切换原始/渲染视图（`--no-markdown` 可关闭默认渲染）。
- 📷 **多模态输入** — 通过 `Ctrl+A` 附加图片、音频、视频或文档；模型也能自己用 `read_file` 读取媒体。实际可达的类型取决于协议**和模型**——图片四个协议都行，音频需要 Chat Completions、Responses 或 Gemini，视频需要 Chat Completions 或 Gemini，文档需要 Responses、Anthropic 或 Gemini——而模型在 `input_modalities` 里声明得更少时，收到的也会少于协议所能承载的（详见 [providers.md](docs/providers.md)、[configuration.md](docs/configuration.md#input-modalities-input_modalities)）。
- 🎨 **主题系统** — 可自定义配色方案，支持实时切换。
- ⌨️ **模型选择器、主题选择器、帮助窗口** — 基于覆盖层的 UI 组件，运行时配置。

### Plain IO（`--plainio`）

- 📟 **无需 TUI 的交互** — 通过 stdin/stdout 输出完整纯文本记录（prompt 回显、推理、工具调用、结果）。

### Terse IO（`--terseio`）

- 🎯 **只要答案** — 把整个 stdin 作为一个 prompt（若以 `:` 开头则作为一条命令），只输出最终答案（错误走 stderr，退出码反映成败）。适合管道和脚本。

### Raw IO（`--rawio`）

- 🔌 **程序化控制** — stdin/stdout 上的原始帧，用于自定义集成。

## 系统要求

- **操作系统**：Linux、macOS 或 Windows
- **终端**：TUI 依赖 ANSI 转义序列。Windows 上，Windows Terminal（Windows 11 的默认终端）为完整支持；传统控制台宿主同样可用——程序会自行启用序列处理——但它实现的能力更少，见 [Windows 控制台](docs/tui.md#windows-consoles)。完全无法使用该能力时，可改用纯文本适配器（`--plainio`、`--terseio`、`--rawio`）。
- **注意**：`search_content` 工具需要系统中安装 [ripgrep](https://github.com/BurntSushi/ripgrep) (`rg`)。

## 从源码构建

**前置要求**：[Go 1.26.1+](https://go.dev/dl/)

```sh
git clone https://github.com/alayacore/alayacore.git
cd alayacore
go build -o alayacore .
```

**运行测试**：

```sh
make test
```

`make test` 在缺少 `tmux` 或 `ripgrep` 时拒绝启动——测试套件两者都需要——并以打乱的顺序运行，即 CI 使用的顺序。直接 `go test ./...` 会跳过依赖它们的测试（见[开发规范](docs/development-principles.md#a-skipped-test-is-not-a-passing-test)）。

## Anthropic API 说明

AlayaCore **不在请求体中发送** Anthropic 专用的 `cache_control` 字段。本项目面向兼容 Anthropic 协议的提供商（DeepSeek、MiniMax、MiMo、Ollama、LM Studio 等），这些提供商透明地处理缓存。

如果你直接连接 Anthropic API 并希望使用提示缓存，请在 AlayaCore 与 Anthropic 之间放置一个代理，在 JSON 请求体中注入 `"cache_control":{"type":"ephemeral"}`。可使用 [mitmproxy](https://mitmproxy.org/)、OpenResty（nginx + Lua）或自行编写小型脚本等方式实现。

详见 [providers.md](docs/providers.md) 中提供商相关的注意事项。

## 文档

| 文档 | 说明 |
|------|------|
| [快速入门](docs/getting-started.md) | 安装、CLI 参数和使用示例 |
| [命令](docs/commands.md) | 所有会话命令（`:save`、`:cancel`、`:fork` 等） |
| [配置](docs/configuration.md) | 模型配置、运行时配置和主题 |
| [终端 UI](docs/tui.md) | 快捷键、命令、窗口和导航 |
| [Plain IO 模式](docs/plainio.md) | 无 TUI 的交互式纯文本 stdin/stdout |
| [Terse IO 模式](docs/terseio.md) | 将整个 stdin 作为一个 prompt 或命令，只输出最终答案 |
| [Raw IO 模式](docs/rawio.md) | 用于程序化控制的原始帧 |
| [Adapter Guide](adapter-guide/README.md) | Raw IO 协议参考 — 帧格式、标签、adapter 实现指南 |
| [技能系统](docs/skills.md) | Agent Skills 规范、目录结构、SKILL.md 格式 |
| [MCP](docs/mcp.md) | Model Context Protocol — 连接外部 MCP 服务器扩展工具集 |
| [MCP OAuth](docs/oauth.md) | MCP 服务器的 OAuth 2.1 authorization_code 授权流程 |
| [架构](docs/architecture.md) | 分层架构、帧协议（frame protocol）、数据流、设计决策 |
| [步骤消息](docs/step-messages.md) | 智能体步骤中的消息结构（assistant + tool 结果） |
| [提供商](docs/providers.md) | 提供商特定的注意事项（多模态媒体能力矩阵、tool call 分块、null 参数、推理模式） |
| [工具输入修复](docs/tool-input-repair.md) | 如何根据 JSON Schema 修复 LLM 的错误工具输入 |
| [上下文跟踪](docs/context-tracking.md) | 上下文令牌的跟踪与显示方式 |
| [速度跟踪](docs/speed-tracking.md) | 提供商速度（tok/s、TTFT）的测量与显示方式 |
| [错误处理](docs/error-handling.md) | LLM API 错误检测与传播 |
| [工具执行](docs/tool-execution.md) | 并发的工具执行，每个工具独立等待用户确认（MCP 风格） |
| [输出截断](docs/truncation.md) | 大型工具输出的上下文预算处理方式 |
| [Markdown 渲染](docs/markdown-rendering.md) | 助手窗口中表格的排版、重排与边框处理 |
| [依赖](docs/dependencies.md) | 第三方依赖及其必要性说明 |
| [TUI 架构](docs/tui-architecture.md) | Elm 架构与 TUI 内部设计 |
| [开发原则](docs/development-principles.md) | 项目约定 — adapter/agent 隔离、测试与代码风格 |
| [词汇表](docs/vocabulary.md) | 一名一物 — 代码与文档使用的术语，以及禁止使用的词 |

**内部设计文档**：[docs/internal/](docs/internal/)

## 许可证

MIT
