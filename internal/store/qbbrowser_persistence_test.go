package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
	"yyb_go/internal/qbbrowser"
)

func TestQQNativeCredentialsSurviveDatabaseReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qq.db")
	ctx := context.Background()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(time.Hour).Unix()
	qb := qbbrowser.Credentials{OpenID: "synthetic", UnionID: "synthetic-union", QBAccessToken: "synthetic-access", WXRefreshToken: "synthetic-refresh"}
	status := "alive"
	acc, err := db.UpsertAccount(ctx, qb.Identity(), "synthetic-buffer", nil, nil, nil, map[string]any{"unionid": qb.UnionID}, map[string]any{"provider": "qbbrowser", "qbbrowser": qb, "expires_at": expiry, "expires_in": 7200, "expiry_source": "upstream", "refresh_token_observed_at": time.Now().Add(-26 * 24 * time.Hour).Unix()}, &status)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	saved, err := db.GetAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(saved.Credentials["qbbrowser"])
	var got qbbrowser.Credentials
	if err := json.Unmarshal(raw, &got); err != nil || got != qb {
		t.Fatal("native tokens or union identity lost on SQLite reopen")
	}
	p := saved.Public()
	if p.OpenID != qb.Identity() || p.ChannelOpenID != qb.OpenID {
		t.Fatal("public account must separate the YYB reference from the QQ Browser OpenID")
	}
	if p.CredentialExpiresAt == nil || *p.CredentialExpiresAt != expiry || p.CredentialExpiresIn != 7200 || p.RefreshTokenObservedAt != nil || p.RescanRecommended {
		t.Fatal("upstream lifetime lost or unverified 30-day lifetime applied")
	}
}

func TestQQBrowserChannelOpenID(t *testing.T) {
	for _, tc := range []struct {
		name, ref string
		qb        any
		want      string
	}{
		{"bridge with OpenID", "qbbrowser:demo", qbbrowser.Credentials{OpenID: "demo", UserID: "device"}, "demo"},
		{"machine only", "qbbrowser:device", qbbrowser.Credentials{UserID: "device"}, ""},
		{"cleared credentials", "qbbrowser:demo", nil, ""},
		{"different identity", "qbbrowser:demo", qbbrowser.Credentials{OpenID: "other"}, ""},
		{"different channel", "demo", qbbrowser.Credentials{OpenID: "demo"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := WechatAccount{OpenID: tc.ref, Credentials: map[string]any{"qbbrowser": tc.qb}}
			data, err := json.Marshal(account.Public())
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			id, present := fields["channel_openid"]
			if fields["openid"] != tc.ref || present != (tc.want != "") || present && id != tc.want {
				t.Fatalf("unexpected account reference or channel OpenID: %s", data)
			}
		})
	}
}

func TestQQBrowserPushCannotEraseStandaloneRefreshChain(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	status := "alive"
	qb := qbbrowser.Credentials{OpenID: "synthetic", QBAccessToken: "access", WXRefreshToken: "refresh", UnionID: "union"}
	original := map[string]any{"provider": "qbbrowser", "qbbrowser": qb, "expires_at": 123, "expires_in": 7200}
	acc, err := db.UpsertAccount(ctx, qb.Identity(), "native-buffer", nil, nil, nil, map[string]any{"unionid": qb.UnionID}, original, &status)
	if err != nil {
		t.Fatal(err)
	}
	bridge := qb
	bridge.WXRefreshToken = ""
	bridge.UserID = "native-machine"
	if _, err := db.UpsertAccount(ctx, qb.Identity(), "bridge-buffer", nil, nil, nil, nil, map[string]any{"provider": "qbbrowser", "qbbrowser": bridge}, &status); !errors.Is(err, ErrQQBrowserBridgeDowngrade) {
		t.Fatal("browser push erased independent authorization")
	}
	saved, _ := db.GetAccount(ctx, acc.ID)
	if saved.LoginBuffer != "native-buffer" || saved.UserInfo["unionid"] != qb.UnionID {
		t.Fatal("rejected push changed persisted state")
	}
	qb.QBAccessToken = "new-access"
	if _, err := db.UpsertAccount(ctx, qb.Identity(), "rescanned-buffer", nil, nil, nil, nil, map[string]any{"provider": "qbbrowser", "qbbrowser": qb}, &status); err != nil {
		t.Fatal("new independent scan blocked")
	}
}
