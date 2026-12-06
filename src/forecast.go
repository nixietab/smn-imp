// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Service resolves a request to a location and builds its cached forecast.
type Service struct {
	smn         *SMN
	geo         *Geo
	cache       *Cache
	defaultCity string
}

func NewService(smn *SMN, geo *Geo, cache *Cache, defaultCity string) *Service {
	return &Service{smn: smn, geo: geo, cache: cache, defaultCity: defaultCity}
}

type Resolution struct {
	Cands  []Location
	Source string
	Geo    *GeoResult
	LocRaw []byte
}

type Bundle struct {
	Today  *Today
	Weekly *Weekly
	Alerts []Alert
	Area   *Area
	Raw    *rawPayloads
}

type rawPayloads struct {
	Geo       *GeoResult
	Location  []byte
	Today     []byte
	Weekly    []byte
	Areas     []byte
	ShortTerm []byte
}

func bundleKey(id int) string { return "loc:" + fmt.Sprint(id) }

// Resolve turns the request into a ranked candidate list. Search queries win
// over coordinates, which win over the client IP. When the IP cannot be
// geolocated, smn.default_city is used so local testing works without params.
func (s *Service) Resolve(ctx context.Context, q string, cc *coords, ip string, withRaw bool) (*Resolution, error) {
	if q != "" {
		if withRaw {
			locs, raw, err := s.smn.Candidates(ctx, q)
			if err != nil {
				return nil, err
			}
			return &Resolution{Cands: locs, Source: "search", LocRaw: raw}, nil
		}
		se, err := s.cachedSearch(ctx, q)
		if err != nil {
			return nil, err
		}
		return &Resolution{Cands: se.Locs, Source: "search"}, nil
	}

	if cc != nil {
		loc, raw, err := s.coord(ctx, cc.lat, cc.lon, withRaw)
		if err != nil {
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == 404 {
				return nil, fmt.Errorf("%w: sin ubicación para %s", errNoMatch, cc.label())
			}
			return nil, err
		}
		return &Resolution{Cands: []Location{*loc}, Source: "coords", LocRaw: raw}, nil
	}

	res := &Resolution{Source: "ip"}
	public := ip == "" || isPublicIP(ip)
	if s.geo != nil && public {
		if gr, ok := s.geo.Lookup(ip); ok {
			res.Geo = &gr
			if loc, raw, err := s.coord(ctx, gr.Latitude, gr.Longitude, withRaw); err == nil {
				res.Cands = []Location{*loc}
				res.Source = "ip"
				res.LocRaw = raw
				return res, nil
			} else {
				log.Printf("geo: coord lookup failed for ip=%s: %v", ip, err)
				if gr.City != "" {
					if se, serr := s.search(ctx, gr.City, withRaw); serr == nil {
						res.Cands = se.Locs
						res.Source = "ip-city"
						if withRaw {
							res.LocRaw = se.Raw
						}
						return res, nil
					}
				}
			}
		}
	} else if !public {
		log.Printf("geo: ip=%s is private/reserved", ip)
	}

	if s.defaultCity != "" {
		se, err := s.search(ctx, s.defaultCity, withRaw)
		if err != nil {
			return nil, fmt.Errorf("%w (smn.default_city=%q)", err, s.defaultCity)
		}
		res.Cands = se.Locs
		res.Source = "default-city"
		if withRaw {
			res.LocRaw = se.Raw
		}
		return res, nil
	}
	if !public {
		return nil, fmt.Errorf("geo: la IP %q es privada/reservada: usa ?w=<ciudad> o define smn.default_city", ip)
	}
	return nil, errors.New("geo: no se pudo determinar la ubicación")
}

type searchEntry struct {
	Locs []Location
	Raw  []byte
}

type coordEntry struct {
	Loc *Location
	Raw []byte
}

func (s *Service) search(ctx context.Context, q string, withRaw bool) (*searchEntry, error) {
	if withRaw {
		locs, raw, err := s.smn.Candidates(ctx, q)
		if err != nil {
			return nil, err
		}
		if len(locs) == 0 {
			return nil, fmt.Errorf("%w: %q", errNoMatch, q)
		}
		return &searchEntry{Locs: locs, Raw: raw}, nil
	}
	return s.cachedSearch(ctx, q)
}

func (s *Service) coord(ctx context.Context, lat, lon float64, withRaw bool) (*Location, []byte, error) {
	if withRaw {
		return s.smn.LookupCoords(ctx, lat, lon)
	}
	ce, err := s.cachedCoord(ctx, lat, lon)
	if err != nil {
		return nil, nil, err
	}
	return ce.Loc, nil, nil
}

