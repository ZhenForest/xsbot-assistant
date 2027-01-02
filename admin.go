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
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	c, err := p.managementConfig(ctx, "")
	if err != nil {
		return sdk.Configuration{}, err
	}
	val, err := p.configValues(c)
	if err != nil {
		return sdk.Configuration{}, err
	}
	models := modelFields()
	for _, m := range c.Models {
		if m.NeedsReview {
			models.Hint = "旧兼容配置已暂停。请确认中转站支持 Responses，并核对地址及凭据后再保存。" + models.Hint
			break
		}
	}
	interval := func(key, label, bound, value, hint string) sdk.ConfigurationField {
		f := field(key, label+bound+"（分钟）", "number", hint)
		f.Fields = []sdk.ConfigurationField{
			field("", value, "default", ""),
			field("", label, "number_group", "分钟"),
		}
		return f
	}
	profile := profileField()
	profile.Fields = append(profile.Fields, field("", "wide", "role", ""))
	groups := listField("groups", "群聊配置", "展开群聊，勾选允许使用的工具。新群默认不授权，定时任务沿用本群权限。最多 100 个群，移除群会停用该群的定时任务，保留群记忆。",
		field("id", "QQ群号", "text", "填写完整群号，每个群只需配置一次。"),
		field("note", "备注", "text", "仅供管理时识别，不发送给模型。"),
		profile,
		interval("quiet_min", "静默查看间隔", "下限", "15", "请填正整数。上下限相同则间隔固定，否则在范围内随机选取。"),
		interval("quiet_max", "静默查看间隔", "上限", "30", ""),
		interval("active_min", "活跃查看间隔", "下限", "2", ""),
		interval("active_max", "活跃查看间隔", "上限", "5", ""),
		interval("active_minutes", "发言后活跃时长", "", "10", "助手每次发言后重新计时，到期恢复静默间隔。"),
		field("persona", "群人格", "textarea", "指定助手的身份、称呼和回复风格。"),
		field("knowledge", "群背景", "textarea", "补充群内常用信息，聊天和定时任务共用。"),
		field(webSearchToolName, "网页搜索", "checkbox", "DeepSeek 使用独立 Search。GPT 此项同时授权搜索、打开页面和页内查找。"),
		field(webFetchToolName, "独立网页读取", "checkbox", "仅 DeepSeek 使用独立 Fetch。GPT 忽略此项。"),
		field(weatherToolName, "逐日天气", "checkbox", "查询中国大陆城市或区县未来七天内的天气。"),
		field(longTermMemoryToolName, "长期记忆", "checkbox", "允许助手在群聊和定时任务中查阅、更新本群共用的 Markdown 文档。每轮提供目录，正文按需读取。修改成功后立即保存。"),
		field(scheduleToolName, "定时任务管理", "checkbox", "允许全体群成员和定时任务通过 AI 查看、创建、编辑、启停和删除本群所有任务。"),
		field(imageGenerationToolName, "图片生成与编辑", "checkbox", "仅 GPT，默认关闭。开启后群聊和定时任务均可按需生图，可能额外计费。编辑原图需要开启图片理解。"),
		field(codeInterpreterToolName, "代码执行与文件生成", "checkbox", "仅 GPT，默认关闭。开启后群聊和定时任务均可按需调用服务商托管的 Python 容器执行代码和生成文件，可能额外计费。"),
		field("allow_attachments", "允许解析文件附件", "checkbox", "将 QQ 文件交给本群所选模型处理。GPT 可读多份文件，视频和较大音频需临时上传至模型服务。"),
		field("allow_render", "允许图片渲染", "checkbox", "由模型决定是否将整篇回答排成一张图片。支持 Markdown 和数学公式，定时消息沿用本群设置。"))
	schedules := scheduleFields()
	return sdk.Configuration{
		Revision: c.Revision, Values: string(val),
		Fields: []sdk.ConfigurationField{
			models,
			field("weather_sources", "群聊天气来源顺序", "text", "用逗号分隔，默认 uapi,open-meteo。填 uapi 可仅使用 UAPI。"),
			field("weather_uapi_key", "UAPI 凭据（可选）", "password", keyHint(c.WeatherKey)),
			field("clear_weather_uapi_key", "清除 UAPI 凭据", "checkbox", ""),
			field("max_tokens", "最大生成 Token", "number", "64—65536，每次模型请求的生成上限。"),
			field("input_budget", "聊天输入预算（估算）", "number", fmt.Sprintf("4096—%d；DeepSeek 每张原生图片计 4096 单位。GPT 媒体和文档由服务端展开并计量。", maxInputBudget)),
			field("max_rounds", "压缩前最多历史轮数", "number", fmt.Sprintf("2—%d；定时消息和普通群聊都按轮计数。", maxHistoryRounds)),
			field("keep_rounds", "压缩保留的近期轮数", "number", "至少 1，且小于最大历史轮数。"),
			field("summary_tokens", "摘要最大输出 Token", "number", fmt.Sprintf("64—%d；用于历史摘要，可以独立于聊天回复设置。", maxSummaryTokens)),
			field("min_schedule_minutes", "同一任务最短间隔（分钟）", "number", "0 或 1 表示每分钟可执行，最大 1440。更密集的触发点跳过且不扣次数。"),
			field("group_schedule_limit", "单群任务上限", "number", "0 表示只限制插件总数 32，停用任务也占用名额。"),
			field("chat_seconds", "聊天总期限（秒）", "number", "1—900 秒，包含获取附件、上传解析和聊天生成。"),
			{
				Key: "tool_memory", Label: "工具记忆", Kind: "panel",
				Hint: "勾选要限制跨轮保留的工具。所有群共用设置，每群单独计数。超过时间或轮数就清理所选工具的直接返回结果，保留问答和思考。全不勾选可关闭时间和轮数清理，不影响群工具授权。",
				Fields: []sdk.ConfigurationField{
					field(webSearchToolName, "独立网页搜索", "checkbox", "包括搜索候选和摘要。"),
					field(webFetchToolName, "独立网页读取", "checkbox", "包括网页正文。"),
					field(weatherToolName, "逐日天气", "checkbox", "包括预报和地点候选。"),
					field(longTermMemoryToolName, "长期记忆", "checkbox", "按时间和轮数清理长期记忆工具的返回结果。无论是否勾选，文档内容变化后，旧版读取结果都会失效。"),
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
		{ID: "test_connection", Label: "测试模型连接", Confirm: "使用已保存凭据调用模型，可能产生费用。", Fields: []sdk.ConfigurationField{profileField()}},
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
	case "preview_schedule":
		var row scheduleForm
		if err := decodeAction(input, &row, configLimit); err != nil {
			return "", err
		}
		p.stateMu.Lock()
		defer p.stateMu.Unlock()
		current, err := p.managementConfig(ctx, revision)
		if err != nil {
			return "", err
		}
		old, _ := current.schedule(row.ID)
		row.Enabled = true
		now := p.now().UTC()
		s, err := p.prepareSchedule(row, old, now)
		if err != nil {
			return "", err
		}
		return firstNonempty(p.scheduleView(s, now).Preview, "没有剩余执行时间"), nil
	case "test_connection":
		var a struct {
			Profile string `json:"profile"`
		}
		if err := decodeAction(input, &a, configLimit); err != nil {
			return "", err
		}
		return p.testConnection(ctx, c, a.Profile)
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

func (p *assistant) testConnection(ctx context.Context, c *config, name string) (string, error) {
	m, ok := c.profile(name)
	if !ok {
		return "", errors.New("模型配置不存在")
	}
	if m.NeedsReview {
		return "", errors.New("请先核对 Responses 基址并保存模型配置")
	}
	selected := *c
	selected.modelProfile = m
	p.mu.Lock()
	if !p.open || p.config != c || p.testingConnection {
		p.mu.Unlock()
		return "", errors.New("连接测试正在运行或配置已变化")
	}
	t := &task{config: &selected, run: runRecord{Origin: "connection"}}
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
	r, err := p.completeText(cancelCtx, t, conversation{current: []memoryPart{{Type: "text", Text: "Reply with OK."}}}, min(c.MaxTokens, 512), 1, 16<<10)
	if err != nil {
		return "", fmt.Errorf("模型连接测试失败（%v）", err)
	}
	if r == "" {
		return "", errors.New("模型连接已建立，测试回复格式无效")
	}
	return fmt.Sprintf("模型连接成功。输入 %d Token，输出 %d Token。", t.run.Usage.Input, t.run.Usage.Output), nil
}

// The ledger stores counts per attempt. Compute the whole run's rate only for display.
func (r runRecord) cacheHitRate() string {
	total := r.Usage.Cache
	for _, prev := range r.PreviousUsage {
		total.Input += prev.Cache.Input
		total.Cached += prev.Cache.Cached
	}
	if total.Input == 0 {
		return ""
	}
	return fmt.Sprintf("%.2f%%", 100*float64(total.Cached)/float64(total.Input))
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
					// Keep the prior answer preview without exposing private history or tool traces.
					if r.Pending != nil {
						r.LegacyAnswer, r.Pending = r.Pending.Entry.Assistant, nil
					}
					b, err := json.MarshalIndent(struct {
						runRecord
						CacheHitRate string `json:"prompt_cache_hit_rate,omitempty"`
					}{r, r.cacheHitRate()}, "", "  ")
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
				if len(r.Deliveries) > 0 {
					status += fmt.Sprintf(" (已确认 %d/%d)", r.confirmedCount(), len(r.Deliveries))
				}
				if r.ChatFailure != "" {
					status += " (chat failure)"
				}
				origin := r.Origin
				if r.Trigger != "" {
					origin += "/" + r.Trigger
				}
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
	}, {
		ID: longTermMemoryToolName, Label: "长期记忆", Format: "text", MaxBytes: longTermMemoryLimit,
		Fields: []sdk.ConfigurationField{field("group", "QQ群号", "text", "")},
		Hint:   "编辑本群共享的 Markdown 原文。群工具关闭时仍可维护。请勿存放凭据或敏感隐私。",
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
	if (editor != "group_memory" && editor != longTermMemoryToolName) || decodeAction(input, &selector, sdk.MaxDocumentSelectorBytes) != nil {
		return sdk.Document{}, errors.New("文档选择无效")
	}
	target, err := groupTarget(selector.Group)
	if err != nil {
		return sdk.Document{}, err
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if editor == longTermMemoryToolName {
		doc, _, err := p.readLongTerm(target)
		return doc, err
	}
	m, _, err := p.readMemory(target)
	if err != nil {
		return sdk.Document{}, err
	}
	return memoryDocument(target, m)
}

func (p *assistant) SaveDocument(ctx context.Context, editor, key, revision, content string) (sdk.Document, error) {
	group, ok := strings.CutPrefix(key, "group-")
	if !ok || editor != "group_memory" && editor != longTermMemoryToolName {
		return sdk.Document{}, errors.New("文档定位无效")
	}
	var incoming memoryFile
	if editor == "group_memory" && (decodeAction(content, &incoming, memoryLimit) != nil || !validMemory(incoming)) {
		return sdk.Document{}, errors.New("记忆 JSON 无效")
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
	if editor == longTermMemoryToolName {
		doc, _, err := p.updateLongTerm(target, revision, func(string) (string, error) { return content, nil })
		return doc, err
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

// Simple controls use Fields for declarative options. No SDK layout change.
func scheduleFields() sdk.ConfigurationField {
	meta := func(kind, key, value string) sdk.ConfigurationField { return field(key, value, kind, "") }
	option := func(key, label string) sdk.ConfigurationField { return meta("option", key, label) }
	def := func(value string) sdk.ConfigurationField { return meta("default", "", value) }
	when := func(types string) sdk.ConfigurationField { return meta("when", "type", types) }
	role := func(value string) sdk.ConfigurationField { return meta("role", "", value) }
	input := func(key, label, kind, hint string, attrs ...sdk.ConfigurationField) sdk.ConfigurationField {
		f := field(key, label, kind, hint)
		f.Fields = attrs
		return f
	}
	weekdays := []sdk.ConfigurationField{when("weekly")}
	for i, v := range []string{"一", "二", "三", "四", "五", "六", "日"} {
		weekdays = append(weekdays, option(fmt.Sprint(i+1), "周"+v))
	}
	weekdays = append(weekdays, meta("preset", "1,2,3,4,5", "周一至周五"), meta("preset", "6,7", "周末"))
	monthly := []sdk.ConfigurationField{when("monthly")}
	for i := 1; i <= 31; i++ {
		monthly = append(monthly, option(fmt.Sprint(i), fmt.Sprint(i)))
	}
	monthly = append(monthly, option("last", "月底"))
	return listField("schedules", "定时任务", "最多 32 项。每次触发都调用本群 AI，失败后每隔 30 秒重试，最多 3 次。修改后保存生效。",
		input("name", "任务名称", "text", "便于在聊天中指明任务，最多 64 字。", role("title")),
		input("group", "QQ群号", "text", "可选择已配置的群。", meta("source", "groups", "id,note"), role("title")),
		input("enabled", "启用", "switch", "新任务默认停用。"),
		input("type", "重复方式", "select", "", def("daily"), role("title"), option("once", "仅一次"), option("daily", "每天"), option("weekly", "每周"), option("monthly", "每月"), option("yearly", "每年"), option("dates", "指定日期"), option("interval", "固定间隔"), option("cron", "自定义 Cron")),
		input("local_time", "执行时间", "time_list", "单次任务只选一个时间。", when("once,daily,weekly,monthly,yearly,dates"), role("title")),
		input("every", "间隔", "number", "固定间隔按分钟计算，日、周、月按对应单位计算。", when("interval,daily,weekly,monthly"), def("1"), meta("range", "1", "10000")),
		input("weekdays", "选择星期", "multiselect", "", weekdays...),
		input("month_days", "每月日期", "multiselect", "不存在的日期自动跳过。", monthly...),
		input("annual", "每年日期", "text", "使用 MM-DD，例如 02-29 仅在闰年执行。", when("yearly")),
		input("dates", "指定日期", "date_list", "单次只选一个日期，最多 64 个。", when("once,dates")),
		input("expression", "Cron 表达式", "text", "分 时 日 月 周，周日为 0。例如 0 8 * * 1-5。", when("cron"), role("title")),
		input("start_date", "开始日期", "date", "含当天。固定间隔指定开始日期时从当天零点起算。"),
		input("end_date", "截止日期", "date", "可选，含当天。"),
		input("remaining_runs", "剩余次数", "number", "-1 为不限，0 为已用完。一次计划扣一次，重试不扣。", def("-1"), meta("range", "-1", "999999")),
		input("catch_up_minutes", "重启补发期限（分钟）", "number", "0 跳过。至多 7 天，仅补发最近一次。", meta("range", "0", "10080")),
		input("time_zone", "时区", "text", "IANA 时区，默认为北京时间。", def("Asia/Shanghai")),
		input("auto_delete", "到期自动删除", "switch", "取消勾选则到期停用并保留条目。"),
		input("prompt", "定时消息", "textarea", "填写完整指令，例如「查询广州今天的天气」。", role("wide")),
		input("summary", "执行状态", "readonly", "", role("subtitle")),
		input("id", "任务 ID", "readonly", "由插件自动生成。"),
		input("preview", "未来执行时间", "readonly", "按当前设置预览，最多 5 次。", role("subtitle"), meta("preview", "preview_schedule", "预览执行时间")))
}

func profileField() sdk.ConfigurationField {
	f := field("profile", "模型配置", "text", "选择配置名，留空使用 default。")
	f.Fields = []sdk.ConfigurationField{field("models", "name,model", "source", "")}
	return f
}

func modelFields() sdk.ConfigurationField {
	input := func(key, label, kind, hint string, meta ...sdk.ConfigurationField) sdk.ConfigurationField {
		f := field(key, label, kind, hint)
		f.Fields = meta
		return f
	}
	def := func(v string) sdk.ConfigurationField { return field("", v, "default", "") }
	ds := field("model_protocol", "deepseek", "when", "")
	return listField("models", "模型配置", "配置名用于群聊选择和保留凭据，改名请重新填写凭据。切换模型后，群历史也会发给新服务。",
		input("name", "配置名", "text", "例如 default 或 GPT 工作群。"),
		input("model", "模型 ID", "text", "填写服务商提供的模型名称。"),
		input("model_protocol", "模型协议", "select", "", def("responses"), field("responses", "OpenAI Responses", "option", ""), field("deepseek", "DeepSeek", "option", "")),
		input("model_url", "模型基址", "text", "包含 API 路径，例如 https://api.openai.com/v1 或 https://api.deepseek.com。"),
		input("model_key", "模型凭据", "password", ""),
		input("clear_model_key", "清除模型凭据", "checkbox", ""),
		input("vision", "图片理解", "checkbox", "文件附件另需群授权。", def("true")),
		input("thinking", "指定思考强度", "checkbox", "关闭时 GPT 沿用服务默认值，DeepSeek 关闭思考。", def("true")),
		input("reasoning_effort", "思考强度", "text", "GPT 可按模型支持填写 low、medium、high、xhigh、max。DeepSeek 可填 low、high、max。", def("low")),
		input("files_url", "Files 基址", "text", "留空沿用模型基址。", ds),
		input("files_key", "Files 凭据", "password", "基址与凭据均留空时沿用模型凭据。", ds),
		input("clear_files_key", "清除 Files 凭据", "checkbox", "", ds),
		input("search_url", "Search / Fetch 基址", "text", "留空使用 https://api.deepseek.com。", ds),
		input("search_key", "搜索与网页读取凭据", "password", "与模型基址相同时可沿用模型凭据。", ds),
		input("clear_search_key", "清除搜索凭据", "checkbox", "", ds))
}
