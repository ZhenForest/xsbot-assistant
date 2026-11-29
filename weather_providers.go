package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	uapiDistrictURL  = "https://uapis.cn/api/v1/misc/district"
	uapiForecastURL  = "https://uapis.cn/api/v1/misc/weather"
	meteoGeoURL      = "https://geocoding-api.open-meteo.com/v1/search"
	meteoForecastURL = "https://api.open-meteo.com/v1/forecast"
	meteoMetadataURL = "https://api.open-meteo.com/data/ecmwf_ifs/static/meta.json"
)

var weatherURL = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://|www\.|\[[^\]\n]*\]\([^\)\n]+\)|(?:[[:alnum:]-]+\.)+(?:com|cn|net|org|gov|edu|io|hk)(?:\b|/))`)

func hasVisibleText(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }) >= 0 &&
		strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) < 0
}

type forecastPoint struct{ lat, lon float64 }

// Pair the municipal Adcode with a verified GeoNames district point. This
// lookup applies only to an explicitly named Nanjing Gulou, never to "Gulou".
func pinnedForecastPlace(arg forecastQuery) forecastPlace {
	if samePlace(arg.City, "南京") && samePlace(arg.District, "鼓楼") && matchesPlace(arg.Province, "江苏") {
		return forecastPlace{
			Province: "江苏省", City: "南京市", District: "鼓楼区", Adcode: "320106",
			point: &forecastPoint{lat: 32.05018, lon: 118.7244},
		}
	}
	return forecastPlace{}
}

func forecastURL(endpoint string, args url.Values) string {
	return endpoint + "?" + args.Encode()
}

func (p *assistant) weatherGET(ctx context.Context, t *task, endpoint, key string, out any) error {
	if err := p.checkTask(ctx, t); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	t.run.Usage.Weather++
	res, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return httpStatus(res.StatusCode)
	}
	const maxBody = 256 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(body) > maxBody || !utf8.Valid(body) || json.Unmarshal(body, out) != nil {
		return errors.New("weather_response_invalid")
	}
	return ctx.Err()
}