func (s *Service) cachedSearch(ctx context.Context, q string) (*searchEntry, error) {
	v, _, err := s.cache.Do(ctx, "search:"+strings.ToLower(q), func(wc context.Context) (any, error) {
		locs, _, err := s.smn.Candidates(wc, q)
		if err != nil {
			return nil, err
		}
		if len(locs) == 0 {
			return nil, fmt.Errorf("%w: %q", errNoMatch, q)
		}
		return &searchEntry{Locs: locs}, nil
	})
	if err != nil {
		return nil, err
	}
	se, _ := v.(*searchEntry)
	return se, nil
}

func (s *Service) cachedCoord(ctx context.Context, lat, lon float64) (*coordEntry, error) {
	key := fmt.Sprintf("coord:%.3f,%.3f", lat, lon)
	v, _, err := s.cache.Do(ctx, key, func(wc context.Context) (any, error) {
		loc, _, err := s.smn.LookupCoords(wc, lat, lon)
		if err != nil {
			return nil, err
		}
		if loc == nil || loc.ID == 0 {
			return nil, errors.New("locations/coord: sin ubicación")
		}
		return &coordEntry{Loc: loc}, nil
	})
	if err != nil {
		return nil, err
	}
	ce, _ := v.(*coordEntry)
	return ce, nil
}

// Forecast walks the ranked candidates until one yields data. Results are
// cached per location id, so the winning candidate is remembered.
func (s *Service) Forecast(ctx context.Context, cands []Location) (Location, *Bundle, CacheState, error) {
	if len(cands) == 0 {
		return Location{}, nil, CacheMiss, errors.New("sin candidatos de ubicación")
	}
	for i, cand := range cands {
		if i >= maxCandidates {
			break
		}
		v, state, err := s.cache.Do(ctx, bundleKey(cand.ID), func(wc context.Context) (any, error) {
			return s.buildBundle(wc, cand, false)
		})
		if err != nil {
			if errors.Is(err, errNoObservation) || errors.Is(err, errNotFound) {
				continue
			}
			return Location{}, nil, state, err
		}
		b, _ := v.(*Bundle)
		return cand, b, state, nil
	}
	return Location{}, nil, CacheMiss, fmt.Errorf("sin pronóstico para los %d primeros candidatos", minInt(len(cands), maxCandidates))
}

func (s *Service) buildBundle(ctx context.Context, cand Location, withRaw bool) (*Bundle, error) {
	var (
		wg        sync.WaitGroup
		today     *Today
		todayRaw  []byte
		weekly    *Weekly
		weeklyRaw []byte
		terr      error

		alerts   []Alert
		area     *Area
		areasRaw []byte
		acpRaw   []byte
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		today, todayRaw, terr = s.smn.Today(ctx, cand.ID)
	}()
	go func() {
		defer wg.Done()
		weekly, weeklyRaw, _ = s.smn.Weekly(ctx, cand.ID)
	}()
	go func() {
		defer wg.Done()
		alerts, area, areasRaw, acpRaw = s.buildAlerts(ctx, cand, withRaw)
	}()
	wg.Wait()

	if terr != nil {
		return nil, terr
	}
	b := &Bundle{Today: today, Weekly: weekly, Alerts: alerts, Area: area}
	if withRaw {
		b.Raw = &rawPayloads{
			Location:  nil,
			Today:     todayRaw,
			Weekly:    weeklyRaw,
			Areas:     areasRaw,
			ShortTerm: acpRaw,
		}
	}
	return b, nil
}

func (s *Service) buildAlerts(ctx context.Context, loc Location, withRaw bool) ([]Alert, *Area, []byte, []byte) {
	var (
		wg         sync.WaitGroup
		areas      []Area
		feats      []ACP
		areasRaw   []byte
		acpRaw     []byte
		aerr, perr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		areas, areasRaw, aerr = s.areas(ctx, withRaw)
	}()
	go func() {
		defer wg.Done()
		feats, acpRaw, perr = s.shortTerm(ctx, withRaw)
	}()
	wg.Wait()

	if aerr != nil {
		log.Printf("alerts: areas/map: %v", aerr)
	}
	if perr != nil {
		log.Printf("alerts: forecast/map: %v", perr)
	}

	var matched *Area
	for i := range areas {
		if areas[i].ID == loc.AreaID {
			matched = &areas[i]
			break
		}
	}
	var alerts []Alert
	if matched != nil {
		alerts = append(alerts, areaToAlerts(*matched)...)
	}
	alerts = append(alerts, acpAlerts(loc.Province, feats)...)
	if !withRaw {
		areasRaw, acpRaw = nil, nil
	}
	return alerts, matched, areasRaw, acpRaw
}

func (s *Service) areas(ctx context.Context, withRaw bool) ([]Area, []byte, error) {
	if withRaw {
		return s.smn.Areas(ctx)
	}
	v, _, err := s.cache.Do(ctx, "areas", func(wc context.Context) (any, error) {
		areas, _, err := s.smn.Areas(wc)
		return areas, err
	})
	if err != nil {
		return nil, nil, err
	}
	areas, _ := v.([]Area)
	return areas, nil, nil
}

