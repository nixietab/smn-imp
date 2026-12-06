// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxAttempts      = 3
	maxCandidates    = 3
	maxResponseBytes = 64 << 20
)

var (
	errNoObservation = errors.New("sin observación disponible")
	errNotFound      = errors.New("ubicación inexistente")
	errNoMatch       = errors.New("sin coincidencias")
	errBadRequest    = errors.New("solicitud inválida")
)

var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   32,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ResponseHeaderTimeout: 15 * time.Second,
}

// SMN is the upstream client. Only this file knows the SMN wire format.
type SMN struct {
	base     string
	password string
	debug    bool
	http     *http.Client

	mu    sync.Mutex
	token string
	exp   time.Time
	mint  *mintFlight
}

type mintFlight struct {
	done chan struct{}
	err  error
}

type APIError struct {
	Status int
	Method string
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("%s %s: %d", e.Method, e.Path, e.Status)
	if e.Body != "" {
		s += ": " + e.Body
	}
	return s
}

func NewSMN(cfg SMNConfig) *SMN {
	return &SMN{
		base:     strings.TrimRight(cfg.BaseURL, "/"),
		password: cfg.ProvisioningPassword,
		debug:    cfg.Debug,
		http:     &http.Client{Timeout: 25 * time.Second, Transport: sharedTransport},
	}
}

