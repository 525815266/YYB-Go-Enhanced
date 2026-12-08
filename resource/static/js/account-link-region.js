window.AccountLinkRegion = {
  async init(api, startAuthorization, regionRequired) {
    const $ = id => document.getElementById(id);
    const province = $('linkProvince');
    const city = $('linkCity');
    const status = $('linkRegionStatus');
    const apply = $('linkRegionApply');
    const skip = $('linkRegionSkip');
    const locate = $('linkRegionLocate');
    let cityRequest = 0;
    let recommendationRequest = 0;
    let busy = false;

    function fill(select, label, areas, selected = '') {
      select.replaceChildren(new Option(label, ''), ...areas.map(({name, code}) => new Option(name, code)));
      if (areas.some(area => area.code === selected)) select.value = selected;
    }

    function updateButtons() {
      apply.disabled = busy || !province.value || !city.value;
      skip.disabled = busy;
    }

    async function loadCities(selected) {
      const request = ++cityRequest;
      const code = province.value;
      fill(city, code ? '正在读取城市' : '请先选择省份', []);
      updateButtons();
      if (!code) return;
      try {
        const areas = await api(`/regions?province=${encodeURIComponent(code)}`);
        if (request === cityRequest) fill(city, '选择城市', areas, selected);
      } catch (error) {
        if (request === cityRequest) {
          fill(city, '城市读取失败', []);
          status.textContent = error.message;
        }
      } finally {
        updateButtons();
      }
    }

    async function start(region) {
      ++recommendationRequest;
      busy = true;
      updateButtons();
      try {
        await startAuthorization(region);
      } finally {
        busy = false;
        updateButtons();
      }
    }

    async function recommend(coordinates, request, source) {
      try {
        const suggested = await api('/regions', {method: 'POST', body: JSON.stringify(coordinates)});
        if (request !== recommendationRequest) return;
        if (!Array.from(province.options).some(option => option.value === suggested.province_code)) {
          status.textContent = '定位结果无法匹配省市，请手动选择。';
          return;
        }
        province.value = suggested.province_code;
        await loadCities(suggested.city_code);
        if (request !== recommendationRequest) return;
        status.textContent = city.value
          ? `${source}推荐 ${suggested.province} · ${suggested.city}，可手动修正。`
          : `${source}仅匹配到 ${suggested.province}，请选择城市。`;
      } catch {
        if (request === recommendationRequest) status.textContent = `${source}无法推荐城市，请手动选择。`;
      }
    }

    fill(province, '选择省份', []);
    fill(city, '请先选择省份', []);
    province.onchange = () => {
      ++recommendationRequest;
      status.textContent = '请确认省市后生成二维码。';
      loadCities();
    };
    city.onchange = () => { ++recommendationRequest; updateButtons(); };
    apply.onclick = () => start({province_code: province.value, city_code: city.value});
    skip.hidden = regionRequired;
    skip.onclick = () => start(null);
    locate.onclick = () => {
      const request = ++recommendationRequest;
      if (!window.isSecureContext || !navigator.geolocation) {
        status.textContent = '手机定位需要在支持定位的浏览器中通过 HTTPS 访问，请手动选择城市。';
        return;
      }
      locate.disabled = true;
      status.textContent = '正在获取设备位置…';
      navigator.geolocation.getCurrentPosition(async ({coords}) => {
        try {
          if (request === recommendationRequest) {
            await recommend({latitude: Number(coords.latitude.toFixed(2)), longitude: Number(coords.longitude.toFixed(2))}, request, '手机定位');
          }
        } finally {
          locate.disabled = false;
        }
      }, () => {
        if (request === recommendationRequest) status.textContent = '未获取到设备位置，请手动选择城市。';
        locate.disabled = false;
      }, {timeout: 8000, maximumAge: 300000});
    };
    $('linkRegion').classList.remove('hidden');

    const request = ++recommendationRequest;
    try {
      fill(province, '选择省份', await api('/regions'));
      locate.disabled = false;
      if (request === recommendationRequest) await recommend({}, request, '公网 IP');
    } catch (error) {
      status.textContent = `${error.message}。请刷新页面重试。`;
    }
  },
};
