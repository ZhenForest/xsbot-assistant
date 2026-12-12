package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func field(key, label, kind, hint string) sdk.ConfigurationField {
	return sdk.ConfigurationField{Key: key, Label: label, Kind: kind, Hint: hint}
}

func listField(key, label, hint string, fields ...sdk.ConfigurationField) sdk.ConfigurationField {
	f := field(key, label, "list", hint)
	f.Fields = fields
	return f
}

func keyHint(key string) string {
	if key != "" {
		return "已设置，留空保留。"
	}
	return "尚未设置。"
}

func (p *assistant) Configuration(ctx context.Context) (sdk.Configuration, error) {
	c, err := p.managementConfig(ctx, "")
	if err != nil {
		return sdk.Configuration{}, err
	}
	val, err := p.configValues(c)
	if err != nil {
		return sdk.Configuration{}, err
	}
	groups := listField("groups", "群聊配置", "展开群聊，勾选允许使用的工具。新群默认不授权，定时任务沿用本群权限。最多 100 个群，移除群会停用该群的定时任务，保留群记忆。",
		field("id", "QQ群号", "text", "填写完整群号，每个群只需配置一次。"),
		field("note", "备注", "text", "仅供管理时识别，不发送给模型。"),
		field("persona", "群人格", "textarea", "指定助手的身份、称呼和回复风格。"),
		field("knowledge", "群背景", "textarea", "补充群内常用信息，聊天和定时任务共用。"),
		field(nativeSearch, "DeepSeek 原生搜索", "checkbox", "支持以图搜图，开启思考后可多步搜索。两项原生工具都需要 deepseek-flash。"),
		field(nativeRead, "DeepSeek 阅读链接", "checkbox", "读取消息里的链接。开启思考且勾选原生搜索时，不单独读链接。"),
		field(webSearchToolName, "独立网页搜索", "checkbox", "通过 Search 接口查找网页，支持限定网站和日期。"),
		field(webFetchToolName, "独立网页读取", "checkbox", "通过 Fetch 接口读取指定链接或独立搜索结果的正文。"),
		field(weatherToolName, "逐日天气", "checkbox", "查询中国大陆城市或区县未来七天内的天气。"),
		field("allow_attachments", "允许解析文件附件", "checkbox", "将明确交给机器人的 QQ 文件上传至 Files 服务，部分格式按页计费。"))
	schedules := listField("schedules", "每日定时任务", "最多 32 项。新任务默认停用，启用后每天按指定时区执行，沿用目标群的人格与工具权限。",
		field("group", "QQ群号", "text", "启用前需在群聊配置中添加此群。"),
		field("local_time", "执行时间", "text", "24 小时制，例如 07:00。"),
		field("enabled", "启用", "checkbox", ""),
		field("time_zone", "时区", "text", "留空使用 Asia/Shanghai。"),
		field("prompt", "定时消息", "textarea", "填写助手要执行的指令，例如「查询广州今天的天气」。"),
		field("id", "任务 ID", "text", "新建时留空，保存后自动分配。已有任务请保留原值。"))
	return sdk.Configuration{
		Revision: c.Revision, Values: string(val),
		Fields: []sdk.ConfigurationField{
			field("model_url", "模型基址", "text", "使用 HTTPS，例如 https://api.deepseek.com。"),
			field("model_key", "模型凭据", "password", keyHint(c.ModelKey)),
			field("clear_model_key", "清除模型凭据", "checkbox", ""),
			field("model", "模型", "text", "填写模型 ID，例如 deepseek-flash。"),
			field("model_protocol", "模型协议", "text", "deepseek 或 compatible。"),
			field("reasoning_effort", "思考强度", "text", "low、high 或 max。"),
			field("thinking", "聊天开启思考", "checkbox", "仅 DeepSeek 协议生效，包含工具调用。"),
			field("files_url", "Files 基址", "text", "图片与附件共用。基址和凭据都留空时沿用模型服务，另填基址需提供独立凭据。"),
			field("files_key", "Files 凭据", "password", keyHint(c.FilesKey)),
			field("clear_files_key", "清除独立 Files 凭据", "checkbox", ""),
			field("search_url", "Search / Fetch 基址", "text", "仅供 web_search、web_fetch 使用。与模型基址相同时，独立凭据留空可沿用模型凭据。"),
			field("search_key", "搜索与网页读取凭据", "password", keyHint(c.SearchKey)),
			field("clear_search_key", "清除独立搜索与网页读取凭据", "checkbox", ""),
			field("weather_sources", "群聊天气来源顺序", "text", "用逗号分隔，默认 uapi,open-meteo。填 uapi 可仅使用 UAPI。"),
			field("weather_uapi_key", "UAPI 凭据（可选）", "password", keyHint(c.WeatherKey)),
			field("clear_weather_uapi_key", "清除 UAPI 凭据", "checkbox", ""),
			field("vision", "按 Files 协议理解图片", "checkbox", "DeepSeek 使用 deepseek-flash。文件附件解析另按群开启。"),
			field("max_tokens", "最大生成 Token", "number", "64—65536。使用原生联网工具时适用于每一步推理，整轮累计用量可能更高。"),
			field("input_budget", "聊天输入预算（估算）", "number", fmt.Sprintf("4096—%d；每张原生图片计 4096 单位。文档正文和插图由服务端展开并计量。", maxInputBudget)),
			field("max_rounds", "压缩前最多历史轮数", "number", fmt.Sprintf("2—%d；定时消息和普通群聊都按轮计数。", maxHistoryRounds)),
			field("keep_rounds", "压缩保留的近期轮数", "number", "至少 1，且小于最大历史轮数。"),
			field("summary_tokens", "摘要最大输出 Token", "number", fmt.Sprintf("64—%d；用于历史摘要，可以独立于聊天回复设置。", maxSummaryTokens)),
			field("chat_seconds", "聊天总期限（秒）", "number", "1—900 秒，包含获取附件、上传解析和聊天生成。"),
			{
				Key: "tool_memory", Label: "工具记忆", Kind: "panel",
				Hint: "勾选要限制跨轮保留的工具。所有群共用设置，每群单独计数。超过时间或轮数就清理所选工具的直接返回结果，保留问答和思考。全不勾选可关闭清理，不影响群工具授权。",
				Fields: []sdk.ConfigurationField{
					field(webSearchToolName, "独立网页搜索", "checkbox", "包括搜索候选和摘要。"),
					field(webFetchToolName, "独立网页读取", "checkbox", "包括网页正文。"),
					field(weatherToolName, "逐日天气", "checkbox", "包括预报和地点候选。"),
					field("minutes", "保留时间（分钟）", "number", fmt.Sprintf("0—%d，从该轮发送确认时起算。任一数值为 0 时，结果仅供当轮使用。", maxToolMemoryMinutes)),
					field("rounds", "保留工具问答轮数", "number", fmt.Sprintf("0—%d，所选工具共享轮数。同一轮多次调用只算一轮，普通聊天不计。", maxToolMemoryRounds)),
				},
			},
			groups, schedules,
		},
		Actions: actions(),
	}, nil
}

