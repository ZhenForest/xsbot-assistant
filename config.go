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
	defaultMaxRounds     = 40
	defaultKeepRounds    = 4
	defaultSummaryTokens = 4096
)

type groupSettings struct {
	ID               string `json:"id"`
	Note             string `json:"note"`
	Persona          string `json:"persona"`
	Knowledge        string `json:"knowledge"`
	Tools            string `json:"tools"`
	AllowAttachments bool   `json:"allow_attachments"`
}

type scheduleForm struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Time    string `json:"local_time"`
	Zone    string `json:"time_zone"`
	Group   string `json:"group"`
	Prompt  string `json:"prompt"`
}

type schedule struct {
	scheduleForm
	Revision string    `json:"revision"`
	Since    time.Time `json:"active_since"`
}

type serviceSettings struct {
	ModelURL       string          `json:"model_url"`
	ModelKey       string          `json:"model_key"`
	Model          string          `json:"model"`
	Protocol       string          `json:"model_protocol"`
	Thinking       bool            `json:"thinking"`
	Effort         string          `json:"reasoning_effort"`
	FilesURL       string          `json:"files_url"`
	FilesKey       string          `json:"files_key"`
	Vision         bool            `json:"vision"`
	SearchURL      string          `json:"search_url"`
	SearchKey      string          `json:"search_key"`
	WeatherSources string          `json:"weather_sources,omitempty"`
	WeatherKey     string          `json:"weather_uapi_key,omitempty"`
	InputBudget    int             `json:"input_budget"`
	MaxTokens      int             `json:"max_tokens"`
	MaxRounds      int             `json:"max_rounds"`
	KeepRounds     int             `json:"keep_rounds"`
	SummaryTokens  int             `json:"summary_tokens"`
	ChatSeconds    int             `json:"chat_seconds"`
	Groups         []groupSettings `json:"groups"`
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

func defaultConfig() config {
	return config{
		Version: 1, Revision: newID(), Schedules: []schedule{},
		serviceSettings: serviceSettings{
			ModelURL: deepSeekURL, SearchURL: deepSeekURL, Model: "deepseek-flash", Protocol: "deepseek",
			WeatherSources: defaultWeatherSources,
			Thinking:       true, Effort: "low", Vision: true, InputBudget: 49152, MaxTokens: 8192,
			MaxRounds: defaultMaxRounds, KeepRounds: defaultKeepRounds, SummaryTokens: defaultSummaryTokens,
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
		serviceSettings: serviceSettings{MaxRounds: defaultMaxRounds, KeepRounds: defaultKeepRounds},
		Schedules:       []schedule{},
	}}
	if err := sdk.DecodeConfiguration(data, &stored); err != nil {
		return config{}, err
	}
	// Legacy weather plans require a new prompt and explicit authorization.
	c := stored.config
	if c.SummaryTokens == 0 {
		// Configurations written before this setting used the smaller reply budget.
		c.SummaryTokens = min(c.MaxTokens, defaultSummaryTokens)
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
		if _, ok := p.tools[name]; !ok {
			return false
		}
	}
	return true
}

func (p *assistant) validateConfig(c *config) error {
	if c.Version != 1 || !opaqueID(c.Revision) || c.Groups == nil || c.Schedules == nil ||
		len(c.Groups) > 100 || len(c.Schedules) > 32 {
		return errors.New("配置版本、修订或条目数量无效")
	}
	if !validateURL(c.ModelURL) || !validateURL(c.SearchURL) || c.FilesURL != "" && !validateURL(c.FilesURL) {
		return errors.New("服务地址须为不含凭据、查询和片段的 HTTPS 基址")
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
	if (c.Protocol != "deepseek" && c.Protocol != "compatible") || c.Model == "" || len(c.Model) > 128 ||
		strings.IndexFunc(c.Model, unicode.IsSpace) >= 0 || !slices.Contains([]string{"low", "high", "max"}, c.Effort) {
		return errors.New("模型、协议或思考强度无效")
	}
	if c.InputBudget < 4096 || c.InputBudget > maxInputBudget || c.MaxTokens < 64 || c.MaxTokens > 65536 ||
		c.ChatSeconds < 1 || c.ChatSeconds > 900 {
		return errors.New("预算超出支持范围")
	}
	if c.MaxRounds < 2 || c.MaxRounds > maxHistoryRounds || c.KeepRounds < 1 || c.KeepRounds >= c.MaxRounds {
		return fmt.Errorf("历史轮数上限须为 2—%d，保留轮数须至少为 1 且小于上限", maxHistoryRounds)
	}
	if c.SummaryTokens < 64 || c.SummaryTokens > maxSummaryTokens {
		return fmt.Errorf("摘要输出预算须为 64—%d Token", maxSummaryTokens)
	}
	groups, schedules := map[string]bool{}, map[string]bool{}
	for _, g := range c.Groups {
		if _, err := groupTarget(g.ID); err != nil || groups[g.ID] || len(g.Note) > 1024 ||
			len(g.Persona) > 16<<10 || len(g.Knowledge) > 32<<10 || !p.validateTools(g.Tools) {
			return errors.New("群配置重复、过长或含未知工具")
		}
		groups[g.ID] = true
	}
	for _, s := range c.Schedules {
		if _, err := groupTarget(s.Group); err != nil || s.Enabled && !groups[s.Group] || schedules[s.ID] ||
			!opaqueID(s.ID) || !opaqueID(s.Revision) || s.Since.IsZero() ||
			strings.TrimSpace(s.Prompt) == "" || !utf8.ValidString(s.Prompt) || len(s.Prompt) > 32<<10 {
			return errors.New("定时任务的群、消息或标识无效")
		}
		schedules[s.ID] = true
		if _, ok := clockTime(s.Time); !ok || s.Zone == "" || s.Zone == "Local" {
			return errors.New("定时任务须填写有效的时间和 IANA 时区")
		}
		if _, err := time.LoadLocation(s.Zone); err != nil {
			return errors.New("定时任务须使用有效的 IANA 时区")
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
		MaxRounds: old.MaxRounds, KeepRounds: old.KeepRounds, SummaryTokens: old.SummaryTokens,
	}}
	if sdk.DecodeConfiguration([]byte(values), &form) != nil {
		return errors.New("配置 JSON 无效")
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
	for _, row := range form.Schedules {
		row.Zone = firstNonempty(row.Zone, "Asia/Shanghai")
		row.Prompt = strings.TrimSpace(row.Prompt)
		previous, existed := old.schedule(row.ID)
		_, groupExists := c.group(row.Group)
		_, groupExisted := old.group(row.Group)
		if row.Enabled && !groupExists && existed && previous.Group == row.Group && groupExisted {
			row.Enabled = false
		}
		saved := schedule{scheduleForm: row, Revision: newID(), Since: now}
		if row.ID == "" {
			saved.ID = newID()
		} else if !existed {
			return errors.New("定时任务 ID 无效，新增时请留空")
		} else if previous.scheduleForm == row {
			saved = previous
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
		f.Schedules = append(f.Schedules, s.scheduleForm)
	}
	return json.Marshal(f)
}
