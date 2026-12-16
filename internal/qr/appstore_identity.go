package qr

import (
	"os"
	"strings"
)

// defaultAppstoreQimei36 为应用宝渠道默认设备标识，可通过 YYB_APPSTORE_QIMEI36 覆盖。
const defaultAppstoreQimei36 = "40c13e04ccc4ffd286e095a9300015718618"

// RealAppstoreQimei36 返回应用宝渠道统一使用的设备 qimei36。
func RealAppstoreQimei36() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("YYB_APPSTORE_QIMEI36"))); v != "" {
		return v
	}
	return defaultAppstoreQimei36
}

// realAppstoreQimei36 是包内使用的别名。
func realAppstoreQimei36() string { return RealAppstoreQimei36() }