func actions() []sdk.ConfigurationAction {
	group := field("group", "QQ群号", "text", "")
	history := []sdk.ConfigurationField{
		group, field("memory_json", "旧记忆 JSON", "textarea", "粘贴 LLM-Chat 的群记忆快照。群设定请在群聊配置表单填写。"),
	}
	return []sdk.ConfigurationAction{
		{ID: "test_connection", Label: "测试模型连接", Confirm: "使用已保存凭据调用模型，可能产生费用。"},
		{ID: "list_runs", Label: "查询最近运行", Fields: []sdk.ConfigurationField{group}},
		{ID: "get_run", Label: "查询运行详情", Fields: []sdk.ConfigurationField{field("id", "运行 ID", "text", "从最近运行中复制。"), field("group", "QQ群号", "text", "留空时查询全部已配置群。")}},
		{ID: "preview_import", Label: "预览旧记忆导入", Fields: history},
		{ID: "commit_import", Label: "提交旧记忆导入", Confirm: "确认将旧记忆导入所选群的空记忆？",
			Fields: append(slices.Clone(history), field("preview_token", "预览确认码", "text", ""))},
		{ID: "clear_memory", Label: "清空群记忆", Confirm: "清空群记忆并取消使用旧记忆的任务？", Fields: []sdk.ConfigurationField{group}},
	}
}

