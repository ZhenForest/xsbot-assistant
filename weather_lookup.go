package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const weatherToolName = "get_weather"

type forecastQuery struct {
	Province string `json:"province"`
	City     string `json:"city"`
	District string `json:"district"`
	Date     string `json:"date"`
}

type forecastPlace struct {
	Province string `json:"province,omitempty"`
	City     string `json:"city,omitempty"`
	District string `json:"district,omitempty"`
	Adcode   string `json:"adcode,omitempty"`
}

func (p forecastPlace) label() string {
	if containsMunicipality(p.Province) && samePlace(p.Province, p.City) {
		return p.City + p.District
	}
	return p.Province + p.City + p.District
}

type forecastData struct {
	Place      forecastPlace `json:"place"`
	Date       string        `json:"date"`
	Day        string        `json:"day_weather"`
	Night      string        `json:"night_weather,omitempty"`
	Max        float64       `json:"max_c"`
	Min        float64       `json:"min_c"`
	Precip     *float64      `json:"daily_precipitation_mm,omitempty"`
	Source     string        `json:"source"`
	Link       string        `json:"source_url"`
	SourceTime time.Time     `json:"source_time"`
}

type forecastResult struct {
	Status  string        `json:"status"`
	Options []string      `json:"options,omitempty"`
	Data    *forecastData `json:"forecast,omitempty"`
}

type cachedForecast struct {
	data    forecastData
	expires time.Time
}

