package protocol

import "testing"

func TestH5A8KeyFullURLValidation(t *testing.T) {
	const callback = "http://example.com/oauth?tenant=one"
	const params = "&code=issued&state=expected"
	const authorize = "https://open.weixin.qq.com/connect/oauth2/authorize?state=expected"
	for _, tc := range []struct {
		name, resolved, callback string
		ok                       bool
	}{
		{"configured HTTP callback", callback + params, callback, true},
		{"HTTPS callback unchanged", "https://example.com/oauth?tenant=one" + params, "https://example.com/oauth?tenant=one", true},
		{"official authorization page", authorize, callback, true},
		{"authorization page downgrade", "http://open.weixin.qq.com/connect/oauth2/authorize?state=expected", callback, false},
		{"wrong authorization state", authorize + "&state=other", callback, false},
		{"callback downgrade", callback + params, "https://example.com/oauth?tenant=one", false},
		{"wrong callback host", "http://other.example/oauth?tenant=one" + params, callback, false},
		{"wrong callback path", "http://example.com/other?tenant=one" + params, callback, false},
		{"wrong callback state", callback + "&code=issued&state=other", callback, false},
		{"duplicate callback code", callback + params + "&code=other", callback, false},
		{"changed callback query", "http://example.com/oauth?tenant=two" + params, callback, false},
		{"callback fragment", callback + params + "#unexpected", callback, false},
		{"callback user info", "http://user@example.com/oauth?tenant=one" + params, callback, false},
		{"unsupported callback scheme", "ftp://example.com/oauth?tenant=one" + params, "ftp://example.com/oauth?tenant=one", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := append(pbLen(1, pbVar(1, 0)), pbLen(2, []byte(tc.resolved))...)
			full, err := h5A8KeyFullURL(reply, "expected", tc.callback)
			if tc.ok {
				if err != nil || full != tc.resolved {
					t.Fatalf("expected validated URL, got %q, err=%v", full, err)
				}
			} else if err == nil || full != "" {
				t.Fatalf("expected rejected URL, got %q, err=%v", full, err)
			}
		})
	}
}
