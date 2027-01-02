package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	uapiRequestTimeout = 10 * time.Second
	uapiDistrictURL    = "https://uapis.cn/api/v1/misc/district"
	uapiForecastURL    = "https://uapis.cn/api/v1/misc/weather"
)

var weatherURL = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://|www\.|\[[^\]\n]*\]\([^\)\n]+\)|(?:[[:alnum:]-]+\.)+(?:com|cn|net|org|gov|edu|io|hk)(?:\b|/))`)

func hasVisibleText(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }) >= 0 &&
		strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) < 0
}

func forecastURL(endpoint string, args url.Values) string {
	return endpoint + "?" + args.Encode()
}

func (p *assistant) weatherGET(ctx context.Context, t *task, endpoint string, out any) error {
	delay, err := p.weatherAttempt(ctx, t, endpoint, out)
	if delay <= 0 || delay > 3*time.Second {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		return err
	}
	if err := waitContext(ctx, delay); err != nil {
		return err
	}
	_, err = p.weatherAttempt(ctx, t, endpoint, out)
	return err
}

func (p *assistant) weatherAttempt(ctx context.Context, t *task, endpoint string, out any) (time.Duration, error) {
	if err := p.checkTask(ctx, t); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, uapiRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if key := t.config.WeatherKey; key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	t.run.Usage.Weather++
	res, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		return retryAfter(res.Header.Get("Retry-After")), httpStatus(res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return 0, httpStatus(res.StatusCode)
	}
	const maxBody = 256 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(body) > maxBody || !utf8.Valid(body) || json.Unmarshal(body, out) != nil {
		return 0, errors.New("weather_response_invalid")
	}
	return 0, ctx.Err()
}

func validAdcode(s string) bool {
	return len(s) == 6 && s[0] != '0' && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func validAreaLabel(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 24 && strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '·'
	}) < 0
}

// UAPI groups municipal districts under names such as 北京城区 and 重庆郊县.
func (p *forecastPlace) normalizeMunicipality() {
	if containsMunicipality(p.Province) {
		name := placeName(p.Province)
		if p.City == name+"城区" || p.City == name+"郊县" || samePlace(p.City, p.Province) {
			p.City = p.Province
		}
	}
}

func (p forecastPlace) matchesName(province, city, district string) bool {
	return validAreaLabel(p.Province) && matchesPlace(province, p.Province) &&
		validAreaLabel(p.City) && matchesPlace(city, p.City) &&
		(district == "" && p.District == "" || validAreaLabel(p.District) && samePlace(district, p.District))
}

func (p *assistant) resolveUAPI(ctx context.Context, t *task, arg forecastQuery) (forecastPlace, string, []string) {
	args := url.Values{"keywords": {firstNonempty(arg.District, arg.City)}, "country": {"CN"}, "limit": {"100"}}
	if arg.District != "" {
		args.Set("level", "district")
	}
	var response struct {
		Total   int `json:"total"`
		Results []struct {
			forecastPlace
			Name    string `json:"name"`
			Level   string `json:"level"`
			Country string `json:"country_code"`
		} `json:"results"`
	}
	if err := p.weatherGET(ctx, t, forecastURL(uapiDistrictURL, args), &response); err != nil ||
		response.Results == nil || len(response.Results) > 100 || response.Total != len(response.Results) {
		return forecastPlace{}, "unavailable", nil
	}
	var found forecastPlace
	var names []string
	seen := map[string]bool{}
	for _, item := range response.Results {
		place := item.forecastPlace
		if item.Country != "CN" || !validAdcode(place.Adcode) {
			continue
		}
		if arg.District != "" {
			if item.Level != "district" {
				continue
			}
			place.District = firstNonempty(place.District, item.Name)
		} else {
			switch item.Level {
			case "city":
				place.City = firstNonempty(place.City, item.Name)
				place.District = ""
			case "province":
				if !containsMunicipality(item.Name) {
					continue
				}
				place.City, place.District = item.Name, ""
			default:
				continue
			}
		}
		place.normalizeMunicipality()
		if seen[place.Adcode] || !place.matchesName(arg.Province, arg.City, arg.District) {
			continue
		}
		seen[place.Adcode] = true
		found = place
		if label := place.label(); len(names) < 6 && !slices.Contains(names, label) {
			names = append(names, label)
		}
	}
	switch len(seen) {
	case 0:
		return forecastPlace{}, "location_not_found", nil
	case 1:
		return found, "ok", nil
	default:
		if len(names) == 1 {
			return forecastPlace{}, "location_unconfirmed", names
		}
		return forecastPlace{}, "ambiguous_location", names
	}
}

