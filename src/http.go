// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const apiPath = "/api/v1/forecast"

type Server struct {
	cfg     *Config
	svc     *Service
	basic   *template.Template
	dotted  *template.Template
	routes  []uiRoute
	hosts   map[string]Mode
	favicon []byte
}

type uiRoute struct {
	prefix string
	mode   Mode
}

func NewServer(cfg *Config, svc *Service) (*Server, error) {
	baseDir := cfg.BaseDir
	if baseDir == "" {
		baseDir = "."
	}
	templatesDir := filepath.Join(baseDir, "templates")
	staticDir := filepath.Join(baseDir, "static")

	read := func(name string) ([]byte, error) {
		return os.ReadFile(name)
	}
	basicPath := filepath.Join(templatesDir, "basic.html")
	dottedPath := filepath.Join(templatesDir, "dotted.html")
	basicSrc, err := read(basicPath)
	if err != nil {
		return nil, err
	}
	dottedSrc, err := read(dottedPath)
	if err != nil {
		return nil, err
	}
	basic, err := template.New("basic").Parse(string(basicSrc))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", basicPath, err)
	}
	dotted, err := template.New("dotted").Parse(string(dottedSrc))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dottedPath, err)
	}

	s := &Server{
		cfg:    cfg,
		svc:    svc,
		basic:  basic,
		dotted: dotted,
		hosts:  make(map[string]Mode),
	}
	s.favicon, _ = read(filepath.Join(staticDir, "favicon.ico"))

	for path, rawMode := range cfg.UI.Routes {
		m, _ := parseMode(rawMode)
		prefix := path
		if prefix != "/" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		s.routes = append(s.routes, uiRoute{prefix: prefix, mode: m})
	}
	sort.Slice(s.routes, func(i, j int) bool { return len(s.routes[i].prefix) > len(s.routes[j].prefix) })

	for host, rawMode := range cfg.UI.Hosts {
		m, err := parseMode(rawMode)
		if err != nil {
			return nil, fmt.Errorf("ui.hosts[%q]: %w", host, err)
		}
		h := normalizeHost(host)
		if h == "" {
			return nil, fmt.Errorf("ui.hosts: invalid hostname %q", host)
		}
		s.hosts[h] = m
	}
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	switch r.URL.Path {
	case "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ok\n")
		return
	case "/favicon.ico":
		if len(s.favicon) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(s.favicon)
		return
	case apiPath:
		s.handleJSON(w, r)
		return
	}

	route, ok := s.match(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	mode := route.mode
	if hostMode, ok := s.hostMode(s.requestHost(r)); ok {
		mode = hostMode
	}
	s.handleForecast(w, r, mode)
}

func (s *Server) requestHost(r *http.Request) string {
	host := r.Host
	if s.cfg.Server.TrustProxy {
		if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
			if i := strings.IndexByte(forwarded, ','); i >= 0 {
				forwarded = forwarded[:i]
			}
			host = forwarded
		}
	}
	return normalizeHost(host)
}

func (s *Server) hostMode(host string) (Mode, bool) {
	if host == "" {
		return "", false
	}
	m, ok := s.hosts[host]
	return m, ok
}

func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(host, ".")
}

func (s *Server) match(path string) (uiRoute, bool) {
	for _, rt := range s.routes {
		if rt.prefix == "/" {
			return rt, true
		}
		if strings.HasSuffix(rt.prefix, "/") {
			if strings.HasPrefix(path, rt.prefix) {
				return rt, true
			}
		} else if path == rt.prefix {
			return rt, true
		}
	}
	return uiRoute{}, false
}