func (s *Service) shortTerm(ctx context.Context, withRaw bool) ([]ACP, []byte, error) {
	if withRaw {
		return s.smn.ShortTerm(ctx)
	}
	v, _, err := s.cache.Do(ctx, "shortterm", func(wc context.Context) (any, error) {
		feats, _, err := s.smn.ShortTerm(wc)
		return feats, err
	})
	if err != nil {
		return nil, nil, err
	}
	feats, _ := v.([]ACP)
	return feats, nil, nil
}

// ---- alerts ----------------------------------------------------------------

func areaToAlerts(a Area) []Alert {
	var out []Alert
	if sev := firstLabel(levelLabel(a.LevelAlert), levelLabel(a.Level)); sev != "" {
		out = append(out, Alert{Title: a.Name, Severity: sev, Description: joinEvents(a.AlertsEvents)})
	}
	if sev := levelLabel(a.LevelWarning); sev != "" {
		out = append(out, Alert{Title: a.Name, Severity: sev, Description: joinEvents(a.WarningsEvents)})
	}
	if sev := levelLabel(a.LevelCold); sev != "" {
		out = append(out, Alert{Title: a.Name, Severity: sev, Description: "bajas temperaturas"})
	}
	if sev := levelLabel(a.LevelHeat); sev != "" {
		out = append(out, Alert{Title: a.Name, Severity: sev, Description: "altas temperaturas"})
	}
	return out
}

func levelLabel(level string) string {
	u := strings.ToUpper(strings.TrimSpace(level))
	if u == "" || u == "NO_AVISO" || u == "SIN_EFECTO" {
		return ""
	}
	switch {
	case strings.HasPrefix(u, "AVISO"):
		return "AVISO"
	case strings.Contains(u, "PELIGRO"):
		return "PELIGRO"
	case strings.Contains(u, "RIESGO"):
		return "RIESGO"
	}
	return u
}