func containsMunicipality(s string) bool {
	switch placeName(s) {
	case "北京", "上海", "天津", "重庆":
		return true
	default:
		return false
	}
}

func parseForecastTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700", time.DateTime, "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, messageZone); err == nil && len(s) >= 16 {
			return t
		}
	}
	return time.Time{}
}

func validTemps(low, high *float64) bool {
	return low != nil && high != nil && *low >= -100 && *high <= 70 && *low <= *high
}

func validDailyPrecip(precip *float64) bool {
	return precip == nil || *precip >= 0 && *precip <= 2500
}

func validWeatherLabel(s string) bool {
	return utf8.RuneCountInString(s) <= 32 && hasVisibleText(s) && !weatherURL.MatchString(s) && !strings.ContainsAny(s, "\r\n\t")
}

var errForecastLocation = errors.New("weather_location_unconfirmed")

func (p *assistant) forecastUAPI(ctx context.Context, t *task, place forecastPlace, date string) (forecastData, error) {
	args := url.Values{"forecast": {"true"}, "lang": {"zh"}}
	if place.Adcode == "" {
		args.Set("city", place.label())
	} else {
		args.Set("adcode", place.Adcode)
	}
	u := forecastURL(uapiForecastURL, args)
	var response struct {
		forecastPlace
		ReportTime string `json:"report_time"`
		Forecast   []struct {
			Date   string   `json:"date"`
			Day    string   `json:"weather_day"`
			Night  string   `json:"weather_night"`
			Max    *float64 `json:"temp_max"`
			Min    *float64 `json:"temp_min"`
			Precip *float64 `json:"precip"`
		} `json:"forecast"`
	}
	if err := p.weatherGET(ctx, t, u, &response); err != nil {
		return forecastData{}, err
	}
	response.normalizeMunicipality()
	if place.Adcode == "" {
		if !response.matchesName(place.Province, place.City, place.District) ||
			response.Adcode != "" && !validAdcode(response.Adcode) {
			return forecastData{}, errForecastLocation
		}
		place = response.forecastPlace
	} else if !uapiMatches(place, response.forecastPlace) {
		return forecastData{}, errForecastLocation
	}
	stamp := parseForecastTime(response.ReportTime)
	if !freshForecast(stamp, p.now()) || len(response.Forecast) > 7 {
		return forecastData{}, errors.New("weather_freshness_unverified")
	}
	var result forecastData
	for _, day := range response.Forecast {
		if day.Date != date {
			continue
		}
		if result.Date != "" || !validTemps(day.Min, day.Max) || !validDailyPrecip(day.Precip) ||
			!validWeatherLabel(day.Day) || !validWeatherLabel(day.Night) {
			return forecastData{}, errors.New("weather_daily_invalid")
		}
		result = forecastData{Place: place, Date: date, Day: day.Day, Night: day.Night, Max: *day.Max,
			Min: *day.Min, Precip: day.Precip, Source: "uapi", Link: u, SourceTime: stamp}
	}
	if result.Date == "" {
		return forecastData{}, errors.New("weather_date_missing")
	}
	return result, nil
}

func uapiMatches(want, got forecastPlace) bool {
	for _, pair := range [][2]string{{want.Province, got.Province}, {want.City, got.City}, {want.District, got.District}} {
		if pair[1] != "" && !samePlace(pair[0], pair[1]) {
			return false
		}
	}
	if got.Adcode != "" {
		return want.Adcode == got.Adcode
	}
	return samePlace(want.Province, got.Province) && samePlace(want.City, got.City) &&
		matchesPlace(want.District, got.District)
}