func validAdcode(s string) bool {
	return len(s) == 6 && s[0] != '0' && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func validAreaLabel(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 24 && strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '·'
	}) < 0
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
	if err := p.weatherGET(ctx, t, forecastURL(uapiDistrictURL, args), t.config.WeatherKey, &response); err != nil ||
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
		if !matchesPlace(arg.Province, place.Province) || !matchesPlace(arg.City, place.City) ||
			!matchesPlace(arg.District, place.District) || !validAreaLabel(place.Province) ||
			!validAreaLabel(place.City) || place.District != "" && !validAreaLabel(place.District) || seen[place.Adcode] {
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
		return found, "", nil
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

func (p *assistant) resolveMeteo(ctx context.Context, t *task, arg forecastQuery, resolved forecastPlace) (forecastPlace, string, []string) {
	var response struct {
		Results []struct {
			Name    string  `json:"name"`
			Country string  `json:"country_code"`
			Level   string  `json:"feature_code"`
			Admin1  string  `json:"admin1"`
			Admin2  string  `json:"admin2"`
			Admin3  string  `json:"admin3"`
			Lat     float64 `json:"latitude"`
			Lon     float64 `json:"longitude"`
			ID      int     `json:"id"`
		} `json:"results"`
	}
	province, city := firstNonempty(resolved.Province, arg.Province), firstNonempty(resolved.City, arg.City)
	district := firstNonempty(resolved.District, arg.District)
	name := placeName(firstNonempty(district, city))
	args := url.Values{"name": {name}, "countryCode": {"CN"}, "count": {"50"}, "language": {"zh"}}
	if err := p.weatherGET(ctx, t, forecastURL(meteoGeoURL, args), "", &response); err != nil || len(response.Results) >= 50 {
		return forecastPlace{}, "unavailable", nil
	}
	var found forecastPlace
	verified := 0
	seen := make(map[int]bool, len(response.Results))
	var names []string
	for _, item := range response.Results {
		if item.Country != "CN" || !matchesPlace(province, item.Admin1) || !samePlace(name, item.Name) ||
			!validAreaLabel(item.Name) || !validAreaLabel(item.Admin1) || item.ID <= 0 || seen[item.ID] ||
			item.Lat < 18 || item.Lat > 54 || item.Lon < 73 || item.Lon > 135 {
			continue
		}
		place := resolved
		place.Province = firstNonempty(place.Province, item.Admin1)
		verifiedPoint := true
		if district != "" {
			if (item.Level != "ADM3" && item.Level != "PPLA3") ||
				!matchesPlace(city, item.Admin2) || !validAreaLabel(item.Admin2) || !matchesPlace(item.Admin3, district) {
				continue
			}
			// An administrative seat is only a forecast point once the district itself is verified.
			verifiedPoint = item.Level == "ADM3" || resolved.Adcode != "" || samePlace(district, item.Admin3)
			place.City, place.District = firstNonempty(place.City, item.Admin2), firstNonempty(place.District, item.Name)
		} else {
			cityPoint := strings.HasPrefix(item.Level, "PPL") &&
				(samePlace(item.Name, item.Admin2) || containsMunicipality(item.Name) && samePlace(item.Name, item.Admin1))
			if item.Level != "ADM2" && !cityPoint && !(item.Level == "ADM1" && containsMunicipality(item.Name)) {
				continue
			}
			place.City = firstNonempty(place.City, item.Name)
		}
		seen[item.ID] = true
		if label := place.label(); len(names) < 6 && !slices.Contains(names, label) {
			names = append(names, label)
		}
		if verifiedPoint {
			verified++
			place.point = &forecastPoint{lat: item.Lat, lon: item.Lon}
			found = place
		}
	}
	if len(seen) == 0 {
		return forecastPlace{}, "location_not_found", nil
	}
	if len(names) > 1 {
		return forecastPlace{}, "ambiguous_location", names
	}
	// The search index cannot establish uniqueness for a district without a city.
	if verified != 1 || district != "" && city == "" {
		return forecastPlace{}, "location_unconfirmed", names
	}
	return found, "", nil
}

func (p *assistant) lookupWeather(ctx context.Context, t *task, arg forecastQuery, order []string) (forecastData, string, []string) {
	place := pinnedForecastPlace(arg)
	resolveStatus := ""
	if place.Adcode == "" && slices.Contains(order, "uapi") {
		var options []string
		place, resolveStatus, options = p.resolveUAPI(ctx, t, arg)
		if resolveStatus == "ambiguous_location" || resolveStatus == "location_unconfirmed" {
			return forecastData{}, resolveStatus, options
		}
	}
	for i, provider := range order {
		if ctx.Err() != nil {
			break
		}
		var data forecastData
		var err error
		switch provider {
		case "uapi":
			if place.Adcode == "" {
				continue
			}
			data, err = p.forecastUAPI(ctx, t, place, arg.Date)
		case "open-meteo":
			candidate := place
			if candidate.point == nil {
				var status string
				var options []string
				candidate, status, options = p.resolveMeteo(ctx, t, arg, place)
				if status != "" {
					if place.Adcode == "" && (status == "ambiguous_location" || status == "location_unconfirmed") {
						return forecastData{}, status, options
					}
					if status == "unavailable" || resolveStatus == "" && place.Adcode == "" {
						resolveStatus = status
					}
					continue
				}
			}
			data, err = p.forecastMeteo(ctx, t, candidate, arg.Date)
			if err != nil {
				resolveStatus = "unavailable"
			}
		default:
			continue
		}
		if err == nil {
			data.Backup = i != 0
			return data, "ok", nil
		}
	}
	if resolveStatus == "location_not_found" {
		return forecastData{}, resolveStatus, nil
	}
	return forecastData{}, "unavailable", nil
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

func (p *assistant) forecastUAPI(ctx context.Context, t *task, place forecastPlace, date string) (forecastData, error) {
	u := forecastURL(uapiForecastURL, url.Values{"adcode": {place.Adcode}, "forecast": {"true"}, "lang": {"zh"}})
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
	if err := p.weatherGET(ctx, t, u, t.config.WeatherKey, &response); err != nil {
		return forecastData{}, err
	}
	stamp := parseForecastTime(response.ReportTime)
	if !freshForecast(stamp, p.now()) || len(response.Forecast) > 7 || !uapiMatches(place, response.forecastPlace) {
		return forecastData{}, errors.New("weather_identity_or_freshness_unverified")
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

func (p *assistant) forecastMeteo(ctx context.Context, t *task, place forecastPlace, date string) (forecastData, error) {
	// Rolling daily forecasts are available in Beijing time. The fixed
	// model's metadata gives a freshness check, not a per-response run ID.
	var meta struct {
		Initial   int64 `json:"last_run_initialisation_time"`
		Available int64 `json:"last_run_availability_time"`
		End       int64 `json:"data_end_time"`
	}
	if err := p.weatherGET(ctx, t, meteoMetadataURL, "", &meta); err != nil {
		return forecastData{}, err
	}
	day, err := time.ParseInLocation(time.DateOnly, date, messageZone)
	run, now := time.Unix(meta.Initial, 0), p.now()
	if err != nil || !freshForecast(run, now) || meta.Available < meta.Initial || meta.Available > now.Unix() ||
		meta.End < day.AddDate(0, 0, 1).Unix() {
		return forecastData{}, errors.New("weather_model_freshness_unverified")
	}
	args := url.Values{
		"latitude":   {strconv.FormatFloat(place.point.lat, 'f', 5, 64)},
		"longitude":  {strconv.FormatFloat(place.point.lon, 'f', 5, 64)},
		"models":     {"ecmwf_ifs"},
		"daily":      {"weather_code,temperature_2m_min,temperature_2m_max,precipitation_sum"},
		"timezone":   {"Asia/Shanghai"},
		"start_date": {date},
		"end_date":   {date},
	}
	u := forecastURL(meteoForecastURL, args)
	var response struct {
		Lat      *float64 `json:"latitude"`
		Lon      *float64 `json:"longitude"`
		Timezone string   `json:"timezone"`
		Offset   int      `json:"utc_offset_seconds"`
		Daily    struct {
			Date    []string   `json:"time"`
			Weather []*int     `json:"weather_code"`
			Min     []*float64 `json:"temperature_2m_min"`
			Max     []*float64 `json:"temperature_2m_max"`
			Precip  []*float64 `json:"precipitation_sum"`
		} `json:"daily"`
		Units struct {
			Min    string `json:"temperature_2m_min"`
			Max    string `json:"temperature_2m_max"`
			Precip string `json:"precipitation_sum"`
		} `json:"daily_units"`
	}
	if err := p.weatherGET(ctx, t, u, "", &response); err != nil {
		return forecastData{}, err
	}
	d := response.Daily
	if response.Lat == nil || response.Lon == nil || math.Abs(*response.Lat-place.point.lat) > 0.2 ||
		math.Abs(*response.Lon-place.point.lon) > 0.2 || response.Timezone != "Asia/Shanghai" ||
		response.Offset != 8*60*60 || response.Units.Max != "°C" || response.Units.Min != "°C" || response.Units.Precip != "mm" ||
		len(d.Date) != 1 || d.Date[0] != date || len(d.Weather) != 1 || d.Weather[0] == nil ||
		len(d.Min) != 1 || len(d.Max) != 1 || len(d.Precip) != 1 || !validTemps(d.Min[0], d.Max[0]) ||
		!validDailyPrecip(d.Precip[0]) {
		return forecastData{}, errors.New("weather_grid_or_day_unverified")
	}
	weather := wmoWeather(*d.Weather[0])
	if weather == "" {
		return forecastData{}, errors.New("weather_code_unknown")
	}
	return forecastData{Place: place, Date: date, Day: weather, Max: *d.Max[0], Min: *d.Min[0],
		Precip: d.Precip[0], Source: "open-meteo", Link: u, SourceTime: run}, nil
}

func wmoWeather(code int) string {
	switch code {
	case 0:
		return "晴"
	case 1:
		return "大致晴朗"
	case 2:
		return "局部多云"
	case 3:
		return "阴"
	case 45, 48:
		return "雾"
	case 51, 53, 55:
		return "毛毛雨"
	case 56, 57:
		return "冻毛毛雨"
	case 61, 63, 65:
		return "雨"
	case 66, 67:
		return "冻雨"
	case 71, 73, 75, 77:
		return "雪"
	case 80, 81, 82:
		return "阵雨"
	case 85, 86:
		return "阵雪"
	case 95:
		return "雷雨"
	case 96, 99:
		return "雷雨伴冰雹"
	default:
		return ""
	}
}
