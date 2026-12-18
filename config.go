package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
	deepSeekURL          = "https://api.deepseek.com"
	maxInputBudget       = 524288
	maxHistoryRounds     = 1000
	maxSummaryTokens     = 32768
	maxToolMemoryMinutes = 1440
	maxToolMemoryRounds  = 100
)

type toolMemorySettings struct {
	Search  bool `json:"web_search"`
	Fetch   bool `json:"web_fetch"`
	Weather bool `json:"get_weather"`
	Minutes int  `json:"minutes"`
	Rounds  int  `json:"rounds"`
}

func defaultToolMemory() toolMemorySettings {
	return toolMemorySettings{Search: true, Fetch: true, Minutes: 60, Rounds: 10}
}

type groupSettings struct {
	ID               string `json:"id"`
	Note             string `json:"note"`
	Persona          string `json:"persona"`
	Knowledge        string `json:"knowledge"`
	Tools            string `json:"tools"`
	AllowAttachments bool   `json:"allow_attachments"`
	AllowRender      bool   `json:"allow_render"`
}

type scheduleForm struct {
	Name       string `json:"name,omitempty"`
	Kind       string `json:"type,omitempty"`
	Every      int    `json:"every,omitempty"`
	Weekdays   string `json:"weekdays,omitempty"`
	MonthDays  string `json:"month_days,omitempty"`
	Annual     string `json:"annual,omitempty"`
	Dates      string `json:"dates,omitempty"`
	Start      string `json:"start_date,omitempty"`
	End        string `json:"end_date,omitempty"`
	Expression string `json:"expression,omitempty"`
	Remaining  int    `json:"remaining_runs"`
	AutoDelete bool   `json:"auto_delete,omitempty"`
	CatchUp    int    `json:"catch_up_minutes,omitempty"`
	// Display fields are discarded on submission.
	Summary   string `json:"summary,omitempty"`
	Preview   string `json:"preview,omitempty"`
	Displayed string `json:"displayed,omitempty"`

	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Time    string `json:"local_time"`
	Zone    string `json:"time_zone"`
	Group   string `json:"group"`
	Prompt  string `json:"prompt"`
}

type schedule struct {
	Anchor time.Time `json:"anchor,omitzero"`
	Base   int       `json:"count_base,omitempty"`

	scheduleForm
	Revision string    `json:"revision"`
	Since    time.Time `json:"active_since"`
}

type serviceSettings struct {
	PlanMin        int                `json:"min_schedule_minutes,omitempty"`
	PlanLimit      int                `json:"group_schedule_limit,omitempty"`
	ModelURL       string             `json:"model_url"`
	ModelKey       string             `json:"model_key"`
	Model          string             `json:"model"`
	Protocol       string             `json:"model_protocol"`
	Thinking       bool               `json:"thinking"`
	Effort         string             `json:"reasoning_effort"`
	FilesURL       string             `json:"files_url"`
	FilesKey       string             `json:"files_key"`
	Vision         bool               `json:"vision"`
	SearchURL      string             `json:"search_url"`
	SearchKey      string             `json:"search_key"`
	WeatherSources string             `json:"weather_sources,omitempty"`
	WeatherKey     string             `json:"weather_uapi_key,omitempty"`
	InputBudget    int                `json:"input_budget"`
	MaxTokens      int                `json:"max_tokens"`
	MaxRounds      int                `json:"max_rounds"`
	KeepRounds     int                `json:"keep_rounds"`
	SummaryTokens  int                `json:"summary_tokens"`
	ChatSeconds    int                `json:"chat_seconds"`
	ToolMemory     toolMemorySettings `json:"tool_memory"`
	Groups         []groupSettings    `json:"groups"`
}

type config struct {
	serviceSettings
	Version   int        `json:"schema_version"`
	Revision  string     `json:"revision"`
	Schedules []schedule `json:"schedules"`
}

type configForm struct {
	serviceSettings
	Schedules       []scheduleForm `json:"schedules"`
	ClearModelKey   bool           `json:"clear_model_key"`
	ClearFilesKey   bool           `json:"clear_files_key"`
	ClearSearchKey  bool           `json:"clear_search_key"`
	ClearWeatherKey bool           `json:"clear_weather_uapi_key"`
}

