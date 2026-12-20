package qr

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// resolveGameAssistDevice 为手游助手扫码会话分配或复用设备标识（guid + qimei36），
// 并在订阅通道拉起常驻守护连接。
func resolveGameAssistDevice(ctx context.Context, boundGUID, boundQimei string, opts appstoreDialOptions, ensureRegistered, offline bool) (appstoreDevice, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	guid := ""
	if strings.TrimSpace(boundGUID) != "" {
		normalized, err := normalizeAppstoreGUID(boundGUID)
		if err != nil {
			return appstoreDevice{}, err
		}
		guid = normalized
	} else {
		generated, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		guid = generated
	}
	qimei36 := normalizeAppstoreQimei36(boundQimei)
	if qimei36 == "" {
		generated, err := randomHex(18)
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 qimei36 失败: %w", err)
		}
		qimei36 = generated
	}
	if ensureRegistered && !offline {
		if opts.Timeout <= 0 {
			opts.Timeout = appstoreRegisterTimeout
		}
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			if err := ctx.Err(); err != nil {
				return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", err)
			}
			if err := registerSyzsGUIDFn(ctx, guid, qimei36, opts); err == nil {
				return appstoreDevice{GUID: guid, Qimei36: qimei36}, nil
			} else {
				lastErr = err
			}
			if attempt == 0 {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", ctx.Err())
				}
			}
		}
		return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", lastErr)
	}
	return appstoreDevice{GUID: guid, Qimei36: qimei36}, nil
}