func (c *SMN) getToken(ctx context.Context) (string, error) {
	for {
		c.mu.Lock()
		if c.token != "" && time.Now().Before(c.exp) {
			tok := c.token
			c.mu.Unlock()
			return tok, nil
		}
		if f := c.mint; f != nil {
			c.mu.Unlock()
			select {
			case <-f.done:
				if f.err != nil {
					return "", f.err
				}
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		f := &mintFlight{done: make(chan struct{})}
		c.mint = f
		c.mu.Unlock()

		tok, exp, err := c.doMint(ctx)

		c.mu.Lock()
		if err == nil {
			c.token, c.exp = tok, exp
		}
		c.mint = nil
		c.mu.Unlock()

		f.err = err
		close(f.done)
		return tok, err
	}
}

func (c *SMN) doMint(ctx context.Context) (string, time.Time, error) {
	log.Printf("smn: minting anonymous JWT")
	buf, _ := json.Marshal(map[string]any{
		"device_type":  "ANDROID",
		"password":     c.password,
		"push_token":   "smn-imp-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		"receive_push": true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/users/create", bytes.NewReader(buf))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, &APIError{Status: resp.StatusCode, Method: http.MethodPost, Path: "/users/create", Body: strings.TrimSpace(string(raw))}
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", time.Time{}, err
	}
	if out.Token == "" {
		return "", time.Time{}, errors.New("users/create: empty token")
	}
	log.Printf("smn: minted JWT after %s", time.Since(start))
	return out.Token, time.Now().Add(50 * time.Minute), nil
}

func (c *SMN) invalidate() {
	c.mu.Lock()
	c.token = ""
	c.exp = time.Time{}
	c.mu.Unlock()
}

func (c *SMN) call(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var (
		lastErr     error
		authRetried bool
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			if err := backoff(ctx, attempt-1); err != nil {
				return nil, err
			}
		}
		token, err := c.getToken(ctx)
		if err != nil {
			return nil, err
		}
		status, raw, err := c.doOnce(ctx, method, path, body, token)
		if err != nil {
			lastErr = err
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			if authRetried {
				return nil, &APIError{Status: status, Method: method, Path: path, Body: strings.TrimSpace(string(raw))}
			}
			c.invalidate()
			authRetried = true
			attempt--
			continue
		}
		if status >= 500 {
			lastErr = &APIError{Status: status, Method: method, Path: path, Body: strings.TrimSpace(string(raw))}
			continue
		}
		if status != http.StatusOK {
			return nil, &APIError{Status: status, Method: method, Path: path, Body: strings.TrimSpace(string(raw))}
		}
		if c.debug {
			log.Printf("smn: RAW %s %s: %s", method, path, truncateBytes(string(raw), 8000))
		}
		return raw, nil
	}
	if lastErr == nil {
		lastErr = errors.New("smn: sin respuesta")
	}
	return nil, lastErr
}

func (c *SMN) doOnce(ctx context.Context, method, path string, body []byte, token string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	return resp.StatusCode, raw, err
}

func backoff(ctx context.Context, step int) error {
	d := time.Duration(150<<uint(step)) * time.Millisecond
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	d += time.Duration(rand.IntN(100)) * time.Millisecond
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---- endpoints -------------------------------------------------------------

var searchAliases = map[string]string{
	"capital federal": "Ciudad Autónoma de Buenos Aires",
}

func searchAlias(q string) string {
	if to, ok := searchAliases[norm(q)]; ok {
		return to
	}
	return q
}

func (c *SMN) Candidates(ctx context.Context, q string) ([]Location, []byte, error) {
	q = searchAlias(q)
	raw, err := c.call(ctx, http.MethodGet, "/locations/search/"+pathEscapeStrict(q), nil)
	if err != nil {
		return nil, raw, err
	}
	var locs []Location
	if err := json.Unmarshal(raw, &locs); err != nil {
		return nil, raw, err
	}
	return rankLocations(q, locs), raw, nil
}

func (c *SMN) LookupCoords(ctx context.Context, lat, lon float64) (*Location, []byte, error) {
	path := fmt.Sprintf("/locations/coord?lat=%s&lon=%s",
		strconv.FormatFloat(lat, 'f', -1, 64),
		strconv.FormatFloat(lon, 'f', -1, 64))
	raw, err := c.call(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, raw, err
	}
	if loc := parseLocation(raw); loc != nil {
		return loc, raw, nil
	}
	return nil, raw, fmt.Errorf("locations/coord: respuesta no reconocida: %s", truncateBytes(string(raw), 200))
}

func (c *SMN) Today(ctx context.Context, id int) (*Today, []byte, error) {
	raw, err := c.call(ctx, http.MethodGet, fmt.Sprintf("/forecast/today/%d", id), nil)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, nil, fmt.Errorf("%w (id=%d)", errNotFound, id)
		}
		return nil, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, raw, fmt.Errorf("%w (id=%d)", errNoObservation, id)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, raw, err
	}
	t := &Today{
		LocationName:     strPath(m, "location_name"),
		LocationProvince: strPath(m, "location_province"),
		AreaID:           int(numPath(m, "area_smn_api_id", "area_id")),
		Description:      strPath(m, "weather_description", "description", "condition", "weather", "estado"),
		Temperature:      numPath(m, "temperature", "temp", "temperature_c"),
		Humidity:         numPath(m, "humidity", "relative_humidity", "humedad"),
		Pressure:         numPath(m, "pressure", "presion"),
		WindSpeedKph:     numPath(m, "wind_speed", "wind_speed_kmh", "wind"),
		WindDeg:          numPath(m, "wind_deg", "wind_direction_deg", "wind_degrees"),
		WindDirection:    strPath(m, "wind_direction"),
		Visibility:       numPath(m, "visibility", "visibilidad"),
		IconID:           int(numPath(m, "weather_icon_id", "icon_id", "icon")),
		UpdatedDate:      strPath(m, "updated_date", "updated_date_string", "update_time", "last_updated"),
		StationName:      strPath(m, "station_name", "estacion", "station"),
		StationDistance:  numPath(m, "station_distance", "station_distance_km"),
	}
	if feels, ok := numPathOK(m, "feels_like", "feelslike", "apparent_temperature", "sensacion_termica"); ok {
		t.FeelsLike, t.HasFeelsLike = feels, true
	} else if t.Temperature != 0 {
		t.FeelsLike, t.HasFeelsLike = apparentTempC(t.Temperature, t.Humidity, t.WindSpeedKph), true
	}
	return t, raw, nil
}

