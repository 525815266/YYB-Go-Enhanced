package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const serverLocationCacheTTL = 10 * time.Minute

type scanRegionCheck struct {
	CrossRegion    bool           `json:"cross_region"`
	SameNetwork    bool           `json:"same_network,omitempty"`
	ClientLocation *proxyLocation `json:"client_location,omitempty"`
	ServerLocation *proxyLocation `json:"server_location,omitempty"`
	Reason         string         `json:"reason,omitempty"`
}

var (
	publicIPLocationEndpoint = "http://ip-api.com/json/"
	reverseGeocodeEndpoint   = "https://nominatim.openstreetmap.org/reverse"
)

type proxyLocationIn struct {
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
}

type proxyLocation struct {
	Province     string `json:"province"`
	City         string `json:"city"`
	Source       string `json:"source"`
	IP           string `json:"ip,omitempty"`
	ProvinceCode string `json:"province_code,omitempty"`
	CityCode     string `json:"city_code,omitempty"`
	Matched      bool   `json:"matched"`
}

func (a *App) handleProxyLocationRecommend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body proxyLocationIn
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	location, err := a.lookupProxyLocation(r.Context(), r, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法推荐代理地区: "+err.Error())
		return
	}
	if err := a.matchProxyLocation(r.Context(), &location); err != nil {
		writeError(w, http.StatusBadGateway, "地区已定位，但无法匹配代理地区: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, location)
}

func (a *App) lookupProxyLocation(ctx context.Context, r *http.Request, body proxyLocationIn) (proxyLocation, error) {
	if body.Latitude != nil || body.Longitude != nil {
		if body.Latitude == nil || body.Longitude == nil || *body.Latitude < -90 || *body.Latitude > 90 || *body.Longitude < -180 || *body.Longitude > 180 {
			return proxyLocation{}, fmt.Errorf("手机定位坐标无效")
		}
		return a.reverseGeocode(ctx, *body.Latitude, *body.Longitude)
	}
	if ip := publicLocationIP(r); ip != "" {
		return a.lookupPublicIP(ctx, ip, "client_public_ip")
	}
	return proxyLocation{}, fmt.Errorf("无法识别当前设备的公网城市，请用手机定位或手动选择")
}

func (a *App) handleProxyLocationCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ip := publicLocationIP(r)
	if ip == "" {
		writeJSON(w, http.StatusOK, scanRegionCheck{
			CrossRegion: false,
			SameNetwork: true,
			Reason:      "局域网或本机访问，默认直连",
		})
		return
	}
	clientLoc, err := a.lookupPublicIP(r.Context(), ip, "client_public_ip")
	serverLoc, serr := a.serverPublicLocation(r.Context())
	if err != nil || serr != nil {
		writeJSON(w, http.StatusOK, scanRegionCheck{
			CrossRegion: false,
			Reason:      "未能确认跨地区，默认直连",
		})
		return
	}
	same := locationsSameRegion(clientLoc, serverLoc)
	clientLoc.IP = ""
	serverLoc.IP = ""
	if same {
		writeJSON(w, http.StatusOK, scanRegionCheck{
			CrossRegion:    false,
			ClientLocation: &clientLoc,
			ServerLocation: &serverLoc,
			Reason:         "当前网络与部署机器同地区，默认直连",
		})
		return
	}
	if err := a.matchProxyLocation(r.Context(), &clientLoc); err != nil {
		clientLoc.Matched = false
	}
	writeJSON(w, http.StatusOK, scanRegionCheck{
		CrossRegion:    true,
		ClientLocation: &clientLoc,
		ServerLocation: &serverLoc,
		Reason:         "检测到当前网络与部署机器不在同一地区",
	})
}

func (a *App) serverPublicLocation(ctx context.Context) (proxyLocation, error) {
	endpoint := publicIPLocationEndpoint
	a.serverLocMu.Lock()
	if a.serverLoc != nil && a.serverLocEndpoint == endpoint && time.Since(a.serverLocAt) < serverLocationCacheTTL {
		cached := *a.serverLoc
		a.serverLocMu.Unlock()
		return cached, nil
	}
	a.serverLocMu.Unlock()

	loc, err := a.lookupPublicIP(ctx, "", "server_public_ip")
	if err != nil {
		return proxyLocation{}, err
	}
	a.serverLocMu.Lock()
	copyLoc := loc
	a.serverLoc = &copyLoc
	a.serverLocAt = time.Now()
	a.serverLocEndpoint = endpoint
	a.serverLocMu.Unlock()
	return loc, nil
}

func locationsSameRegion(client, server proxyLocation) bool {
	if client.IP != "" && server.IP != "" && client.IP == server.IP {
		return true
	}
	cp, sp := normalizeRegionName(client.Province), normalizeRegionName(server.Province)
	if cp == "" || sp == "" || cp != sp {
		return false
	}
	cc, sc := normalizeRegionName(client.City), normalizeRegionName(server.City)
	if cc != "" && sc != "" {
		return cc == sc
	}
	return true
}

