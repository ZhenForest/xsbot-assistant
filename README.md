# xsbot-assistant

xsbot-assistant 是 [xsbot-core](https://github.com/ZhenForest/xsbot-core) 的 QQ 群聊插件，支持图片理解、文件附件问答、天气、网页搜索、正文读取和每日定时消息。同一个群的聊天和定时消息共用群人格、工具权限和记忆。

## 构建 0.3.2

准备 Linux/amd64、Go **1.27.3**、Git、GCC 和 C 开发库。Core 与 `.so` 在同一个检出目录中使用同一工具链、SDK 源码和构建参数。此版本的 Core 提交固定为 `91a76feacfc357fee2d91848b60359af062869c3`。如果已有公开 Core 的本地检出，可将 `CORE_REPO` 设为该目录的绝对路径。

在插件源码根目录运行以下命令。构建产物会留在命令打印的临时目录中。

```sh
set -eu
assistant_src=$(pwd -P)
core_repo=${CORE_REPO:-https://github.com/ZhenForest/xsbot-core.git}
core_commit=91a76feacfc357fee2d91848b60359af062869c3

export GOENV=off GOFLAGS= GOWORK=off GOTOOLCHAIN=local
export GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=1 CC=gcc
test "$(uname -s)" = Linux
test "$(uname -m)" = x86_64
test "$(go env GOVERSION)" = go1.27.3

work=$(mktemp -d)
git clone --no-checkout "$core_repo" "$work/core"
git -C "$work/core" checkout --detach "$core_commit"
mkdir -p "$work/core/examples/xsbot-assistant" "$work/out"
cp "$assistant_src/"*.go "$work/core/examples/xsbot-assistant/"
cd "$work/core"

go build -mod=vendor -trimpath -buildvcs=false -o "$work/out/bot-core" ./cmd/bot-core
go build -mod=vendor -trimpath -buildvcs=false -buildmode=plugin \
    -o "$work/out/xsbot-assistant.so" ./examples/xsbot-assistant
printf 'Build output: %s\n' "$work/out"
```

需要验证 Go 代码变更时，在上述临时目录的 `core/` 下按影响范围选用测试或 `go vet`。已有适用于本次变更和目标环境的结果时直接复用。

```sh
go test -mod=vendor ./examples/xsbot-assistant
go vet -mod=vendor ./examples/xsbot-assistant
```

## 安装和配置

1. 按公开 Core 的文档配置独立的 OneBot 11 协议端和 Core 运行目录。将同次构建出的 `xsbot-assistant.so` 放入该运行目录的 `plugins/`，手动启动同次构建的 `bot-core`。
2. 在 **插件管理 → xsbot-assistant → 配置** 填写自己的模型凭据。首次配置、更换凭据或排障时，可按需测试模型连接。该操作会实际调用模型，可能产生费用。为目标群配置群人格并按需授权工具、启用图片理解或设置每日定时任务。会话身份、关系和说话方式由群人格设定。
3. Core 首次注册插件时生成空 Rule。为目标群提交入站 Rule 后再测试消息。定时任务使用该群的模型、权限和记忆。

## 配置页

在「基本配置」填写服务地址和凭据，在「数值参数」调整预算、历史轮数和超时。「群聊配置」和「每日定时任务」可逐项展开，超过 5 项时可按群号、备注或执行时间筛选。切换分区保留草稿，「保存并生效」一次提交全部配置，筛选隐藏的条目也会保留。

保存后在「管理操作」测试连接、查询运行或管理记忆。若提示已保存但重新读取失败，请重新打开配置。保存请求漏传已有定时任务列表时会被拒绝，主动删除全部任务仍可提交空列表。

## 按群授权工具

在「群聊配置」展开目标群，勾选需要的工具，再点「保存并生效」。旧版保存的工具权限会自动回显，无需重新授权；新群默认全部关闭。要撤销该群的全部工具权限，取消全部勾选后保存。每日定时任务沿用目标群的权限，「允许解析文件附件」单独设置。

| 勾选项 | 用途 |
| --- | --- |
| DeepSeek 原生搜索 | 由模型服务搜索近期信息；开启思考时可多步检索。 |
| DeepSeek 阅读链接 | 让模型服务读取本条消息中的网页。 |
| 独立网页搜索 | 通过单独的 Search 接口查找网页候选。 |
| 独立网页读取 | 通过单独的 Fetch 接口读取网页正文。 |
| 逐日天气 | 查询中国大陆城市或区县某一天的天气。 |

0.3.2 根据群授权、思考和图片理解设置向模型说明本轮能力。对近期变化、陌生事物和需要核实的公开事实，提示模型主动查询。是否调用仍由模型决定，插件不会为此另发判断请求。

**只用独立搜索、网页读取和天气**时，勾选表中后三项，关闭两项原生工具。模型直接选择 `web_search`、`web_fetch` 和 `get_weather`，三项每轮合计最多调用三次。Search / Fetch 基址与模型基址相同且独立凭据留空时，插件沿用模型凭据。启用图片理解后，可以根据图中文字和特征提取关键词搜索。

切换工具后无需清空记忆。可在「查询运行详情」中查看 `usage.search_calls`、`usage.fetch_calls` 和 `usage.weather_api_calls`。这些字段统计上游请求，天气命中缓存时可能不会发出新请求。

原生工具使用 `deepseek` 协议和 `deepseek-flash`，沿用已保存的思考开关和强度，由模型决定是否调用。开启思考且同时授权两项原生工具时，不单独执行阅读链接；若需要在思考模式专门阅读链接，只勾选「DeepSeek 阅读链接」。使用原生搜索并同时声明函数工具时，请开启思考，避免服务端拒绝请求。

群里只发送回答正文，不自动追加来源列表或插入引用编号。需要出处或链接时，可在提问中明确说明。

## 群聊触发与附件

Core Rule 放行后，直接 @ 机器人并发送正文、QQ 黄脸或图片即可触发回复。只 @ 并引用一条有内容的消息也可触发。只有空白 @ 时保持静默。

「允许解析文件附件」默认关闭，按群启用。可以回复一条文件消息并直接 @ 机器人，也可以在同一条消息里直接 @ 机器人并发送附件。一次读取一份附件，省略问题时，由群人格和对话语境决定如何回应。原件上限为 20 MiB，并受 Core 媒体配置限制。

| 文件 | 处理方式 |
| --- | --- |
| PDF、Word、PowerPoint、BMP、TIFF | 通过 DeepSeek Files 图文解析。 |
| 纯文本、Excel（XLS、XLSX）、电子书（EPUB、MOBI） | 通过 DeepSeek Files 作为 `user_data` 上传。 |
| JPEG、PNG、GIF、WebP | 使用原生图片理解。作为 QQ 文件发送时，同时开启附件解析和图片理解。 |

文档、表格、电子书和纯文本使用 `deepseek` 协议和 `deepseek-flash`。QQ 文件附件有效期为 1 小时，文件 ID 仅用于本轮问答。普通 QQ 图片消息的有效期为 2 小时。 [DeepSeek 文件格式与解析](https://api-docs.deepseek.com/zh-cn/guides/document_parsing/)

模型和摘要服务会收到用于生成回复的群聊内容。启用图片理解或附件解析后，相关图片和附件会上传至配置的 Files 服务。天气和独立 Search / Fetch 使用各自配置的服务；原生联网由模型服务执行。群记忆和插件配置保存在 Core 分配的插件数据目录中。

## 发布内容与许可

本仓库提供插件源码、模拟测试、构建说明和许可证。已编译产物、运行配置、群 Rule、凭据、群记忆、日志和部署资料保存在各自的构建或运行环境。

项目自有源码采用 Apache-2.0。构建时原样使用固定 Core 检出的 SDK 和 vendor 依赖。 [LICENSE](LICENSE) · [NOTICE](NOTICE) · [Core 的第三方声明](https://github.com/ZhenForest/xsbot-core/blob/91a76feacfc357fee2d91848b60359af062869c3/THIRD_PARTY_NOTICES.md)
