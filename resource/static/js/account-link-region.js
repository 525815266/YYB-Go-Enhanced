window.AccountLinkRegion = {
  async init(api, startAuthorization) {
    const $ = id => document.getElementById(id);
    const province = $('linkProvince');
    const city = $('linkCity');
    const status = $('linkRegionStatus');
    const apply = $('linkRegionApply');
    const skip = $('linkRegionSkip');
    let cityRequest = 0;
    let manual = false;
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
      manual = true;
      busy = true;
      updateButtons();
      try {
        await startAuthorization(region);
      } finally {
        busy = false;
        updateButtons();
      }
    }

    fill(province, '选择省份', []);
    fill(city, '请先选择省份', []);
    province.onchange = () => {
      manual = true;
      status.textContent = '请确认省市后生成二维码。';
      loadCities();
    };
    city.onchange = updateButtons;
    apply.onclick = () => start({province_code: province.value, city_code: city.value});
    skip.onclick = () => start(null);
    $('linkRegion').classList.remove('hidden');

    const recommendation = api('/regions', {method: 'POST', body: '{}'}).catch(() => null);
    try {
      fill(province, '选择省份', await api('/regions'));
      const suggested = await recommendation;
      if (manual) return;
      if (suggested && Array.from(province.options).some(option => option.value === suggested.province_code)) {
        province.value = suggested.province_code;
        status.textContent = `公网 IP 推荐 ${[suggested.province, suggested.city].filter(Boolean).join(' · ')}，可手动修正。`;
        await loadCities(suggested.city_code);
      } else {
        status.textContent = '当前网络无法推荐城市，请手动选择。';
      }
    } catch (error) {
      status.textContent = `${error.message}。可使用原连接设置，或刷新后重试。`;
    }
  },
};