func (s *Server) handleForecast(w http.ResponseWriter, r *http.Request, routeMode Mode) {
	defer recoverHandler(w)

	q, cc, err := parseRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ip := s.clientIP(r)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	if r.URL.Query().Get("raw") == "1" {
		if !s.cfg.API.Raw {
			http.Error(w, "raw output is disabled", http.StatusNotFound)
			return
		}
		s.handleRaw(ctx, w, r, q, cc, ip)
		return
	}
	if strings.EqualFold(r.URL.Query().Get("format"), "json") {
		s.writeJSON(ctx, w, q, cc, ip)
		return
	}

	res, err := s.svc.Resolve(ctx, q, cc, ip, false)
	if err != nil {
		s.writeLookupError(w, ip, err)
		return
	}
	loc, b, state, err := s.svc.Forecast(ctx, res.Cands)
	if err != nil {
		log.Printf("req %s forecast: %v", ip, err)
		http.Error(w, "forecast: "+err.Error(), http.StatusBadGateway)
		return
	}
	query := q
	if query == "" && cc != nil {
		query = cc.label()
	}
	log.Printf("req %s query=%q src=%s id=%d cache=%s", ip, query, res.Source, loc.ID, state)

	mode := s.pickMode(r, routeMode)
	w.Header().Set("X-Cache", state.String())
	w.Header().Set("Cache-Control", "public, max-age=60")

	switch mode {
	case ModeText:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(formatText(&loc, b.Today, b.Weekly, b.Alerts))
	case ModeBasic:
		body, err := s.renderBasic(r, &loc, b)
		if err != nil {
			log.Printf("basic render: %v", err)
			http.Error(w, "render error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(body)
	case ModeDotted:
		var buf bytes.Buffer
		title := loc.Name
		if loc.Province != "" && !strings.Contains(title, loc.Province) {
			title += ", " + loc.Province
		}
		if err := s.dotted.Execute(&buf, struct {
			Title  string
			APIURL string
		}{Title: title + " - clima", APIURL: apiPath}); err != nil {
			log.Printf("dotted render: %v", err)
			http.Error(w, "render error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(buf.Bytes())
	}
}

func (s *Server) handleJSON(w http.ResponseWriter, r *http.Request) {
	q, cc, err := parseRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ip := s.clientIP(r)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	s.writeJSON(ctx, w, q, cc, ip)
}

func (s *Server) writeJSON(ctx context.Context, w http.ResponseWriter, q string, cc *coords, ip string) {
	res, err := s.svc.Resolve(ctx, q, cc, ip, false)
	if err != nil {
		s.writeLookupError(w, ip, err)
		return
	}
	loc, b, state, err := s.svc.Forecast(ctx, res.Cands)
	if err != nil {
		log.Printf("api %s forecast: %v", ip, err)
		http.Error(w, "forecast: "+err.Error(), http.StatusBadGateway)
		return
	}
	body, err := json.Marshal(buildAPIResponse(q, res.Source, &loc, b))
	if err != nil {
		http.Error(w, "json: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.Header().Set("X-Cache", state.String())
	_, _ = w.Write(append(body, '\n'))
}

func (s *Server) handleRaw(ctx context.Context, w http.ResponseWriter, r *http.Request, q string, cc *coords, ip string) {
	res, err := s.svc.Resolve(ctx, q, cc, ip, true)
	if err != nil {
		s.writeLookupError(w, ip, err)
		return
	}
	query := q
	if query == "" && cc != nil {
		query = cc.label()
	}
	for i, cand := range res.Cands {
		if i >= maxCandidates {
			break
		}
		b, err := s.svc.buildBundle(ctx, cand, true)
		if err != nil {
			if errors.Is(err, errNoObservation) || errors.Is(err, errNotFound) {
				continue
			}
			http.Error(w, "raw: "+err.Error(), http.StatusBadGateway)
			return
		}
		out := rawBundle{
			Query:      query,
			Source:     res.Source,
			Candidates: res.Cands,
			Location:   rawMsg(res.LocRaw),
			Today:      rawMsg(b.Raw.Today),
			Weekly:     rawMsg(b.Raw.Weekly),
			Areas:      rawMsg(b.Raw.Areas),
			ShortTerm:  rawMsg(b.Raw.ShortTerm),
		}
		if res.Geo != nil {
			if g, err := json.Marshal(res.Geo); err == nil {
				out.Geo = g
			}
		}
		body, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			http.Error(w, "raw: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
		return
	}
	http.Error(w, "raw: sin pronóstico", http.StatusNotFound)
}

func (s *Server) writeLookupError(w http.ResponseWriter, ip string, err error) {
	log.Printf("req %s lookup: %v", ip, err)
	switch {
	case errors.Is(err, errNoMatch):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "lookup: "+err.Error(), http.StatusBadGateway)
	}
}

func (s *Server) pickMode(r *http.Request, routeMode Mode) Mode {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format"))) {
	case "text", "plain":
		return ModeText
	case "basic":
		return ModeBasic
	case "dotted":
		return ModeDotted
	case "html":
		return s.htmlMode(routeMode)
	}
	switch routeMode {
	case ModeText, ModeBasic, ModeDotted:
		return routeMode
	default:
		if s.cfg.UI.CurlText && isCurlLike(r) {
			return ModeText
		}
		return s.htmlMode(routeMode)
	}
}

func (s *Server) htmlMode(routeMode Mode) Mode {
	if routeMode == ModeDotted || routeMode == ModeBasic {
		return routeMode
	}
	m, _ := parseMode(s.cfg.UI.AutoBrowser)
	return m
}

func isCurlLike(r *http.Request) bool {
	ua := strings.ToLower(r.UserAgent())
	for _, k := range []string{"curl/", "wget/", "httpie/", "python-requests/", "go-http-client/"} {
		if strings.Contains(ua, k) {
			return true
		}
	}
	acc := strings.ToLower(r.Header.Get("Accept"))
	return acc != "" && !strings.Contains(acc, "text/html")
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.Server.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i > 0 {
				return strings.TrimSpace(xff[:i])
			}
			return strings.TrimSpace(xff)
		}
		if xr := r.Header.Get("X-Real-IP"); xr != "" {
			return strings.TrimSpace(xr)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

type coords struct{ lat, lon float64 }

func (c coords) label() string {
	return strconv.FormatFloat(c.lat, 'f', -1, 64) + "," + strconv.FormatFloat(c.lon, 'f', -1, 64)
}

func parseRequest(r *http.Request) (string, *coords, error) {
	q := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("w"), r.URL.Query().Get("q"), r.URL.Query().Get("weather")))
	latStr := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("lat"), r.URL.Query().Get("latitude")))
	lonStr := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("lon"), r.URL.Query().Get("lng"), r.URL.Query().Get("longitude")))
	if latStr == "" && lonStr == "" {
		return q, nil, nil
	}
	c, err := parseCoords(latStr, lonStr)
	if err != nil {
		return "", nil, err
	}
	return q, &c, nil
}