// Only the management form expands tools into checkboxes. Stored groupSettings
// and the running permission checks keep the same normalized tool names.
type groupForm struct {
	groupSettings
	Schedule     *bool   `json:"manage_schedule,omitempty"`
	LegacyTools  *string `json:"tools,omitempty"`
	NativeSearch *bool   `json:"deepseek_web_search,omitempty"`
	NativeRead   *bool   `json:"deepseek_read_url,omitempty"`
	Search       *bool   `json:"web_search,omitempty"`
	Fetch        *bool   `json:"web_fetch,omitempty"`
	Weather      *bool   `json:"get_weather,omitempty"`
}

// These fields shadow the embedded groups and tools fields at the JSON boundary.
type formFields configForm
type managementForm struct {
	formFields
	Groups []groupForm `json:"groups"`
}

func (g groupForm) toolFields() map[string]*bool {
	return map[string]*bool{
		scheduleToolName: g.Schedule, nativeSearch: g.NativeSearch, nativeRead: g.NativeRead,
		webSearchToolName: g.Search, webFetchToolName: g.Fetch, weatherToolName: g.Weather,
	}
}

func (f configForm) MarshalJSON() ([]byte, error) {
	form := managementForm{formFields: formFields(f), Groups: make([]groupForm, len(f.Groups))}
	for i, group := range f.Groups {
		row := groupForm{
			groupSettings: group, Schedule: new(bool),
			NativeSearch: new(bool), NativeRead: new(bool),
			Search: new(bool), Fetch: new(bool), Weather: new(bool),
		}
		fields := row.toolFields()
		for _, name := range tokens(group.Tools) {
			flag, ok := fields[name]
			if !ok {
				return nil, fmt.Errorf("群聊配置第 %d 项，工具 %s 缺少表单选项", i+1, name)
			}
			*flag = true
		}
		form.Groups[i] = row
	}
	return json.Marshal(form)
}

func (f *configForm) UnmarshalJSON(data []byte) error {
	form := managementForm{formFields: formFields(*f)}
	if err := sdk.DecodeConfiguration(data, &form); err != nil {
		return errors.New("配置 JSON 无效")
	}
	if form.Groups == nil {
		return errors.New("缺少群聊配置列表")
	}
	form.formFields.Groups = make([]groupSettings, len(form.Groups))
	for i, row := range form.Groups {
		group := row.groupSettings
		fields := row.toolFields()
		var enabled []string
		for name, flag := range fields {
			// Accept the old text field or a complete set of checkboxes, never a mix.
			if (flag == nil) != (row.LegacyTools != nil) {
				return fmt.Errorf("群聊配置第 %d 项，工具选项不完整或格式冲突，请重新读取配置", i+1)
			}
			if flag != nil && *flag {
				enabled = append(enabled, name)
			}
		}
		if row.LegacyTools != nil {
			group.Tools = *row.LegacyTools
		} else {
			slices.Sort(enabled)
			group.Tools = strings.Join(enabled, ",")
		}
		form.formFields.Groups[i] = group
	}
	*f = configForm(form.formFields)
	return nil
}

func defaultConfig() config {
	return config{
		Version: 1, Revision: newID(), Schedules: []schedule{},
		serviceSettings: serviceSettings{
			ModelURL: deepSeekURL, SearchURL: deepSeekURL, Model: "deepseek-flash", Protocol: "deepseek",
			WeatherSources: defaultWeatherSources,
			Thinking:       true, Effort: "low", Vision: true, InputBudget: 393216, MaxTokens: 8192,
			MaxRounds: 1000, KeepRounds: 100, SummaryTokens: 32768, ToolMemory: defaultToolMemory(),
			ChatSeconds: 180, Groups: []groupSettings{},
		},
	}
}