type runSelector struct {
	ID    string `json:"id"`
	Group string `json:"group"`
}

func decodeAction(input string, out any, limit int) error {
	if len(input) > limit || sdk.DecodeConfiguration([]byte(input), out) != nil {
		return errors.New("管理操作参数无效或过大")
	}
	return nil
}

func (p *assistant) RunConfigurationAction(ctx context.Context, revision, action, input string) (string, error) {
	if !opaqueID(revision) {
		return "", errors.New("缺少配置修订，请刷新后操作")
	}
	c, err := p.managementConfig(ctx, revision)
	if err != nil {
		return "", err
	}
	switch action {
	case "test_connection":
		if err := decodeAction(input, &struct{}{}, configLimit); err != nil {
			return "", err
		}
		return p.testConnection(ctx, c)
	case "get_run", "list_runs":
		var arg runSelector
		if err := decodeAction(input, &arg, configLimit); err != nil {
			return "", err
		}
		return p.queryRuns(ctx, c, arg, action == "get_run")
	case "clear_memory":
		var arg struct {
			Group string `json:"group"`
		}
		if err := decodeAction(input, &arg, configLimit); err != nil {
			return "", err
		}
		return p.clearMemory(ctx, revision, arg.Group)
	case "preview_import", "commit_import":
		var arg importRequest
		if err := decodeAction(input, &arg, 4<<20); err != nil {
			return "", err
		}
		return p.importSnapshot(ctx, revision, arg, action == "commit_import")
	default:
		return "", errors.New("未知管理操作")
	}
}

func (p *assistant) testConnection(ctx context.Context, c *config) (string, error) {
	p.mu.Lock()
	if !p.open || p.config != c || p.testingConnection {
		p.mu.Unlock()
		return "", errors.New("连接测试正在运行或配置已变化")
	}
	t := &task{config: c, run: runRecord{Origin: "connection"}}
	p.testingConnection = true
	p.wait.Add(1)
	cancelCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	stop := context.AfterFunc(p.ctx, cancel)
	p.mu.Unlock()
	defer func() {
		stop()
		cancel()
		p.mu.Lock()
		p.testingConnection = false
		p.mu.Unlock()
		p.wait.Done()
	}()
	r, err := p.complete(cancelCtx, t, []modelMessage{{Role: "user", Content: "Reply with OK."}}, nil, min(c.MaxTokens, 512))
	if err != nil {
		return "", fmt.Errorf("模型连接测试失败（%v）", err)
	}
	if _, ok := finalText(r, 16<<10); !ok {
		return "", errors.New("模型连接已建立，测试回复格式无效")
	}
	return fmt.Sprintf("模型连接成功。输入 %d Token，输出 %d Token。", t.run.Usage.Input, t.run.Usage.Output), nil
}

func (p *assistant) queryRuns(ctx context.Context, c *config, arg runSelector, detail bool) (string, error) {
	if detail && !opaqueID(arg.ID) {
		return "", errors.New("运行 ID 无效")
	}
	var groups []string
	if arg.Group != "" {
		if _, err := groupTarget(arg.Group); err != nil {
			return "", errors.New("QQ群号无效")
		}
		groups = append(groups, arg.Group)
	} else if detail {
		for _, g := range c.Groups {
			groups = append(groups, g.ID)
		}
	} else {
		return "", errors.New("请填写 QQ 群号")
	}
	cutoff := p.now().Add(-30 * 24 * time.Hour)
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		p.stateMu.Lock()
		l, err := p.readLedger(group)
		p.stateMu.Unlock()
		if err != nil {
			if arg.Group != "" {
				return "", errors.New("运行台账不可读或损坏")
			}
			continue
		}
		if detail {
			for _, r := range l.Runs {
				if r.ID == arg.ID && (r.inFlight() || !r.Created.Before(cutoff)) {
					b, err := json.MarshalIndent(r, "", "  ")
					return string(b), err
				}
			}
			continue
		}
		var lines []string
		for i := len(l.Runs) - 1; i >= 0 && len(lines) < 20; i-- {
			r := l.Runs[i]
			if r.inFlight() || !r.Created.Before(cutoff) {
				status := r.Status
				if r.ChatFailure != "" {
					status += " (chat failure)"
				}
				origin := r.Origin
				if r.ScheduleID != "" {
					origin += "/" + r.ScheduleID
				}
				lines = append(lines, fmt.Sprintf("%s  %s  %s  %s", r.Created.Format(time.RFC3339), r.ID, origin, status))
			}
		}
		if len(lines) == 0 {
			return "暂无运行记录。", nil
		}
		return strings.Join(lines, "\n"), nil
	}
	return "", errors.New("运行记录不存在")
}