func parseCoords(latStr, lonStr string) (coords, error) {
	if latStr == "" || lonStr == "" {
		return coords{}, fmt.Errorf("%w: lat y lon deben enviarse juntos", errBadRequest)
	}
	num := func(s, name string) (float64, error) {
		v, err := strconv.ParseFloat(strings.ReplaceAll(s, ",", "."), 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %s no es un número: %q", errBadRequest, name, s)
		}
		return v, nil
	}
	lat, err := num(latStr, "lat")
	if err != nil {
		return coords{}, err
	}
	lon, err := num(lonStr, "lon")
	if err != nil {
		return coords{}, err
	}
	if lat < -90 || lat > 90 {
		return coords{}, fmt.Errorf("%w: lat fuera de rango [-90, 90]: %g", errBadRequest, lat)
	}
	if lon < -180 || lon > 180 {
		return coords{}, fmt.Errorf("%w: lon fuera de rango [-180, 180]: %g", errBadRequest, lon)
	}
	return coords{lat: lat, lon: lon}, nil
}

func recoverHandler(w http.ResponseWriter) {
	if rec := recover(); rec != nil {
		log.Printf("panic in handler: %v", rec)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// basic html generation

type pageView struct {
	Title    string
	Body     template.HTML
	TextHref string
}

func (s *Server) renderBasic(r *http.Request, loc *Location, b *Bundle) ([]byte, error) {
	place := loc.Name
	if loc.Province != "" && !strings.Contains(place, loc.Province) {
		place += ", " + loc.Province
	}
	v := &pageView{
		Title: place + " - pronóstico",
		Body:  template.HTML(colorize(string(formatText(loc, b.Today, b.Weekly, b.Alerts)))),
	}
	tv := cloneQuery(r.URL.Query())
	tv.Set("format", "text")
	tv.Del("raw")
	v.TextHref = "?" + tv.Encode()
	var buf bytes.Buffer
	if err := s.basic.Execute(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func cloneQuery(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

var (
	fieldRe  = regexp.MustCompile(`^([^:]+):( +)(.*)$`)
	alertRe  = regexp.MustCompile(`^  - (\[([^\]]+)\] )?(.*)$`)
	dayRe    = regexp.MustCompile(`^  (\S{3} \d{2} \S{3})( +)(\d+\s*/\s*\d+°)$`)
	periodRe = regexp.MustCompile(`^    (\S+)( +)(.*)$`)
	rainRe   = regexp.MustCompile(`(\d+\s*-\s*\d+%)`)
	gustRe   = regexp.MustCompile(`(ráfagas \d+\s*-\s*\d+)`)
)

func colorize(plain string) string {
	var b strings.Builder
	section := 0
	for i, raw := range strings.Split(plain, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		line := html.EscapeString(raw)
		switch {
		case raw == "Alertas:":
			section = 1
			b.WriteString(`<span class="section">` + line + `</span>`)
		case raw == "Pronóstico:":
			section = 2
			b.WriteString(`<span class="section">` + line + `</span>`)
		case section == 1 && alertRe.MatchString(raw):
			m := alertRe.FindStringSubmatch(raw)
			out := html.EscapeString("  - ")
			if m[1] != "" {
				out += `<span class="sev sev-` + severityClass(m[2]) + `">` + html.EscapeString(m[1]) + `</span>`
			}
			out += `<span class="zone">` + html.EscapeString(m[3]) + `</span>`
			b.WriteString(out)
		case section == 1 && strings.HasPrefix(raw, "    "):
			b.WriteString(`<span class="adesc">` + line + `</span>`)
		case section == 2 && dayRe.MatchString(raw):
			m := dayRe.FindStringSubmatch(raw)
			b.WriteString(`  <span class="day">` + html.EscapeString(m[1]) + `</span>` +
				html.EscapeString(m[2]) + `<span class="range">` + html.EscapeString(m[3]) + `</span>`)
		case section == 2 && periodRe.MatchString(raw):
			m := periodRe.FindStringSubmatch(raw)
			rest := html.EscapeString(m[3])
			head, tail := rest, ""
			if loc := rainRe.FindStringIndex(rest); loc != nil {
				head, tail = rest[:loc[0]], rest[loc[0]:]
			} else {
				tail = rest
			}
			tail = rainRe.ReplaceAllString(tail, `<span class="rain">$1</span>`)
			tail = gustRe.ReplaceAllString(tail, `<span class="gust">$1</span>`)
			out := `    <span class="pn">` + html.EscapeString(m[1]) + `</span>` +
				html.EscapeString(m[2]) + head
			if tail != "" {
				out += `<span class="v">` + tail + `</span>`
			}
			b.WriteString(out)
		case fieldRe.MatchString(raw):
			m := fieldRe.FindStringSubmatch(raw)
			out := `<span class="k">` + html.EscapeString(m[1]) + `:</span>` + html.EscapeString(m[2]) + `<span class="v">`
			switch m[1] {
			case "Temp/Sensación", "Temp":
				out += `<span class="temp">` + html.EscapeString(m[3]) + `</span>`
			case "Condición":
				out += `<span class="cond">` + html.EscapeString(m[3]) + `</span>`
			default:
				out += html.EscapeString(m[3])
			}
			out += `</span>`
			b.WriteString(out)
		default:
			b.WriteString(line)
		}
	}
	return b.String()
}

func severityClass(sev string) string {
	u := strings.ToUpper(strings.TrimSpace(sev))
	switch {
	case strings.Contains(u, "PELIGRO"):
		return "peligro"
	case strings.Contains(u, "RIESGO"):
		return "riesgo"
	case u == "AVISO":
		return "aviso"
	case u == "ACP":
		return "acp"
	}
	return "otro"
}

// stable json for the dotted ui

type apiCoord struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type apiLocation struct {
	ID       int       `json:"id"`
	Name     string    `json:"name"`
	Province string    `json:"province"`
	AreaID   int       `json:"area_smn_api_id"`
	Coord    *apiCoord `json:"coord,omitempty"`
}

type apiToday struct {
	LocationName       string   `json:"location_name"`
	Temperature        float64  `json:"temperature"`
	WeatherDescription string   `json:"weather_description"`
	Humidity           float64  `json:"humidity"`
	Pressure           float64  `json:"pressure"`
	WindSpeed          float64  `json:"wind_speed"`
	WindDirection      string   `json:"wind_direction"`
	Visibility         float64  `json:"visibility"`
	FeelsLike          *float64 `json:"feels_like"`
	StationName        string   `json:"station_name"`
	StationDistance    float64  `json:"station_distance"`
	UpdatedDate        string   `json:"updated_date"`
	AreaSMNApiID       int      `json:"area_smn_api_id"`
}

type apiPeriod struct {
	Temperature          float64   `json:"temperature"`
	WeatherDescription   string    `json:"weather_description"`
	RainProbabilityRange []float64 `json:"rain_probability_range"`
	WindDirection        string    `json:"wind_direction"`
	WindSpeedRange       []float64 `json:"wind_speed_range"`
	WindGustRange        []float64 `json:"wind_gust_range"`
}

type apiDay struct {
	ForecastDate       string     `json:"forecast_date"`
	ForecastDateString string     `json:"forecast_date_string"`
	TempMin            float64    `json:"temp_min"`
	TempMax            float64    `json:"temp_max"`
	EarlyMorning       *apiPeriod `json:"early_morning"`
	Morning            *apiPeriod `json:"morning"`
	Afternoon          *apiPeriod `json:"afternoon"`
	Night              *apiPeriod `json:"night"`
}

type apiWeekly struct {
	UpdatedDate string   `json:"updated_date"`
	Forecasts   []apiDay `json:"forecasts"`
}

type apiResponse struct {
	Query    string      `json:"query,omitempty"`
	Source   string      `json:"source,omitempty"`
	Location apiLocation `json:"location"`
	Today    apiToday    `json:"today"`
	Weekly   apiWeekly   `json:"weekly"`
	Areas    []Area      `json:"areas,omitempty"`
	Alerts   []Alert     `json:"alerts,omitempty"`
}

func buildAPIResponse(q, source string, loc *Location, b *Bundle) apiResponse {
	out := apiResponse{
		Query:  q,
		Source: source,
		Location: apiLocation{
			ID:       loc.ID,
			Name:     loc.Name,
			Province: loc.Province,
			AreaID:   loc.AreaID,
		},
		Weekly: apiWeekly{},
	}
	if loc.HasCoord {
		out.Location.Coord = &apiCoord{Lat: loc.Lat, Lon: loc.Lon}
	}
	if t := b.Today; t != nil {
		out.Today = apiToday{
			LocationName:       t.LocationName,
			Temperature:        t.Temperature,
			WeatherDescription: t.Description,
			Humidity:           t.Humidity,
			Pressure:           t.Pressure,
			WindSpeed:          t.WindSpeedKph,
			WindDirection:      t.WindDirection,
			Visibility:         t.Visibility,
			StationName:        t.StationName,
			StationDistance:    t.StationDistance,
			UpdatedDate:        t.UpdatedDate,
			AreaSMNApiID:       t.AreaID,
		}
		if t.HasFeelsLike {
			v := t.FeelsLike
			out.Today.FeelsLike = &v
		}
	}
	if w := b.Weekly; w != nil {
		out.Weekly.UpdatedDate = w.UpdatedDate
		out.Weekly.Forecasts = make([]apiDay, 0, len(w.Days))
		for _, d := range w.Days {
			ad := apiDay{
				ForecastDate:       d.Date,
				ForecastDateString: d.Label,
				TempMin:            d.Min,
				TempMax:            d.Max,
			}
			for i := range d.Periods {
				p := &d.Periods[i]
				per := &apiPeriod{
					Temperature:        p.Temp,
					WeatherDescription: p.Desc,
					WindDirection:      p.WindDir,
				}
				if p.HasRain {
					per.RainProbabilityRange = []float64{p.RainMin, p.RainMax}
				}
				if p.HasWind {
					per.WindSpeedRange = []float64{p.WindSpeedMin, p.WindSpeedMax}
				}
				if p.HasGust {
					per.WindGustRange = []float64{p.GustMin, p.GustMax}
				}
				switch p.Name {
				case "early_morning":
					ad.EarlyMorning = per
				case "morning":
					ad.Morning = per
				case "afternoon":
					ad.Afternoon = per
				case "night":
					ad.Night = per
				}
			}
			out.Weekly.Forecasts = append(out.Weekly.Forecasts, ad)
		}
	}
	if b.Area != nil {
		out.Areas = []Area{*b.Area}
	}
	out.Alerts = b.Alerts
	return out
}

// raw output

type rawBundle struct {
	Query      string          `json:"query,omitempty"`
	Source     string          `json:"source,omitempty"`
	Candidates []Location      `json:"candidates,omitempty"`
	Geo        json.RawMessage `json:"geo,omitempty"`
	Location   json.RawMessage `json:"location,omitempty"`
	Today      json.RawMessage `json:"today,omitempty"`
	Weekly     json.RawMessage `json:"weekly,omitempty"`
	Areas      json.RawMessage `json:"areas,omitempty"`
	ShortTerm  json.RawMessage `json:"short_term,omitempty"`
}

func rawMsg(b []byte) json.RawMessage {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	return json.RawMessage(b)
}
