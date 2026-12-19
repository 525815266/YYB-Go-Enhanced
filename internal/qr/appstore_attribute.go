package qr

import (
	"encoding/json"
	"time"
)

// 应用宝订阅通道属性帧使用的官方客户端版本与设备画像
// （与 fushentaishi 上应用宝 5.10.8300.6980 / main 5.10.83.10 的 env_info 对齐）。
const (
	appstoreEnvInstallTime = 1797606535
)

// appstoreAttributePayload 构造应用宝订阅通道的设备属性上报帧。
func appstoreAttributePayload(guid, qimei string, now time.Time) string {
	_ = now
	payload := map[string]any{
		"attr": map[string]any{
			"env_info": map[string]any{
				"abox_version":             "5.10.1399.1196",
				"androws_version":          "5.10.8300.6980",
				"architecture":             "x64",
				"architecture_machine":     "x64",
				"client_type":              0,
				"cpu_core_number":          28,
				"cpu_model":                "Intel(R) Core(TM) i7-14700",
				"cpu_vendor":               "Intel",
				"directx_version":          "",
				"graphics_model":           "",
				"graphics_vendor":          "UNKNOWN",
				"guid":                     guid,
				"hyperv_env_state":         1,
				"hyperv_fix_reboot_state":  -2,
				"hyperv_state":             1,
				"image_version":            "5.10.8300.3027",
				"is_auto_pre_download":     1,
				"is_open_market":           1,
				"is_support_hyperv":        1,
				"locale":                   "zh-CN",
				"login_openid":             "",
				"login_type":               "",
				"main_version":             "5.10.83.10",
				"max_disk_size":            int64(307578544128),
				"media_channel":            "2100100012",
				"oem_type":                 0,
				"physical_cpu_core_number": 20,
				"physical_memory":          32,
				"qimei":                    qimei,
				"region":                   "CN",
				"system_version":           "10.0.26300",
				"vt_state":                 1,
				"yyb_install_time":         appstoreEnvInstallTime,
				"yyb_open_time":            0,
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
