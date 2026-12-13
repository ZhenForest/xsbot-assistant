package main

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type calendar struct {
	s                  schedule
	loc                *time.Location
	clocks             []time.Time
	days               []string
	spec               cron.Schedule
	start, end, anchor time.Time
}

func civilDate(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (s schedule) calendar() (*calendar, error) {
	loc, err := time.LoadLocation(s.Zone)
	if err != nil || s.Zone == "" || s.Zone == "Local" {
		return nil, errors.New("请填写有效的 IANA 时区")
	}
	if len([]rune(s.Name)) > 64 || s.Remaining < -1 || s.Remaining > 999999 || s.CatchUp < 0 || s.CatchUp > 10080 || s.Base < 0 {
		return nil, errors.New("名称限 64 字，剩余次数 -1 到 999999，补发期限 0 到 10080 分钟")
	}
	c := &calendar{s: s, loc: loc, anchor: civilDate(s.Anchor, loc)}
	if s.Start != "" {
		c.start, err = time.Parse(time.DateOnly, s.Start)
		if err != nil || c.start.Year() < 1 {
			return nil, errors.New("开始日期无效")
		}
		c.anchor = c.start
	}
	if s.End != "" {
		c.end, err = time.Parse(time.DateOnly, s.End)
		if err != nil || c.end.Year() < 1 || c.end.Before(c.start) {
			return nil, errors.New("结束日期无效或早于开始日期")
		}
	}
	if s.Every < 1 || s.Every > 10000 {
		return nil, errors.New("间隔须为 1 到 10000")
	}
	if s.Kind == "cron" {
		if len(s.Expression) > 256 || len(strings.Fields(s.Expression)) != 5 || strings.ContainsAny(s.Expression, "@=?\r\n") {
			return nil, errors.New("请填写五段 Cron（分 时 日 月 周）")
		}
		c.spec, err = cron.ParseStandard(s.Expression)
		if err != nil {
			return nil, errors.New("Cron 表达式无效，请检查分、时、日、月、周（周日为 0）")
		}
		return c, nil
	}
	if s.Kind == "interval" {
		return c, nil
	}
	for _, v := range tokens(s.Time) {
		clock, ok := clockTime(v)
		if !ok {
			return nil, errors.New("执行时间请用 24 小时制，例如 07:00")
		}
		c.clocks = append(c.clocks, clock)
	}
	if len(c.clocks) == 0 || len(c.clocks) > 48 {
		return nil, errors.New("请设置 1 至 48 个时间点")
	}
	switch s.Kind {
	case "daily":
	case "weekly", "monthly":
		raw, limit := s.Weekdays, 7
		if s.Kind == "monthly" {
			raw, limit = s.MonthDays, 31
		}
		c.days = tokens(raw)
		if len(c.days) == 0 || len(c.days) > limit+1 {
			return nil, errors.New("请选择重复日")
		}
		for _, day := range c.days {
			if day == "last" && limit == 31 {
				continue
			}
			n, e := strconv.Atoi(day)
			if e != nil || n < 1 || n > limit || strconv.Itoa(n) != day {
				return nil, errors.New("星期或月份日期无效")
			}
		}
	case "yearly":
		if _, err := time.Parse(time.DateOnly, "2000-"+s.Annual); err != nil {
			return nil, errors.New("周年日期请用 MM-DD 格式")
		}
	case "once", "dates":
		c.days = tokens(s.Dates)
		if len(c.days) == 0 || len(c.days) > 64 || s.Kind == "once" && (len(c.days) != 1 || len(c.clocks) != 1) {
			return nil, errors.New("单次任务需一个日期和时间，指定日期最多 64 个")
		}
		for _, day := range c.days {
			d, e := time.Parse(time.DateOnly, day)
			if e != nil || d.Year() < 1 || d.Before(c.start) || !c.end.IsZero() && d.After(c.end) {
				return nil, errors.New("指定日期无效或超出起止范围")
			}
		}
	default:
		return nil, errors.New("重复方式无效")
	}
	return c, nil
}

func (c *calendar) matches(d time.Time) bool {
	s := c.s
	n := int64(s.Every)
	switch s.Kind {
	case "daily":
		return ((d.Unix()-c.anchor.Unix())/86400)%n == 0
	case "weekly":
		monday := func(t time.Time) int64 { return (t.Unix()/86400 - int64((int(t.Weekday())+6)%7)) }
		return (monday(d)-monday(c.anchor))/7%n == 0 && slices.Contains(c.days, strconv.Itoa((int(d.Weekday())+6)%7+1))
	case "monthly":
		months := 12*(d.Year()-c.anchor.Year()) + int(d.Month()-c.anchor.Month())
		return months%s.Every == 0 && (slices.Contains(c.days, strconv.Itoa(d.Day())) || d.AddDate(0, 0, 1).Day() == 1 && slices.Contains(c.days, "last"))
	case "yearly":
		return d.Format("01-02") == s.Annual
	}
	return false
}

// Next returns a strictly later instant. Calendar rules use civil dates, while
// intervals advance from a persisted absolute anchor, including across restarts.
func (c *calendar) Next(after time.Time) time.Time {
	date := later(civilDate(after, c.loc), c.start)
	if !c.end.IsZero() && date.After(c.end) {
		return time.Time{}
	}
	if c.s.Kind == "interval" {
		step := int64(c.s.Every) * 60
		start := c.s.Anchor.Unix()
		floor := after.Unix()
		if !c.start.IsZero() {
			y, m, d := c.start.Date()
			floor = max(floor, time.Date(y, m, d, 0, 0, 0, 0, c.loc).Unix()-1)
		}
		slot := time.Unix(start+max(int64(1), (floor-start)/step+1)*step, 0).UTC()
		if slot.Year() > 9999 || !c.end.IsZero() && civilDate(slot, c.loc).After(c.end) {
			return time.Time{}
		}
		return slot
	}
	if c.spec != nil {
		// Resolve cron's civil candidates with the same DST policy as the form.
		local := after.In(c.loc)
		wall := later(date.Add(-time.Minute), time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, time.UTC))
		for {
			wall = c.spec.Next(wall)
			if wall.IsZero() || wall.Year() > 9999 || !c.end.IsZero() && wall.Format(time.DateOnly) > c.s.End {
				return time.Time{}
			}
			if slot := sessionSlot(wall, wall, c.loc); slot.After(after) {
				return slot
			}
		}
	}
	onDate := func(d time.Time) time.Time {
		var next time.Time
		for _, clock := range c.clocks {
			slot := sessionSlot(d, clock, c.loc)
			if slot.After(after) && (next.IsZero() || slot.Before(next)) {
				next = slot
			}
		}
		return next
	}
	if c.s.Kind == "once" || c.s.Kind == "dates" {
		for _, v := range c.days {
			d, _ := time.Parse(time.DateOnly, v)
			if !d.Before(date) {
				if slot := onDate(d); !slot.IsZero() {
					return slot
				}
			}
		}
		return time.Time{}
	}
	// Jump over unused periods. A 400-year cycle covers all Gregorian dates.
	for i := 0; i < 4801 && date.Year() <= 9999; i++ {
		if !c.end.IsZero() && date.After(c.end) {
			break
		}
		if c.matches(date) {
			if slot := onDate(date); !slot.IsZero() {
				return slot
			}
		}
		switch c.s.Kind {
		case "daily":
			days := (date.Unix() - c.anchor.Unix()) / 86400
			date = date.AddDate(0, 0, c.s.Every-int(days%int64(c.s.Every)))
		case "weekly":
			date = date.AddDate(0, 0, 1)
			if date.Weekday() == time.Monday {
				weeks := (date.Unix() - c.anchor.Unix() + int64((int(c.anchor.Weekday())+6)%7)*86400) / (86400 * 7)
				date = date.AddDate(0, 0, 7*((c.s.Every-int(weeks%int64(c.s.Every)))%c.s.Every))
			}
		case "monthly":
			months := 12*(date.Year()-c.anchor.Year()) + int(date.Month()-c.anchor.Month())
			if months%c.s.Every != 0 || date.AddDate(0, 0, 1).Day() == 1 {
				date = time.Date(date.Year(), date.Month()+time.Month(c.s.Every-months%c.s.Every), 1, 0, 0, 0, 0, time.UTC)
			} else {
				date = date.AddDate(0, 0, 1)
			}
		case "yearly":
			d, err := time.Parse(time.DateOnly, fmt.Sprintf("%04d-%s", date.Year(), c.s.Annual))
			if err == nil && d.After(date) {
				date = d
			} else {
				date = time.Date(date.Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
			}
		}
	}
	return time.Time{}
}

func (p *assistant) prepareSchedule(row scheduleForm, old schedule, now time.Time) (schedule, error) {
	if row.ID != "" && row.ID != old.ID {
		return schedule{}, errors.New("任务 ID 无效，新增时请留空")
	}
	if old.ID != "" && old.Group != row.Group {
		// Changing destinations starts a fresh identity in the new ledger.
		old = schedule{}
		row.ID = ""
	}
	if row.ID == "" {
		row.ID = newID()
	}
	row.Zone = firstNonempty(strings.TrimSpace(row.Zone), "Asia/Shanghai")
	row.Name = strings.TrimSpace(row.Name)
	row.Prompt = strings.TrimSpace(row.Prompt)
	if row.Kind == "" {
		row.Kind = "daily"
		row.Remaining = -1
	}
	if row.Kind == "once" && row.Remaining < -1 {
		return schedule{}, errors.New("剩余次数不能小于 -1")
	}
	if row.Kind == "once" && row.Remaining != 0 {
		row.Remaining = 1
	}
	if row.Every == 0 {
		row.Every = 1
	}
	if row.Kind != "daily" && row.Kind != "weekly" && row.Kind != "monthly" && row.Kind != "interval" {
		row.Every = 1
	}
	if row.Kind != "weekly" {
		row.Weekdays = ""
	}
	if row.Kind != "monthly" {
		row.MonthDays = ""
	}
	if row.Kind != "yearly" {
		row.Annual = ""
	}
	if row.Kind != "dates" && row.Kind != "once" {
		row.Dates = ""
	}
	if row.Kind != "cron" {
		row.Expression = ""
	}
	if row.Kind == "interval" || row.Kind == "cron" {
		row.Time = ""
	}
	row.Time, row.Dates = normalizeTokens(row.Time), normalizeTokens(row.Dates)
	row.Weekdays, row.MonthDays = normalizeTokens(row.Weekdays), normalizeTokens(row.MonthDays)
	prior := p.progress[old.ID]
	base := prior.Count
	if old.Group != row.Group {
		base = 0
	}
	if old.ID != "" && row.Group == old.Group && row.Displayed == strconv.Itoa(row.Remaining) {
		row.Remaining = old.Remaining
		base = old.Base
	}
	row.Displayed, row.Summary, row.Preview = "", "", ""
	if old.scheduleForm == row && base == old.Base {
		return old, nil
	}
	s := schedule{scheduleForm: row, Base: base, Since: now.UTC(), Revision: newID(), Anchor: old.Anchor}
	if s.Anchor.IsZero() || s.Kind != old.Kind || s.Every != old.Every || s.Start != old.Start || s.Zone != old.Zone {
		s.Anchor = now.UTC().Truncate(time.Minute)
		if s.Kind == "interval" && s.Start != "" {
			loc, e := time.LoadLocation(s.Zone)
			if e != nil {
				return schedule{}, e
			}
			d, e := time.ParseInLocation(time.DateOnly, s.Start, loc)
			if e != nil {
				return schedule{}, e
			}
			s.Anchor = d.UTC().Add(-time.Duration(s.Every) * time.Minute)
		}
	}
	cal, err := s.calendar()
	if err != nil {
		return schedule{}, err
	}
	if s.Enabled && (s.remaining(prior.Count) == 0 || cal.Next(now).IsZero()) {
		return schedule{}, errors.New("没有剩余次数或未来执行时间，请检查次数、日期和时间")
	}
	return s, nil
}

func (s schedule) remaining(count int) int {
	if s.Remaining < 0 {
		return -1
	}
	return max(0, s.Remaining-max(0, count-s.Base))
}
