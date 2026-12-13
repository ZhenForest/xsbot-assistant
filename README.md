# xsbot-assistant

xsbot-assistant 是 [xsbot-core](https://github.com/ZhenForest/xsbot-core) 的 QQ 群聊插件，支持图片理解、文件附件问答、天气、网页搜索、正文读取和定时消息。同一个群的聊天和定时消息共用群人格、工具权限和记忆。

## 构建 0.5.0

准备 Linux/amd64、Go **1.27.3**、Git、GCC 和 C 开发库。Core 与 `.so` 在同一个检出目录中使用同一工具链、SDK 源码和构建参数。此版本的 Core 提交固定为 `fc26a7092968eff266d6e20e45df83ea940319c0`。如果已有公开 Core 的本地检出，可将 `CORE_REPO` 设为该目录的绝对路径。

在插件源码根目录运行以下命令。插件使用 MIT 许可的 [robfig/cron v3.0.1](https://github.com/robfig/cron/tree/v3.0.1)。请准备好 Go 模块代理或已缓存的依赖。以下步骤仅在临时构建目录内补充依赖并生成 vendor。构建产物会留在命令打印的临时目录中。

```sh
set -eu
assistant_src=$(pwd -P)
core_repo=${CORE_REPO:-https://github.com/ZhenForest/xsbot-core.git}
core_commit=fc26a7092968eff266d6e20e45df83ea940319c0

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
go mod edit -require=github.com/robfig/cron/v3@v3.0.1
cat >> go.sum <<'SUM'
github.com/robfig/cron/v3 v3.0.1 h1:WdRxkvbJztn8LMz/QEvLN5sBU+xKpSqwwUO1Pjr4qDs=
github.com/robfig/cron/v3 v3.0.1/go.mod h1:eQICP3HwyT7UooqI/z+Ov+PtYAWygg1TEWWzGIFLtro=
SUM
go mod vendor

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
2. 在 **插件管理 → xsbot-assistant → 配置** 填写自己的模型凭据。首次配置、更换凭据或排障时，可按需测试模型连接。该操作会实际调用模型，可能产生费用。为目标群配置群人格并按需授权工具、启用图片理解或设置定时任务。会话身份、关系和说话方式由群人格设定。
3. Core 首次注册插件时生成空 Rule。为目标群提交入站 Rule 后再测试消息。定时任务使用该群的模型、权限和记忆。

## 配置页

在「基本配置」填写服务地址和凭据，在「数值参数」调整预算、历史轮数和超时，在「[工具记忆](#工具记忆)」选择要清理的工具并设置保留期限和轮数。「群聊配置」和「定时任务」可逐项展开，超过 5 项时可按群号、备注或执行时间筛选。切换分区保留草稿，「保存并生效」一次提交全部配置，筛选隐藏的条目也会保留。

保存后在「管理操作」测试连接、查询运行或管理记忆。若提示已保存但重新读取失败，请重新打开配置。保存请求漏传已有定时任务列表时会被拒绝，主动删除全部任务仍可提交空列表。

## 定时任务

在「定时任务」添加一项，指定已配置的群、执行规则、时区和交给 AI 的指令。点击「预览执行时间」可在保存前查看接下来最多五次执行时间。Web 新建的任务默认停用，打开开关后保存。每次触发均调用本群 AI，使用本群记忆和工具。

| 方式 | 示例和说明 |
| --- | --- |
| 仅一次、指定日期 | 单次选择一个日期和时间。多个日期最多 64 个。 |
| 每天、每周、每月 | 支持每隔 N 天、周或月。可多选星期、每月日期和月底，缺失日期跳过。同一天可选多个时间点。 |
| 每年 | 填写 MM-DD，例如 02-29 只在闰年执行。 |
| 固定间隔 | 1 至 10000 分钟。无开始日期时从创建所在分钟起算，指定开始日期则以当天零点为基准。 |
| 自定义 Cron | 五段表达式，顺序为分、时、日、月、周，周日为 0。例 `0 8 * * 1-5` 为周一至周五 08:00。连续每隔 45 分钟请用固定间隔。 |

时区默认 Asia/Shanghai。起止日期包含当天。剩余次数 -1 表示不限，正整数按实际调度触发扣减，失败也计一次。达到上限或不再有后续时间时，完成本轮后停用，也可勾选到期自动删除。执行和重试期间跳过重叠时间点，不额外计次。离线错过的提醒默认跳过，可在补发期限内于重启后补最近一次。

明确失败后每隔 30 秒重试，最多 3 次。已生成答复而明确未发送时会复用答复。发送结果不确定时停止重发。所有尝试均明确失败后，直接尝试发送一次错误通知。单群上限和同一任务最短间隔可在「数值参数」调整，插件合计最多 32 项。

**群内管理默认关闭。** 在「群聊配置」授权后，所有群成员和定时任务都可以通过 AI 管理本群全部任务，包括由 Web 创建的任务。工具 `manage_schedule` 提供 `list`、`get`、`create`、`update`、`enable`、`disable`、`delete`。例如「每周一三五早上八点查广州天气，执行十次后删除」。通过工具创建时默认开启，写入成功立即生效。可在管理页核对结果。撤销工具授权不会暂停已有计划。

## 工具记忆

在「插件管理 → xsbot-assistant → 配置 → 工具记忆」中勾选要限制的工具，填写保留时间和轮数，再点击「保存并生效」。工具调用权限仍在「群聊配置」中按群设置。

| 设置 | 默认值 | 可选范围 |
| --- | --- | --- |
| 参与清理的工具 | 独立网页搜索、独立网页读取 | 逐日天气也可勾选。全部取消勾选即关闭清理。 |
| 保留时间 | 60 分钟 | 0–1440 分钟，从该轮发送确认时起算。 |
| 保留工具问答轮数 | 10 轮 | 0–100 轮，所选工具共用名额。 |

**超过时间或轮数任一上限就清理。** 恰好到时仍保留。任一数值为 0 时，所选结果仅供当轮使用。所有群共用设置，每群独立计数。同一轮搜索一次、读取两次只占一轮，普通聊天不占名额。定时问答和群聊按相同规则计算，计数以已保存的调用记录为准，包括无结果、错误或已清理的调用。

例如，按默认设置，发起第 11 轮工具问答时仍能使用最近一小时内前 10 轮的结果。第 11 轮发送成功后，第 1 轮选中工具的结果会换成过期提示。提问、最终回答、推理和来源记录都会保留。后续可按需重新搜索或提供网址重读。

请求前先过滤过期结果，再估算输入和判断是否摘要。空闲时不扫描文件，过期结果可能留在磁盘直至下次成功提交，上一版备份也可能包含原文。放宽设置不会恢复已清理的结果。整体历史摘要和单群 8 MiB 文件上限仍然生效。

## 从旧版升级

- 0.4.0 每日任务自动沿用原 ID、执行时间、时区、目标群和启用状态，默认不限次数。请备份配置和插件数据目录。回退时恢复匹配版本的程序、配置和运行台账。

- 备份配置和群记忆，配套更新 Core 和插件，重新加载管理页。旧配置缺少 `tool_memory` 时自动使用上表默认值，旧记忆无需清空。若回退到 0.3.2，旧版不能读取新增的 `tool_memory` 对象，需恢复兼容配置。
- 新建配置的聊天输入预算为 393216 估算单位，历史上限为 1000 轮，压缩时保留近期 100 轮，摘要输出上限为 32768 Token。聊天最大生成仍为 8192 Token，总期限为 180 秒。升级保留已保存的数值。

## 按群授权工具

本项目使用**独立网页搜索、独立网页读取和逐日天气**。配置页仍保留「DeepSeek 原生搜索」和「DeepSeek 阅读链接」。采用这套配置时，请取消勾选这两项。已有群会保留之前保存的权限，升级不会自动关闭原生工具。

在「群聊配置」展开目标群，按需勾选下表中的工具，点击「保存并生效」。新群默认不授权任何工具。调整权限无需重启服务或清空记忆。定时任务沿用目标群的权限，「允许解析文件附件」单独设置。

| 勾选项 | 工具名 | 用途 |
| --- | --- | --- |
| 独立网页搜索 | `web_search` | 按关键词查找候选网页。开启图片理解后，可从图中文字或特征提取关键词。 |
| 独立网页读取 | `web_fetch` | 读取对话中指定的公开网址或本轮搜索结果的正文。 |
| 定时任务管理 | `manage_schedule` | 允许全体群成员及定时任务管理本群的计划。 |
| 逐日天气 | `get_weather` | 查询中国大陆城市或区县未来七天内（含今天）某一天的天气。 |

搜索后需要核对原文时，同时授权搜索和读取。在「基本配置」中核对 Search / Fetch 基址和凭据。基址与模型基址相同且独立凭据留空时，插件沿用模型凭据。

插件根据群授权、思考和图片理解设置向模型说明本轮能力。遇到近期变化、陌生事物或需要核实的公开事实时，插件提示模型主动查询。模型自行决定是否调用工具，本地工具每轮合计最多调用三次。

「测试模型连接」只检查模型接口。要确认独立接口的请求情况，在「查询运行详情」中查看 `usage.search_calls`、`usage.fetch_calls` 和 `usage.weather_api_calls`。这些字段统计上游请求，天气命中缓存时可能不会发出新请求。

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

模型和摘要服务会收到用于生成回复的群聊内容。启用图片理解或附件解析后，相关图片和附件会上传至配置的 Files 服务。天气和独立 Search / Fetch 使用各自配置的服务。若仍授权原生联网工具，模型服务也可执行联网查询。群记忆和插件配置保存在 Core 分配的插件数据目录中。

## 发布内容与许可

本仓库提供插件源码、模拟测试、构建说明和许可证。已编译产物、运行配置、群 Rule、凭据、群记忆、日志和部署资料保存在各自的构建或运行环境。

项目自有源码采用 Apache-2.0。使用固定 Core 的 SDK、已锁定的依赖和 [robfig/cron 的 MIT 许可](https://github.com/robfig/cron/blob/v3.0.1/LICENSE)。 [LICENSE](LICENSE) · [NOTICE](NOTICE) · [Core 的第三方声明](https://github.com/ZhenForest/xsbot-core/blob/fc26a7092968eff266d6e20e45df83ea940319c0/THIRD_PARTY_NOTICES.md)