func (p *assistant) DocumentEditors(ctx context.Context) ([]sdk.DocumentEditor, error) {
	if _, err := p.managementConfig(ctx, ""); err != nil {
		return nil, err
	}
	return []sdk.DocumentEditor{{
		ID: "group_memory", Label: "群聊记忆", Format: "json", MaxBytes: memoryLimit,
		Fields: []sdk.ConfigurationField{field("group", "QQ群号", "text", "")},
		Hint:   "可编辑摘要及保留的问答。保存时会更换记忆代次。",
	}}, nil
}

func memoryDocument(target sdk.Target, m memoryFile) (sdk.Document, error) {
	b, err := encode(m, memoryLimit)
	if err != nil {
		return sdk.Document{}, err
	}
	if formatted, err := json.MarshalIndent(m, "", "  "); err == nil && len(formatted) <= memoryLimit {
		b = formatted
	}
	return sdk.Document{Key: conversationKey(target), Revision: m.Revision, Content: string(b)}, nil
}

func (p *assistant) ReadDocument(ctx context.Context, editor, input string) (sdk.Document, error) {
	if _, err := p.managementConfig(ctx, ""); err != nil {
		return sdk.Document{}, err
	}
	var selector struct {
		Group string `json:"group"`
	}
	if editor != "group_memory" || decodeAction(input, &selector, sdk.MaxDocumentSelectorBytes) != nil {
		return sdk.Document{}, errors.New("文档选择无效")
	}
	target, err := groupTarget(selector.Group)
	if err != nil {
		return sdk.Document{}, err
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	m, _, err := p.readMemory(target)
	if err != nil {
		return sdk.Document{}, err
	}
	return memoryDocument(target, m)
}

func (p *assistant) SaveDocument(ctx context.Context, editor, key, revision, content string) (sdk.Document, error) {
	var incoming memoryFile
	group, ok := strings.CutPrefix(key, "group-")
	if editor != "group_memory" || !ok || decodeAction(content, &incoming, memoryLimit) != nil || !validMemory(incoming) {
		return sdk.Document{}, errors.New("记忆 JSON 或文档定位无效")
	}
	target, err := groupTarget(group)
	if err != nil {
		return sdk.Document{}, err
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if _, err := p.managementConfig(ctx, ""); err != nil {
		return sdk.Document{}, err
	}
	m, old, err := p.readMemory(target)
	if err != nil {
		return sdk.Document{}, err
	}
	if m.Revision != revision || incoming.Revision != revision || incoming.Generation != m.Generation || incoming.Imported != m.Imported {
		return sdk.Document{}, sdk.ErrDocumentConflict
	}
	if err := p.replaceMemory(target, group, m.Generation, incoming, old); err != nil {
		return sdk.Document{}, err
	}
	saved, _, err := p.readMemory(target)
	if err != nil {
		return sdk.Document{}, err
	}
	return memoryDocument(target, saved)
}

func (p *assistant) replaceMemory(target sdk.Target, group string, generation uint64, incoming memoryFile, old []byte) error {
	if generation == ^uint64(0) {
		return errors.New("记忆代次已达上限")
	}
	incoming.Generation, incoming.Revision = generation+1, newID()
	err := p.writeMemory(target, incoming, old)
	if err == nil || errors.Is(err, errUncertainWrite) {
		p.invalidateGroup(group)
	}
	return err
}

func (p *assistant) clearMemory(ctx context.Context, revision, group string) (string, error) {
	target, err := groupTarget(group)
	if err != nil {
		return "", err
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if _, err := p.managementConfig(ctx, revision); err != nil {
		return "", err
	}
	m, old, err := p.readMemory(target)
	if err != nil {
		return "", err
	}
	if err := p.replaceMemory(target, group, m.Generation, emptyMemory(), old); err != nil {
		return "", err
	}
	return "已清空群记忆。", nil
}
