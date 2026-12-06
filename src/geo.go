// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

type Geo struct {
	cfg  GeoConfig
	http *http.Client

	mu sync.RWMutex
	db *maxminddb.Reader
}

type GeoResult struct {
	IP        string
	City      string
	Region    string
	Country   string
	Latitude  float64
	Longitude float64
}

type geoRecord struct {
	City struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"city"`
	Subdivisions []struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	Country struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"country"`
	Location struct {
		Latitude  float64 `maxminddb:"latitude"`
		Longitude float64 `maxminddb:"longitude"`
	} `maxminddb:"location"`
}

func NewGeo(cfg GeoConfig) *Geo {
	if !cfg.Enabled {
		log.Printf("geo: disabled")
		return nil
	}
	g := &Geo{cfg: cfg, http: &http.Client{Timeout: 5 * time.Minute}}

	if err := os.MkdirAll(filepath.Dir(cfg.Database), 0o755); err != nil {
		log.Printf("geo: cannot create %s: %v", filepath.Dir(cfg.Database), err)
		return nil
	}

	st, err := os.Stat(cfg.Database)
	switch {
	case os.IsNotExist(err):
		if !cfg.AutoDownload {
			log.Printf("geo: %s missing and auto_download is disabled; IP lookup disabled", cfg.Database)
			return nil
		}
		log.Printf("geo: downloading %s from %s to %s", cfg.EditionID, g.source(), cfg.Database)
		if err := g.download(); err != nil {
			log.Printf("geo: download failed: %v; IP lookup disabled", err)
			return nil
		}
	case err != nil:
		log.Printf("geo: stat %s: %v", cfg.Database, err)
		return nil
	case cfg.AutoDownload && time.Since(st.ModTime()) > cfg.UpdateAfter:
		// Update in the background: the current database remains usable.
		go func() {
			log.Printf("geo: %s is older than %s, updating from %s", cfg.Database, cfg.UpdateAfter, g.source())
			if err := g.download(); err != nil {
				log.Printf("geo: update failed: %v", err)
				return
			}
			if err := g.open(); err != nil {
				log.Printf("geo: reopen after update failed: %v", err)
			}
		}()
	}

	if err := g.open(); err != nil {
		log.Printf("geo: open %s: %v; IP lookup disabled", cfg.Database, err)
		return nil
	}
	log.Printf("geo: using %s", cfg.Database)
	return g
}

func (g *Geo) open() error {
	db, err := maxminddb.Open(g.cfg.Database)
	if err != nil {
		return err
	}
	g.mu.Lock()
	old := g.db
	g.db = db
	g.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Lookup returns the location for a public IP address.
func (g *Geo) Lookup(ip string) (GeoResult, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return GeoResult{}, false
	}
	addr = addr.Unmap()
	if !isPublicAddr(addr) {
		return GeoResult{}, false
	}
	g.mu.RLock()
	db := g.db
	g.mu.RUnlock()
	if db == nil {
		return GeoResult{}, false
	}
	var rec geoRecord
	if err := db.Lookup(addr).Decode(&rec); err != nil {
		return GeoResult{}, false
	}
	res := GeoResult{
		IP:        addr.String(),
		City:      firstMapValue(rec.City.Names, "es", "en"),
		Country:   firstMapValue(rec.Country.Names, "es", "en"),
		Latitude:  rec.Location.Latitude,
		Longitude: rec.Location.Longitude,
	}
	if len(rec.Subdivisions) > 0 {
		res.Region = firstMapValue(rec.Subdivisions[0].Names, "es", "en")
	}
	if res.Latitude == 0 && res.Longitude == 0 {
		return res, false
	}
	return res, true
}

func firstMapValue(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func isPublicAddr(addr netip.Addr) bool {
	return addr.IsValid() && !addr.IsLoopback() && !addr.IsPrivate() &&
		!addr.IsUnspecified() && !addr.IsLinkLocalUnicast() &&
		!addr.IsLinkLocalMulticast() && !addr.IsMulticast()
}

func isPublicIP(s string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	return err == nil && isPublicAddr(addr.Unmap())
}

const githubGeoLiteBase = "https://github.com/P3TERX/GeoLite.mmdb/releases/latest/download"

func (g *Geo) source() string {
	if strings.TrimSpace(g.cfg.LicenseKey) != "" {
		return "MaxMind"
	}
	return "GitHub"
}

func (g *Geo) download() error {
	if strings.TrimSpace(g.cfg.LicenseKey) != "" {
		return g.downloadMaxMind()
	}
	return g.downloadGitHub()
}

func (g *Geo) downloadGitHub() error {
	asset := g.cfg.EditionID
	if !strings.HasSuffix(asset, ".mmdb") {
		asset += ".mmdb"
	}
	u := strings.TrimRight(githubGeoLiteBase, "/") + "/" + url.PathEscape(asset)

	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "smn-imp")
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", u, resp.Status, strings.TrimSpace(string(body)))
	}

	tmp := g.cfg.Database + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, io.LimitReader(resp.Body, 1<<30))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := validateMMDB(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, g.cfg.Database); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	log.Printf("geo: saved %s", g.cfg.Database)
	return nil
}

func (g *Geo) downloadMaxMind() error {
	q := url.Values{}
	q.Set("edition_id", g.cfg.EditionID)
	q.Set("license_key", g.cfg.LicenseKey)
	q.Set("suffix", "tar.gz")
	u := "https://download.maxmind.com/app/geoip_download?" + q.Encode()

	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", u, resp.Status, strings.TrimSpace(string(body)))
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("archive has no .mmdb file")
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasSuffix(hdr.Name, ".mmdb") {
			continue
		}
		tmp := g.cfg.Database + ".tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(f, io.LimitReader(tr, 1<<30))
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return closeErr
		}
		if err := validateMMDB(tmp); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, g.cfg.Database); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		log.Printf("geo: saved %s", g.cfg.Database)
		return nil
	}
}

func validateMMDB(path string) error {
	db, err := maxminddb.Open(path)
	if err != nil {
		return fmt.Errorf("downloaded file is not a MaxMind DB: %w", err)
	}
	return db.Close()
}