func (p *assistant) registerWeatherTool() {
	p.registerTool(registeredTool{
		readOnly: true, keepHistory: true, timeout: 2 * uapiRequestTimeout, resultLimit: 8 << 10,
		spec: toolFunction{
			Name: weatherToolName,
			Description: "Fetch a daily forecast from UAPI for one city or district in Mainland China, within the next seven days including today. " +
				"Use the current message and earlier conversation to resolve the intended place and date. Omit unknown place levels and call separately for each place and date. " +
				"Only status ok provides a verified UAPI forecast. Do not invent missing data. A status of ambiguous_location includes candidate place names in options.",
			Schema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"province": {"type": "string", "description": "Province-level region, if established. Omit when unknown."},
					"city": {"type": "string", "description": "City or prefecture-level parent of the requested district, if established. Supply this or district."},
					"district": {"type": "string", "description": "Requested district or county, including county-level cities. Supply this or city. Keep this field when the user asks about a district."},
					"date": {"type": "string", "description": "One date, from the current or prior context: today, tomorrow, day_after_tomorrow, or YYYY-MM-DD. Relative values refer to the current message time in Beijing time. For a date relative to an earlier message, supply the resolved YYYY-MM-DD. Use today when no other date is intended."}
				},
				"required": ["date"],
				"additionalProperties": false
			}`),
		},
		checkArguments: func(raw json.RawMessage) error {
			_, err := decodeForecastQuery(raw)
			return err
		},
		checkResult: func(raw json.RawMessage) error {
			var r forecastResult
			if sdk.DecodeConfiguration(raw, &r) != nil || (r.Status == "ok") != (r.Data != nil) ||
				r.Status == "ambiguous_location" && len(r.Options) < 2 ||
				!slices.Contains([]string{"ok", "location_required", "location_unconfirmed", "location_not_found",
					"ambiguous_location", "date_unsupported", "unavailable"}, r.Status) {
				return errors.New("invalid_forecast_result")
			}
			return nil
		},
		execute: p.getWeather,
	})
}

func decodeForecastQuery(raw json.RawMessage) (forecastQuery, error) {
	var arg forecastQuery
	var keys map[string]json.RawMessage
	if sdk.DecodeConfiguration(raw, &keys) != nil || keys["date"] == nil || sdk.DecodeConfiguration(raw, &arg) != nil {
		return arg, errors.New("invalid_forecast_arguments")
	}
	for key := range keys {
		if !slices.Contains([]string{"province", "city", "district", "date"}, key) {
			return arg, errors.New("invalid_forecast_arguments")
		}
	}
	for _, value := range []*string{&arg.Province, &arg.City, &arg.District} {
		*value = strings.TrimSpace(*value)
		if utf8.RuneCountInString(*value) > 24 || strings.IndexFunc(*value, func(r rune) bool {
			return !unicode.IsLetter(r) && r != '·' && !unicode.IsSpace(r)
		}) >= 0 || (*value != "" && placeName(*value) == "") {
			return arg, errors.New("invalid_forecast_arguments")
		}
	}
	arg.Date = strings.TrimSpace(arg.Date)
	if len(arg.Date) > 24 {
		return arg, errors.New("invalid_forecast_arguments")
	}
	return arg, nil
}

func placeName(value string) string {
	value = strings.ToLower(strings.Join(strings.Fields(value), ""))
	for _, suffix := range []string{"维吾尔自治区", "壮族自治区", "回族自治区", "特别行政区", "自治区", "自治州", "自治县", "地区", "省", "市", "县", "区", "盟"} {
		if strings.HasSuffix(value, suffix) {
			return strings.TrimSuffix(value, suffix)
		}
	}
	return value
}

func samePlace(a, b string) bool {
	return a != "" && b != "" && placeName(a) != "" && placeName(a) == placeName(b)
}

func matchesPlace(expected, returned string) bool {
	return expected == "" || samePlace(expected, returned)
}

func startOfDay(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
}

func normalizeForecastDate(request string, reference, now time.Time) (string, bool) {
	base := startOfDay(reference.In(messageZone))
	var date time.Time
	switch request {
	case "", "today", "今天":
		date = base
	case "tomorrow", "明天", "明早", "明晚":
		date = base.AddDate(0, 0, 1)
	case "day_after_tomorrow", "后天":
		date = base.AddDate(0, 0, 2)
	default:
		var err error
		date, err = time.ParseInLocation(time.DateOnly, request, messageZone)
		if err != nil || date.Format(time.DateOnly) != request {
			return "", false
		}
	}
	current := startOfDay(now.In(messageZone))
	return date.Format(time.DateOnly), !date.Before(current) && date.Before(current.AddDate(0, 0, 7))
}

func (p *assistant) getWeather(ctx context.Context, t *task, _ toolIdentity, raw json.RawMessage) (json.RawMessage, error) {
	arg, err := decodeForecastQuery(raw)
	if err != nil {
		return nil, err
	}
	if arg.City == "" && arg.District == "" {
		return json.Marshal(forecastResult{Status: "location_required"})
	}
	now := p.now()
	reference := t.messageAt
	if reference.IsZero() {
		reference = t.run.Created
	}
	var ok bool
	arg.Date, ok = normalizeForecastDate(arg.Date, reference, now)
	if !ok {
		return json.Marshal(forecastResult{Status: "date_unsupported"})
	}
	p.forecastsMu.Lock()
	cached, found := p.forecasts[arg]
	p.forecastsMu.Unlock()
	if found && now.Before(cached.expires) && freshForecast(cached.data.SourceTime, now) {
		return json.Marshal(forecastResult{Status: "ok", Data: &cached.data})
	}
	place := forecastPlace{Province: arg.Province, City: arg.City, District: arg.District}
	if place.City == "" && containsMunicipality(place.Province) {
		place.City = place.Province
	}
	// A district alone can silently select the first of several namesakes.
	var data forecastData
	if place.City != "" {
		data, err = p.forecastUAPI(ctx, t, place, arg.Date)
	}
	if place.City == "" || errors.Is(err, errForecastLocation) || errors.Is(err, httpStatus(404)) {
		resolved, status, options := p.resolveUAPI(ctx, t, arg)
		if status != "ok" {
			return json.Marshal(forecastResult{Status: status, Options: options})
		}
		data, err = p.forecastUAPI(ctx, t, resolved, arg.Date)
	}
	if err != nil {
		return json.Marshal(forecastResult{Status: "unavailable"})
	}
	p.forecastsMu.Lock()
	for k, v := range p.forecasts {
		if !now.Before(v.expires) {
			delete(p.forecasts, k)
		}
	}
	if len(p.forecasts) < 256 {
		p.forecasts[arg] = cachedForecast{data: data, expires: now.Add(10 * time.Minute)}
	}
	p.forecastsMu.Unlock()
	return json.Marshal(forecastResult{Status: "ok", Data: &data})
}

func freshForecast(issued, now time.Time) bool {
	return !issued.IsZero() && !issued.After(now) && now.Sub(issued) <= 24*time.Hour
}
