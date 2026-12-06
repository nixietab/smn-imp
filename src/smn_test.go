// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestRankLocations(t *testing.T) {
	locs := []Location{
		{ID: 1, Name: "San Carlos de Bariloche", Province: "Río Negro"},
		{ID: 2, Name: "Bariloche", Province: "Río Negro"},
		{ID: 3, Name: "San Carlos", Province: "Mendoza"},
	}
	got := rankLocations("Bariloche", locs)
	if len(got) == 0 || got[0].ID != 2 {
		t.Fatalf("first id = %v, want 2", got)
	}
}

func TestParseCoordLocation(t *testing.T) {
	raw := []byte(`{
		"id": 4864,
		"name": "Ciudad Autónoma de Buenos Aires",
		"province": "CABA",
		"area_id": 762,
		"coord": {"lat": -34.6217, "lon": -58.4258}
	}`)
	loc := parseLocation(raw)
	if loc == nil || loc.ID != 4864 {
		t.Fatalf("location = %+v", loc)
	}
	if !loc.HasCoord || loc.Lat != -34.6217 || loc.Lon != -58.4258 {
		t.Fatalf("coord = %+v", loc)
	}
}

func TestAPIResponseShape(t *testing.T) {
	loc := &Location{ID: 1, Name: "Test", Province: "P", AreaID: 2, Lat: -34, Lon: -58, HasCoord: true}
	b := &Bundle{
		Today: &Today{Temperature: 20, Description: "Sol", HasFeelsLike: true, FeelsLike: 19},
		Weekly: &Weekly{Days: []Day{{
			Date: "2026-01-01", Label: "jue. 01", Min: 10, Max: 20,
			Periods: []Period{{Name: "afternoon", Temp: 20, Desc: "Sol", HasRain: true, RainMin: 0, RainMax: 10}},
		}}},
	}
	raw, err := json.Marshal(buildAPIResponse("q", "search", loc, b))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Location apiLocation `json:"location"`
		Weekly   apiWeekly   `json:"weekly"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Location.Coord == nil || out.Weekly.Forecasts[0].Afternoon == nil {
		t.Fatalf("unexpected shape: %s", raw)
	}
	if len(out.Weekly.Forecasts[0].Afternoon.RainProbabilityRange) != 2 {
		t.Fatalf("rain range missing: %s", raw)
	}
}

func TestParseCoords(t *testing.T) {
	c, err := parseCoords("-34,6", "-58.4")
	if err != nil || c.lat != -34.6 || c.lon != -58.4 {
		t.Fatalf("coords = %+v, err = %v", c, err)
	}
	if _, err := parseCoords("x", "1"); err == nil {
		t.Fatal("expected error")
	}
}

func TestIsCurlLike(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("User-Agent", "curl/8.0")
	if !isCurlLike(r) {
		t.Fatal("curl should be detected")
	}
	r.Header.Set("User-Agent", "Mozilla/5.0")
	r.Header.Set("Accept", "text/html")
	if isCurlLike(r) {
		t.Fatal("browser should not be detected as curl")
	}
}

func TestHostMode(t *testing.T) {
	s := &Server{hosts: map[string]Mode{
		"basic.example.com": ModeBasic,
		"text.example.com":  ModeText,
	}}
	cases := []struct {
		host string
		want Mode
	}{
		{"basic.example.com:9072", ModeBasic},
		{"TEXT.EXAMPLE.COM", ModeText},
		{"text.example.com.", ModeText},
	}
	for _, tc := range cases {
		got, ok := s.hostMode(normalizeHost(tc.host))
		if !ok || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.host, got, ok, tc.want)
		}
	}
}