func (c *SMN) Weekly(ctx context.Context, id int) (*Weekly, []byte, error) {
	raw, err := c.call(ctx, http.MethodGet, fmt.Sprintf("/forecast/weekly/%d", id), nil)
	if err != nil {
		return nil, raw, err
	}
	var wrap struct {
		UpdatedDate string           `json:"updated_date"`
		Forecasts   []map[string]any `json:"forecasts"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil || len(wrap.Forecasts) == 0 {
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err != nil || len(arr) == 0 {
			return nil, raw, fmt.Errorf("weekly: respuesta no reconocida: %s", truncateBytes(string(raw), 200))
		}
		wrap.Forecasts = arr
	}

	w := &Weekly{UpdatedDate: wrap.UpdatedDate}
	for _, m := range wrap.Forecasts {
		day := Day{
			Date:  strPath(m, "forecast_date", "date", "fecha"),
			Label: strPath(m, "forecast_date_string"),
			Min:   numPath(m, "temp_min", "min_temp", "min"),
			Max:   numPath(m, "temp_max", "max_temp", "max"),
		}
		for _, name := range []string{"early_morning", "morning", "afternoon", "night"} {
			pv, ok := m[name]
			if !ok || pv == nil {
				continue
			}
			pm, ok := pv.(map[string]any)
			if !ok {
				continue
			}
			p := Period{
				Name:         name,
				Temp:         numPath(pm, "temperature", "temp"),
				Desc:         strPath(pm, "weather_description", "description", "condition"),
				WindDir:      strPath(pm, "wind_direction"),
				WindDeg:      numPath(pm, "wind_deg", "wind_degrees"),
				RainMin:      rangeMin(pm, "rain_probability_range", "rain_probability"),
				RainMax:      rangeMax(pm, "rain_probability_range", "rain_probability"),
				HasRain:      rangeHas(pm, "rain_probability_range", "rain_probability"),
				WindSpeedMin: rangeMin(pm, "wind_speed_range", "wind_speed"),
				WindSpeedMax: rangeMax(pm, "wind_speed_range", "wind_speed"),
				HasWind:      rangeHas(pm, "wind_speed_range", "wind_speed"),
				GustMin:      rangeMin(pm, "wind_gust_range", "wind_gust"),
				GustMax:      rangeMax(pm, "wind_gust_range", "wind_gust"),
				HasGust:      rangeHas(pm, "wind_gust_range", "wind_gust"),
			}
			day.Periods = append(day.Periods, p)
		}
		w.Days = append(w.Days, day)
	}
	return w, raw, nil
}

func (c *SMN) Areas(ctx context.Context) ([]Area, []byte, error) {
	raw, err := c.call(ctx, http.MethodGet, "/locations/areas/map", nil)
	if err != nil {
		return nil, nil, err
	}
	var areas []Area
	if err := json.Unmarshal(raw, &areas); err != nil {
		return nil, raw, err
	}
	return areas, raw, nil
}

func (c *SMN) ShortTerm(ctx context.Context) ([]ACP, []byte, error) {
	raw, err := c.call(ctx, http.MethodGet, "/forecast/map", nil)
	if err != nil {
		return nil, nil, err
	}
	var fm struct {
		ShortTermAlerts *struct {
			Features []struct {
				Properties ACP `json:"properties"`
			} `json:"features"`
		} `json:"short_term_alerts"`
	}
	if err := json.Unmarshal(raw, &fm); err != nil {
		return nil, raw, err
	}
	out := []ACP{}
	if fm.ShortTermAlerts != nil {
		for _, f := range fm.ShortTermAlerts.Features {
			out = append(out, f.Properties)
		}
	}
	return out, raw, nil
}

// ---- data model ------------------------------------------------------------

type Location struct {
	ID         int    `json:"location_smn_api_id"`
	Name       string `json:"location_name"`
	Province   string `json:"location_province"`
	AreaID     int    `json:"area_smn_api_id"`
	Department string `json:"department,omitempty"`

	Lat      float64 `json:"-"`
	Lon      float64 `json:"-"`
	HasCoord bool    `json:"-"`
}

type Today struct {
	LocationName     string
	LocationProvince string
	AreaID           int
	Description      string
	Temperature      float64
	FeelsLike        float64
	HasFeelsLike     bool
	Humidity         float64
	Pressure         float64
	WindSpeedKph     float64
	WindDeg          float64
	WindDirection    string
	Visibility       float64
	IconID           int
	UpdatedDate      string
	StationName      string
	StationDistance  float64
}

type Period struct {
	Name         string
	Temp         float64
	Desc         string
	RainMin      float64
	RainMax      float64
	HasRain      bool
	WindSpeedMin float64
	WindSpeedMax float64
	HasWind      bool
	WindDir      string
	WindDeg      float64
	GustMin      float64
	GustMax      float64
	HasGust      bool
}

type Day struct {
	Date    string
	Label   string
	Min     float64
	Max     float64
	Periods []Period
}

type Weekly struct {
	UpdatedDate string
	Days        []Day
}

type Alert struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Severity    string `json:"severity"`
	StartDate   string `json:"start_date,omitempty"`
	EndDate     string `json:"end_date,omitempty"`
	Type        string `json:"type,omitempty"`
}

type Area struct {
	ID             int                 `json:"id"`
	Name           string              `json:"name"`
	Level          string              `json:"level"`
	LevelAlert     string              `json:"level_alert"`
	LevelWarning   string              `json:"level_warning"`
	LevelCold      string              `json:"level_cold"`
	LevelHeat      string              `json:"level_heat"`
	Alerts         []string            `json:"alerts"`
	Warnings       []string            `json:"warnings"`
	AlertsEvents   []map[string]string `json:"alerts_events"`
	WarningsEvents []map[string]string `json:"warnings_events"`
}

type ACP struct {
	Title    string `json:"title"`
	Zones    string `json:"zones"`
	Duration string `json:"duration"`
}

// ---- parsing ---------------------------------------------------------------

func parseLocation(raw []byte) *Location {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err == nil && m != nil {
		if loc := locationFromMap(m); loc != nil {
			return loc
		}
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
		if loc := locationFromMap(arr[0]); loc != nil {
			return loc
		}
	}
	var wrap map[string]any
	if err := json.Unmarshal(raw, &wrap); err == nil {
		for _, k := range []string{"location", "data", "result"} {
			if inner, ok := wrap[k].(map[string]any); ok {
				if loc := locationFromMap(inner); loc != nil {
					return loc
				}
			}
		}
	}
	return nil
}

func locationFromMap(m map[string]any) *Location {
	id := int(numPath(m, "id", "location_smn_api_id", "location_id", "ref.location_id"))
	if id == 0 {
		return nil
	}
	loc := &Location{
		ID:         id,
		Name:       strPath(m, "name", "location_name"),
		Province:   strPath(m, "province", "location_province"),
		AreaID:     int(numPath(m, "ref.area_id", "area_smn_api_id", "area_id")),
		Department: strPath(m, "department", "departamento", "location_department"),
	}
	if lat, ok := numPathOK(m, "coord.lat", "latitude", "lat"); ok {
		if lon, ok := numPathOK(m, "coord.lon", "longitude", "lon"); ok {
			loc.Lat, loc.Lon, loc.HasCoord = lat, lon, true
		}
	}
	return loc
}

func rangeMin(m map[string]any, paths ...string) float64 {
	for _, p := range paths {
		v := dig(m, p)
		if v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			if len(arr) >= 1 {
				if f, ok := toFloat(arr[0]); ok {
					return f
				}
			}
			return 0
		}
		if f, ok := toFloat(v); ok {
			return f
		}
	}
	return 0
}

func rangeMax(m map[string]any, paths ...string) float64 {
	for _, p := range paths {
		v := dig(m, p)
		if v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			if len(arr) >= 2 {
				if f, ok := toFloat(arr[1]); ok {
					return f
				}
			}
			return 0
		}
		if f, ok := toFloat(v); ok {
			return f
		}
	}
	return 0
}

func rangeHas(m map[string]any, paths ...string) bool {
	for _, p := range paths {
		v := dig(m, p)
		if v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			for _, x := range arr {
				if _, ok := toFloat(x); ok {
					return true
				}
			}
			return false
		}
		if _, ok := toFloat(v); ok {
			return true
		}
	}
	return false
}

func dig(m map[string]any, path string) any {
	parts := strings.Split(path, ".")
	var cur any = m
	for _, p := range parts {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = mm[p]
		if !ok {
			return nil
		}
	}
	return cur
}

func strPath(m map[string]any, paths ...string) string {
	for _, p := range paths {
		if v := dig(m, p); v != nil {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func numPath(m map[string]any, paths ...string) float64 {
	f, _ := numPathOK(m, paths...)
	return f
}

func numPathOK(m map[string]any, paths ...string) (float64, bool) {
	for _, p := range paths {
		if v := dig(m, p); v != nil {
			if f, ok := toFloat(v); ok {
				return f, true
			}
		}
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// ---- search ranking --------------------------------------------------------

func rankLocations(q string, locs []Location) []Location {
	if len(locs) < 2 {
		return locs
	}
	nq := norm(q)
	if nq == "" {
		return locs
	}
	qtoks := strings.Fields(nq)

	counts := map[string]int{}
	for _, l := range locs {
		if p := norm(l.Province); p != "" {
			counts[p]++
		}
	}
	modal, maxN := "", 0
	for p, n := range counts {
		if n > maxN || (n == maxN && p < modal) {
			modal, maxN = p, n
		}
	}
	if maxN < 2 {
		modal = ""
	}

	type scored struct {
		loc   Location
		score int
	}
	out := make([]scored, len(locs))
	for i, l := range locs {
		out[i] = scored{loc: l, score: scoreLocation(nq, qtoks, l, modal)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	ranked := make([]Location, len(out))
	for i, s := range out {
		ranked[i] = s.loc
	}
	return ranked
}

func scoreLocation(nq string, qtoks []string, l Location, modalProvince string) int {
	base, dept := splitName(l.Name)
	nb, nd, np := norm(base), norm(dept), norm(l.Province)

	var s int
	switch {
	case nb == nq && nb != "":
		s += 100
	case strings.HasPrefix(nb, nq):
		s += 50
	case containsAllTokens(nb, qtoks):
		s += 35
	}
	if nd != "" && nd == nq && nd != nb {
		s += 45
	}
	if np != "" && np == nq {
		s += 45
	}
	if nd != "" && nd == nb {
		s += 25
	}
	if nd == "capital" {
		s += 30
	}
	if nd != "" && np != "" && nd == np {
		s += 20
	}
	if stationish(base) {
		s -= 40
	}
	if modalProvince != "" && np == modalProvince {
		s += 15
	}
	return s
}

func splitName(name string) (base, dept string) {
	base = name
	if i := strings.IndexByte(name, '('); i >= 0 {
		base = strings.TrimSpace(name[:i])
		if j := strings.LastIndexByte(name, ')'); j > i {
			dept = strings.TrimSpace(name[i+1 : j])
		}
	}
	return base, dept
}

func stationish(base string) bool {
	n := fold(base)
	for _, k := range []string{"observatorio", "aeroparque", "aerodromo", "aeropuerto", "forestal"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

func containsAllTokens(s string, toks []string) bool {
	if len(toks) == 0 {
		return false
	}
	fields := strings.Fields(s)
	set := make(map[string]bool, len(fields))
	for _, f := range fields {
		set[f] = true
	}
	for _, t := range toks {
		if !set[t] {
			return false
		}
	}
	return true
}

func fold(s string) string {
	return strings.NewReplacer(
		"á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n", "ç", "c",
		"à", "a", "è", "e", "ì", "i", "ò", "o", "ù", "u", "º", "o", "ª", "a",
	).Replace(strings.ToLower(s))
}

func norm(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := true
	for _, r := range fold(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// ---- small helpers ---------------------------------------------------------

func pathEscapeStrict(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
