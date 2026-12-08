package httpapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"yyb_go/internal/qr"
	"yyb_go/internal/store"
)

type linkScanRegion struct {
	ProvinceCode string `json:"province_code"`
	CityCode     string `json:"city_code"`
}

func (a *App) accountLinkRegionalProfile(ctx context.Context, link *store.AccountLink) (int64, bool) {
	if link.ScanProxyProfileID != nil {
		id := *link.ScanProxyProfileID
		return id, a.isRegionalScanProfile(ctx, id)
	}
	setting, err := a.db.GetAccountProxySetting(ctx, link.AccountID)
	if err != nil || setting.Mode != "api" || setting.ProviderProfileID == nil {
		return 0, false
	}
	id := *setting.ProviderProfileID
	return id, a.isRegionalScanProfile(ctx, id)
}

func (a *App) isRegionalScanProfile(ctx context.Context, id int64) bool {
	profile, err := a.db.GetProxyProviderProfile(ctx, id)
	return err == nil && (profile.Provider == "ipzan" || profile.Provider == "juliang")
}

func validScanAreaCode(code string) bool {
	return len(code) == 6 && digitsOnly(code)
}

func (a *App) handleAccountLinkRegions(w http.ResponseWriter, r *http.Request, link *store.AccountLink) {
	if _, ok := a.accountLinkRegionalProfile(r.Context(), link); !ok {
		writeError(w, http.StatusNotFound, "发起账号未启用地区代理")
		return
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var body proxyLocationIn
		if err := decodeOptionalJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "定位请求格式错误")
			return
		}
		if body.Latitude == nil && body.Longitude == nil && publicLocationIP(r) == "" {
			writeError(w, http.StatusBadGateway, "当前网络无法推荐城市，可使用手机定位或手动选择")
			return
		}
		location, err := a.lookupProxyLocation(r.Context(), r, body)
		if err == nil {
			err = a.matchProxyLocation(r.Context(), &location)
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, "无法从当前网络推荐地区，请手动选择")
			return
		}
		location.IP = ""
		writeJSON(w, http.StatusOK, location)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	endpoint := ipzanProvinceAreasEndpoint
	if code := r.URL.Query().Get("province"); code != "" {
		if !validScanAreaCode(code) {
			writeError(w, http.StatusBadRequest, "无效的省份编码")
			return
		}
		endpoint = ipzanCityAreasEndpoint + url.QueryEscape(code)
	}
	areas, err := a.fetchProxyAreas(r.Context(), endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, "读取地区失败，请重试")
		return
	}
	writeJSON(w, http.StatusOK, areas)
}

func (a *App) resolveLinkScanRegion(ctx context.Context, region linkScanRegion) (accountProxyIn, error) {
	if !validScanAreaCode(region.ProvinceCode) || !validScanAreaCode(region.CityCode) {
		return accountProxyIn{}, fmt.Errorf("请选择有效的省份和城市")
	}
	provinces, err := a.fetchProxyAreas(ctx, ipzanProvinceAreasEndpoint)
	if err != nil {
		return accountProxyIn{}, fmt.Errorf("无法校验省份，请重试")
	}
	for _, province := range provinces {
		if province.Code != region.ProvinceCode {
			continue
		}
		cities, err := a.fetchProxyAreas(ctx, ipzanCityAreasEndpoint+url.QueryEscape(province.Code))
		if err != nil {
			return accountProxyIn{}, fmt.Errorf("无法校验城市，请重试")
		}
		for _, city := range cities {
			if city.Code == region.CityCode {
				return accountProxyIn{RegionCode: city.Code, RegionProvince: province.Name, RegionCity: city.Name}, nil
			}
		}
	}
	return accountProxyIn{}, fmt.Errorf("省市组合无效，请重新选择")
}

func (a *App) accountLinkQRClient(ctx context.Context, link *store.AccountLink, region *linkScanRegion) (*qr.Client, int, error) {
	if region == nil {
		if link.ScanProxyProfileID != nil {
			return nil, http.StatusUnprocessableEntity, fmt.Errorf("请选择扫码代理的省份和城市")
		}
		proxyValue, fallbackDirect, err := a.resolveAccountProxy(ctx, link.AccountID)
		if err != nil {
			return nil, http.StatusBadGateway, fmt.Errorf("解析账号代理失败：%w", err)
		}
		if proxyValue == "" {
			return a.qr, 0, nil
		}
		client, err := qr.NewClientWithProxy(a.cfg.RequestTimeout, proxyValue, fallbackDirect)
		return client, http.StatusBadGateway, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout+35*time.Second)
	defer cancel()
	id, ok := a.accountLinkRegionalProfile(ctx, link)
	if !ok {
		return nil, http.StatusConflict, fmt.Errorf("扫码代理配置档已不可用，请联系发起人重新生成链接")
	}
	selected, err := a.resolveLinkScanRegion(ctx, *region)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	selected.ProviderProfileID = &id
	_, spec, err := a.normalizeAccountProxyInput(ctx, selected)
	if err != nil || spec.Mode != "api" {
		return nil, http.StatusBadGateway, fmt.Errorf("地区代理配置不可用，请联系发起方")
	}
	client, resolved, err := a.qrClientForSpec(ctx, spec)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("地区代理提取失败，可重试或改选城市")
	}
	if err := a.verifyRegionalScanExit(ctx, resolved, selected); err != nil {
		return nil, http.StatusBadGateway, err
	}
	return client, 0, nil
}

func (a *App) verifyRegionalScanExit(ctx context.Context, proxy string, region accountProxyIn) error {
	probe, err := a.probeProxyExit(ctx, proxy)
	if err != nil {
		return fmt.Errorf("无法确认代理出口城市，请重试或改选城市")
	}
	// The exit probe can return English names. Match the same IP using the
	// Chinese labels used by the province/city selector before rejecting it.
	if !regionalScanExitMatches(probe, region) {
		if ip := net.ParseIP(probe.IP); ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			if location, err := a.lookupPublicIP(ctx, ip.String(), "proxy_exit"); err == nil {
				probe.Region, probe.City = location.Province, location.City
			}
		}
	}
	if !regionalScanExitMatches(probe, region) {
		return fmt.Errorf("代理出口与所选地区不符，请重试或改选城市")
	}
	return nil
}

func regionalScanExitMatches(probe proxyExitProbe, region accountProxyIn) bool {
	return region.RegionCity != "" && normalizeRegionName(probe.City) == normalizeRegionName(region.RegionCity) &&
		(region.RegionProvince == "" || normalizeRegionName(probe.Region) == normalizeRegionName(region.RegionProvince))
}