func decodeStoredConfig(data []byte) (config, error) {
	stored := struct {
		config
		LegacyPlans   json.RawMessage `json:"plans"`
		LegacyTargets json.RawMessage `json:"targets"`
		LegacyTimeout json.RawMessage `json:"plan_seconds"`
	}{config: config{
		// Preserve the historical compression thresholds for pre-budget files.
		serviceSettings: serviceSettings{MaxRounds: 40, KeepRounds: 4, ToolMemory: defaultToolMemory()},
		Schedules:       []schedule{},
	}}
	if err := sdk.DecodeConfiguration(data, &stored); err != nil {
		return config{}, err
	}
	// Legacy weather plans require a new prompt and explicit authorization.
	c := stored.config
	for i := range c.Schedules {
		s := &c.Schedules[i]
		if s.Kind == "" {
			s.Kind = "daily"
			s.Every = 1
			s.Remaining = -1
			s.Anchor = s.Since
		}
	}
	if c.SummaryTokens == 0 {
		// Configurations written before this setting used the smaller reply budget.
		c.SummaryTokens = min(c.MaxTokens, 4096)
	}
	return c, nil
}

func (c *config) group(id string) (groupSettings, bool) {
	i := slices.IndexFunc(c.Groups, func(g groupSettings) bool { return g.ID == id })
	if i < 0 {
		return groupSettings{}, false
	}
	return c.Groups[i], true
}

func (c *config) schedule(id string) (schedule, bool) {
	i := slices.IndexFunc(c.Schedules, func(s schedule) bool { return s.ID == id })
	if i < 0 {
		return schedule{}, false
	}
	return c.Schedules[i], true
}

func (c *config) scheduleActive(id, revision string) bool {
	s, ok := c.schedule(id)
	return ok && s.Enabled && s.Revision == revision
}

func (c serviceSettings) files() (string, string) {
	if c.FilesURL == "" {
		return c.ModelURL, firstNonempty(c.FilesKey, c.ModelKey)
	}
	return c.FilesURL, c.FilesKey
}

func (c serviceSettings) searchKey() string {
	if c.SearchKey == "" && c.SearchURL == c.ModelURL {
		return c.ModelKey
	}
	return c.SearchKey
}

func firstNonempty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func tokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == '，' })
}

func normalizeTokens(s string) string {
	items := tokens(s)
	slices.Sort(items)
	return strings.Join(slices.Compact(items), ",")
}

func validateURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == "" &&
		!strings.ContainsAny(raw, "\r\n\t ")
}

func clockTime(s string) (time.Time, bool) {
	t, err := time.Parse("15:04", s)
	return t, err == nil && t.Format("15:04") == s
}