func publicLocationIP(r *http.Request) string {
	for _, candidate := range []string{clientIP(r), r.Header.Get("X-Real-IP")} {
		ip := net.ParseIP(strings.TrimSpace(candidate))
		if ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			return ip.String()
		}
	}
	return ""
}

func (a *App) lookupPublicIP(ctx context.Context, ip, source string) (proxyLocation, error) {
	endpoint := publicIPLocationEndpoint
	if ip != "" {
		endpoint += url.PathEscape(ip)
	}
	separator := "?"
	if strings.Contains(endpoint, "?") {
		separator = "&"
	}
	endpoint += separator + "lang=zh-CN&fields=status,message,country,regionName,city,query"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return proxyLocation{}, err
	}
	req.Header.Set("User-Agent", "YYB-Go location recommendation")
	var payload struct {
		Status   string `json:"status"`
		Message  string `json:"message"`
		Province string `json:"regionName"`
		City     string `json:"city"`
		IP       string `json:"query"`
	}
	if err := a.getLocationJSON(ctx, req, &payload); err != nil {
		return proxyLocation{}, err
	}
	if payload.Status != "success" || strings.TrimSpace(payload.Province) == "" {
		if payload.Message == "" {
			payload.Message = "公网 IP 未返回省市"
		}
		return proxyLocation{}, fmt.Errorf("%s", payload.Message)
	}
	return proxyLocation{Province: payload.Province, City: payload.City, IP: payload.IP, Source: source}, nil
}

func (a *App) reverseGeocode(ctx context.Context, latitude, longitude float64) (proxyLocation, error) {
	endpoint, err := url.Parse(reverseGeocodeEndpoint)
	if err != nil {
		return proxyLocation{}, err
	}
	query := endpoint.Query()
	query.Set("format", "jsonv2")
	query.Set("addressdetails", "1")
	query.Set("accept-language", "zh-CN")
	query.Set("zoom", "10")
	query.Set("lat", strconv.FormatFloat(latitude, 'f', 2, 64))
	query.Set("lon", strconv.FormatFloat(longitude, 'f', 2, 64))
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return proxyLocation{}, err
	}
	req.Header.Set("User-Agent", "YYB-Go/1.0 location recommendation")
	var payload struct {
		Address struct {
			State        string `json:"state"`
			Province     string `json:"province"`
			City         string `json:"city"`
			Municipality string `json:"municipality"`
			Town         string `json:"town"`
			County       string `json:"county"`
		} `json:"address"`
	}
	if err := a.getLocationJSON(ctx, req, &payload); err != nil {
		return proxyLocation{}, fmt.Errorf("手机定位服务暂不可用，请手动选择")
	}
	province := firstLocationValue(payload.Address.State, payload.Address.Province, payload.Address.Municipality)
	city := firstLocationValue(payload.Address.City, payload.Address.Municipality, payload.Address.Town, payload.Address.County)
	if province == "" {
		return proxyLocation{}, fmt.Errorf("手机定位未返回省份")
	}
	return proxyLocation{Province: province, City: city, Source: "browser_geolocation"}, nil
}

func (a *App) getLocationJSON(ctx context.Context, req *http.Request, dst any) error {
	client := &http.Client{Timeout: a.cfg.RequestTimeout}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("定位服务返回 HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(dst); err != nil {
		return fmt.Errorf("无法解析定位服务响应")
	}
	return nil
}

func (a *App) matchProxyLocation(ctx context.Context, location *proxyLocation) error {
	provinces, err := a.fetchProxyAreas(ctx, ipzanProvinceAreasEndpoint)
	if err != nil {
		return err
	}
	province, ok := matchProxyArea(provinces, location.Province)
	if !ok {
		return fmt.Errorf("代理地区列表中没有 %s", location.Province)
	}
	location.Province = province.Name
	location.ProvinceCode = province.Code
	location.Matched = true
	if strings.TrimSpace(location.City) == "" {
		return nil
	}
	cities, err := a.fetchProxyAreas(ctx, ipzanCityAreasEndpoint+url.QueryEscape(province.Code))
	if err != nil {
		return err
	}
	if city, matched := matchProxyArea(cities, location.City); matched {
		location.City = city.Name
		location.CityCode = city.Code
	} else {
		location.City = ""
	}
	return nil
}

func matchProxyArea(areas []proxyArea, name string) (proxyArea, bool) {
	want := normalizeRegionName(name)
	for _, area := range areas {
		if normalizeRegionName(area.Name) == want {
			return area, true
		}
	}
	return proxyArea{}, false
}

func firstLocationValue(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