func firstLabel(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func joinEvents(events []map[string]string) string {
	seen := make(map[string]bool)
	var names []string
	for _, m := range events {
		for k, v := range m {
			if levelLabel(v) == "" {
				continue
			}
			name := strings.TrimSpace(k)
			u := strings.ToUpper(name)
			if name == "" || seen[u] {
				continue
			}
			seen[u] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func acpAlerts(province string, feats []ACP) []Alert {
	np := fold(province)
	var out []Alert
	for _, f := range feats {
		title := strings.TrimSpace(f.Title)
		if title == "" {
			continue
		}
		if np != "" && !strings.Contains(fold(f.Zones), np+":") {
			continue
		}
		desc := strings.TrimSpace(f.Duration)
		if z := strings.TrimSpace(f.Zones); z != "" {
			if desc != "" {
				desc += " - zonas: "
			} else {
				desc = "zonas: "
			}
			desc += truncateRunes(z, 180)
		}
		out = append(out, Alert{Title: title, Severity: "ACP", Description: desc})
	}
	return out
}

// ---- plain text ------------------------------------------------------------

func formatText(loc *Location, today *Today, weekly *Weekly, alerts []Alert) []byte {
	var b strings.Builder

	place := loc.Name
	if loc.Province != "" && !strings.Contains(place, loc.Province) {
		place += ", " + loc.Province
	}

	field(&b, "Ubicación", place)
	if today.StationName != "" {
		station := today.StationName
		if today.StationDistance > 0 {
			station += fmt.Sprintf(" (%.1f km)", today.StationDistance)
		}
		field(&b, "Estación", station)
	}
	if today.UpdatedDate != "" {
		field(&b, "Actualizado", today.UpdatedDate)
	}
	field(&b, "Condición", capitalize(today.Description))

	if today.HasFeelsLike {
		field(&b, "Temp/Sensación", fmt.Sprintf("%.1f/%.1f °C    (%.0f/%.0f °F)",
			today.Temperature, today.FeelsLike,
			cToF(today.Temperature), cToF(today.FeelsLike)))
	} else {
		field(&b, "Temp", fmt.Sprintf("%.1f °C    (%.0f °F)",
			today.Temperature, cToF(today.Temperature)))
	}
	if today.Humidity > 0 {
		field(&b, "Humedad", fmt.Sprintf("%.0f%%", today.Humidity))
	}
	if today.Pressure > 0 {
		field(&b, "Presión", fmt.Sprintf("%.0f hPa", today.Pressure))
	}
	if today.WindSpeedKph > 0 {
		field(&b, "Viento", fmt.Sprintf("%.1f km/h (%.0f mph) %s",
			today.WindSpeedKph, today.WindSpeedKph*0.621371, compass(today.WindDeg)))
	} else if today.WindDeg > 0 {
		field(&b, "Viento", fmt.Sprintf("desde el %s", compass(today.WindDeg)))
	}
	if today.Visibility > 0 {
		field(&b, "Visibilidad", fmt.Sprintf("%.1f km", today.Visibility))
	}

	if len(alerts) > 0 {
		b.WriteString("Alertas:\n")
		b.WriteString(formatAlerts(alerts))
	}
	if weekly != nil && len(weekly.Days) > 0 {
		b.WriteString("Pronóstico:\n")
		b.WriteString(formatWeekly(weekly.Days))
	}
	b.WriteByte('\n')
	return []byte(b.String())
}

func formatAlerts(alerts []Alert) string {
	var b strings.Builder
	for _, a := range alerts {
		b.WriteString("  - ")
		line := a.Title
		if a.Severity != "" {
			line = "[" + a.Severity + "] " + line
		}
		b.WriteString(line)
		if a.EndDate != "" {
			b.WriteString("  (hasta " + a.EndDate + ")")
		}
		b.WriteByte('\n')
		if a.Description != "" {
			b.WriteString("    " + strings.TrimSpace(a.Description) + "\n")
		}
	}
	return b.String()
}

func padRight(b *strings.Builder, s string, n int) {
	b.WriteString(s)
	if pad := n - utf8.RuneCountInString(s); pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	}
}

func field(b *strings.Builder, label, val string) {
	s := label + ":"
	b.WriteString(s)
	if n := 29 - utf8.RuneCountInString(s); n > 0 {
		b.WriteString(strings.Repeat(" ", n))
	} else {
		b.WriteByte(' ')
	}
	b.WriteString(val)
	b.WriteByte('\n')
}

func formatWeekly(days []Day) string {
	var b strings.Builder
	for i, d := range days {
		label := formatDayLabel(d.Date, i)
		b.WriteString("  ")
		padRight(&b, label, 14)
		b.WriteString(fmt.Sprintf("%2.0f/%2.0f°", d.Max, d.Min))
		b.WriteByte('\n')

		for _, p := range d.Periods {
			b.WriteString("    ")
			padRight(&b, periodName(p.Name), 10)
			padRight(&b, truncateRunes(capitalize(p.Desc), 24), 24)
			b.WriteString(fmt.Sprintf("  %2.0f-%2.0f%%", p.RainMin, p.RainMax))
			if p.WindSpeedMax > 0 {
				dir := p.WindDir
				if dir == "" && p.WindDeg > 0 {
					dir = compass(p.WindDeg)
				}
				b.WriteString("   ")
				padRight(&b, dir, 3)
				b.WriteString(fmt.Sprintf(" %3.0f-%3.0f km/h", p.WindSpeedMin, p.WindSpeedMax))
			}
			if p.GustMax > 0 {
				b.WriteString(fmt.Sprintf("  ráfagas %.0f-%.0f", p.GustMin, p.GustMax))
			}
			b.WriteByte('\n')
		}
		if i < len(days)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ---- formatting helpers ----------------------------------------------------

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func periodName(name string) string {
	switch name {
	case "early_morning":
		return "madrugada"
	case "morning":
		return "mañana"
	case "afternoon":
		return "tarde"
	case "night":
		return "noche"
	}
	return name
}

func formatDayLabel(dateStr string, fallbackIndex int) string {
	var t time.Time
	ok := false
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, dateStr); err == nil {
			t = parsed
			ok = true
			break
		}
	}
	if !ok {
		t = time.Now().AddDate(0, 0, fallbackIndex)
	}
	return fmt.Sprintf("%s %02d %s", spanishWeekday(t.Weekday()), t.Day(), spanishMonth(t.Month()))
}

func spanishWeekday(d time.Weekday) string {
	return [...]string{"dom", "lun", "mar", "mié", "jue", "vie", "sáb"}[d]
}

func spanishMonth(m time.Month) string {
	return [...]string{"", "ene", "feb", "mar", "abr", "may", "jun", "jul", "ago", "sep", "oct", "nov", "dic"}[m]
}

func compass(deg float64) string {
	dirs := [...]string{"N", "NE", "E", "SE", "S", "SO", "O", "NO"}
	if deg < 0 {
		deg += 360
	}
	return dirs[int((deg+22.5)/45)%8]
}

func cToF(c float64) float64 { return c*9/5 + 32 }

func apparentTempC(tempC, humidity, windKph float64) float64 {
	if humidity <= 0 {
		return 0
	}
	e := (humidity / 100.0) * 6.105 * math.Exp(17.27*tempC/(237.7+tempC))
	ws := windKph / 3.6
	return tempC + 0.33*e - 0.70*ws - 4.00
}

func capitalize(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r)) + s[size:]
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