func asciiToken(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (p *assistant) validateTools(s string) bool {
	for _, name := range tokens(s) {
		if _, ok := p.tools[name]; !ok && !nativeWebTool(name) {
			return false
		}
	}
	return true
}

func (p *assistant) validateConfig(c *config) error {
	if c.Version != 1 || !opaqueID(c.Revision) || c.Groups == nil || c.Schedules == nil {
		return errors.New("配置版本、修订或列表无效")
	}
	if len(c.Groups) > 100 || len(c.Schedules) > 32 {
		return errors.New("群聊配置最多 100 个群，定时任务最多 32 项")
	}
	for _, endpoint := range []struct {
		label, url string
		optional   bool
	}{
		{"模型", c.ModelURL, false}, {"Search / Fetch", c.SearchURL, false}, {"Files", c.FilesURL, true},
	} {
		if !(endpoint.optional && endpoint.url == "") && !validateURL(endpoint.url) {
			return fmt.Errorf("%s 基址须使用 HTTPS，不能包含账号、查询参数或片段", endpoint.label)
		}
	}
	for _, key := range []string{c.ModelKey, c.SearchKey, c.FilesKey, c.WeatherKey} {
		if len(key) > 4096 || strings.IndexFunc(key, func(r rune) bool { return r <= 32 || r > 126 }) >= 0 {
			return errors.New("凭据格式无效")
		}
	}
	if c.WeatherSources != "" {
		sources := tokens(c.WeatherSources)
		seen := map[string]bool{}
		for _, name := range sources {
			if (name != "uapi" && name != "open-meteo") || seen[name] {
				return errors.New("天气来源只能填写 uapi、open-meteo，并按查询顺序排列")
			}
			seen[name] = true
		}
		if len(sources) == 0 {
			return errors.New("请填写至少一个天气来源")
		}
	}
	if c.Protocol != "deepseek" && c.Protocol != "compatible" {
		return errors.New("模型协议须为 deepseek 或 compatible")
	}
	if c.Model == "" || len(c.Model) > 128 || strings.IndexFunc(c.Model, unicode.IsSpace) >= 0 {
		return errors.New("模型名称须为 1—128 字节，不能包含空白字符")
	}
	if !slices.Contains([]string{"low", "high", "max"}, c.Effort) {
		return errors.New("思考强度须为 low、high 或 max")
	}
	if c.InputBudget < 4096 || c.InputBudget > maxInputBudget {
		return fmt.Errorf("聊天输入预算须为 4096—%d", maxInputBudget)
	}
	if c.MaxTokens < 64 || c.MaxTokens > 65536 {
		return errors.New("最大生成 Token 须为 64—65536")
	}
	if c.ChatSeconds < 1 || c.ChatSeconds > 900 {
		return errors.New("聊天总期限须为 1—900 秒")
	}
	if c.ToolMemory.Minutes < 0 || c.ToolMemory.Minutes > maxToolMemoryMinutes {
		return fmt.Errorf("工具结果保留时间须为 0—%d 分钟", maxToolMemoryMinutes)
	}
	if c.ToolMemory.Rounds < 0 || c.ToolMemory.Rounds > maxToolMemoryRounds {
		return fmt.Errorf("工具结果保留轮数须为 0—%d", maxToolMemoryRounds)
	}
	if c.MaxRounds < 2 || c.MaxRounds > maxHistoryRounds || c.KeepRounds < 1 || c.KeepRounds >= c.MaxRounds {
		return fmt.Errorf("历史轮数上限须为 2—%d，保留轮数须至少为 1 且小于上限", maxHistoryRounds)
	}
	if c.SummaryTokens < 64 || c.SummaryTokens > maxSummaryTokens {
		return fmt.Errorf("摘要输出预算须为 64—%d Token", maxSummaryTokens)
	}
	groups, schedules := map[string]bool{}, map[string]bool{}
	for i, g := range c.Groups {
		if _, err := groupTarget(g.ID); err != nil {
			return fmt.Errorf("群聊配置第 %d 项，%w", i+1, err)
		}
		if groups[g.ID] {
			return fmt.Errorf("群聊配置第 %d 项，群号与前面的配置重复", i+1)
		}
		if len(g.Note) > 1024 || len(g.Persona) > 16<<10 || len(g.Knowledge) > 32<<10 {
			return fmt.Errorf("群聊配置第 %d 项，备注、群人格和群背景分别限 1、16 和 32 KiB", i+1)
		}
		if !p.validateTools(g.Tools) {
			return fmt.Errorf("群聊配置第 %d 项，允许的工具含未知名称", i+1)
		}
		if slices.ContainsFunc(tokens(g.Tools), nativeWebTool) && (c.Protocol != "deepseek" || c.Model != "deepseek-flash") {
			return fmt.Errorf("群聊配置第 %d 项，请在基本配置中选择 deepseek 协议和 deepseek-flash 模型，或取消勾选 DeepSeek 原生搜索、DeepSeek 阅读链接", i+1)
		}
		groups[g.ID] = true
	}
	if c.PlanMin < 0 || c.PlanMin > 1440 || c.PlanLimit < 0 || c.PlanLimit > 32 {
		return errors.New("最短间隔须为 0–1440 分钟，单群任务上限须为 0–32")
	}
	counts := map[string]int{}
	for i, s := range c.Schedules {
		counts[s.Group]++
		if c.PlanLimit > 0 && counts[s.Group] > c.PlanLimit {
			return fmt.Errorf("群 %s 超出单群定时任务上限", s.Group)
		}
		if _, err := groupTarget(s.Group); err != nil {
			return fmt.Errorf("定时任务第 %d 项，%w", i+1, err)
		}
		if s.Enabled && !groups[s.Group] {
			return fmt.Errorf("定时任务第 %d 项，启用前请先在群聊配置中添加目标群", i+1)
		}
		if schedules[s.ID] || !opaqueID(s.ID) || !opaqueID(s.Revision) || s.Since.IsZero() || s.Anchor.IsZero() {
			return fmt.Errorf("定时任务第 %d 项，任务标识重复或无效", i+1)
		}
		if strings.TrimSpace(s.Prompt) == "" || !utf8.ValidString(s.Prompt) || len(s.Prompt) > 32<<10 {
			return fmt.Errorf("定时任务第 %d 项，请填写不超过 32 KiB 的定时消息", i+1)
		}
		schedules[s.ID] = true
		if _, err := s.calendar(); err != nil {
			return fmt.Errorf("定时任务第 %d 项，%w", i+1, err)
		}
	}
	return nil
}

func applyKey(input, old string, clear bool) (string, error) {
	if clear {
		if input != "" {
			return "", errors.New("更新与清除同一凭据不能同时提交")
		}
		return "", nil
	}
	return firstNonempty(input, old), nil
}

func (p *assistant) SaveConfiguration(ctx context.Context, revision, values string) error {
	if !opaqueID(revision) || len(values) > configLimit {
		return errors.New("配置 JSON 无效")
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	old, err := p.managementConfig(ctx, revision)
	if err != nil {
		return err
	}
	form := configForm{serviceSettings: serviceSettings{
		PlanMin: old.PlanMin, PlanLimit: old.PlanLimit, MaxRounds: old.MaxRounds, KeepRounds: old.KeepRounds, SummaryTokens: old.SummaryTokens, ToolMemory: old.ToolMemory,
	}}
	if err := form.UnmarshalJSON([]byte(values)); err != nil {
		return err
	}
	if form.Schedules == nil && len(old.Schedules) != 0 {
		return errors.New("缺少定时任务列表，请重新读取配置。如需删除全部任务，请提交空列表")
	}
	c := config{serviceSettings: form.serviceSettings, Version: 1, Revision: newID(), Schedules: []schedule{}}
	c.ModelKey, err = applyKey(c.ModelKey, old.ModelKey, form.ClearModelKey)
	if err == nil {
		c.FilesKey, err = applyKey(c.FilesKey, old.FilesKey, form.ClearFilesKey)
	}
	if err == nil {
		c.SearchKey, err = applyKey(c.SearchKey, old.SearchKey, form.ClearSearchKey)
	}
	if err == nil {
		c.WeatherKey, err = applyKey(c.WeatherKey, old.WeatherKey, form.ClearWeatherKey)
	}
	if err != nil {
		return err
	}
	c.ModelURL = normalizeEndpoint(c.ModelURL, "/chat/completions")
	c.SearchURL = normalizeEndpoint(c.SearchURL, "/v1/tools/search")
	c.SearchURL = strings.TrimSuffix(c.SearchURL, "/v1/tools/fetch")
	c.FilesURL = normalizeEndpoint(c.FilesURL, "/files")
	c.WeatherSources = firstNonempty(normalizeWeatherSources(c.WeatherSources), defaultWeatherSources)
	for i := range c.Groups {
		c.Groups[i].Tools = normalizeTokens(c.Groups[i].Tools)
	}
	now := p.now().UTC()
	for i, row := range form.Schedules {
		previous, existed := old.schedule(row.ID)
		_, groupExists := c.group(row.Group)
		_, groupExisted := old.group(row.Group)
		if row.Enabled && !groupExists && existed && previous.Group == row.Group && groupExisted {
			row.Enabled = false
		}
		saved, err := p.prepareSchedule(row, previous, now)
		if err != nil {
			return fmt.Errorf("定时任务第 %d 项，%w", i+1, err)
		}
		c.Schedules = append(c.Schedules, saved)
	}
	if err := p.validateConfig(&c); err != nil {
		return err
	}
	return p.commitConfig(ctx, &c)
}

func normalizeEndpoint(raw, suffix string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err == nil && strings.HasSuffix(u.Path, suffix) && strings.HasSuffix(raw, suffix) {
		return strings.TrimSuffix(raw, suffix)
	}
	return raw
}

func (p *assistant) configValues(c *config) ([]byte, error) {
	f := configForm{serviceSettings: c.serviceSettings, Schedules: make([]scheduleForm, 0, len(c.Schedules))}
	f.ModelKey, f.FilesKey, f.SearchKey, f.WeatherKey = "", "", "", ""
	f.WeatherSources = firstNonempty(f.WeatherSources, defaultWeatherSources)
	for _, s := range c.Schedules {
		f.Schedules = append(f.Schedules, p.scheduleView(s, p.now()))
	}
	return json.Marshal(f)
}
