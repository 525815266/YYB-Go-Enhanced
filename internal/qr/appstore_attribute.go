package qr

import (
	"encoding/json"
	"time"
)

// appstoreAttributePayload 构造应用宝订阅通道的设备属性上报帧。
func appstoreAttributePayload(guid, qimei string, now time.Time) string {
	ts := now.Unix()
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	payload := map[string]any{
		"attr": map[string]any{
			"env_info": map[string]any{
				"abox_version":             "5.10.1399.1196",
				"androws_version":          "5.10.7600.6722",
				"architecture":             "x64",
				"architecture_machine":     "x64",
				"client_type":              0,
				"cpu_core_number":          8,
				"cpu_model":                "Intel(R) Core(TM) i7 CPU",
				"cpu_vendor":               "GenuineIntel",
				"directx_version":          "",
				"graphics_model":           "",
				"graphics_vendor":          "",
				"guid":                     guid,
				"hyperv_env_state":         0,
				"hyperv_fix_reboot_state":  -2,
				"hyperv_state":             0,
				"image_version":            "5.10.7600.2878",
				"is_auto_pre_download":     1,
				"is_open_market":           1,
				"is_support_hyperv":        1,
				"locale":                   "zh-CN",
				"login_openid":             "",
				"login_type":               "",
				"main_version":             "5.10.76.60",
				"max_disk_size":            0,
				"media_channel":            "2100100012",
				"oem_type":                 0,
				"physical_cpu_core_number": 8,
				"physical_memory":          16,
				"qimei":                    qimei,
				"region":                   "CN",
				"system_version":           "10.0.26300",
				"vt_state":                 1,
				"yyb_install_time":         ts,
				"yyb_open_time":            ts,
			},
			"ext_info":            map[string]any{"cmd_attr": `{"window_status":"1"}`},
			"installed_game_list": []any{},
			"running_game_list":   []any{},
		},
		"guid": guid,
		"type": 5,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(data)
}
