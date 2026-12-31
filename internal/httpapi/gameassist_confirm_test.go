package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yyb_go/internal/qr"
)

type gaTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f gaTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConfirmMultiAccountLinkGameAssistRefusalRetiresSessionAndIncludesCode(t *testing.T) {
	var upstreamCalls atomic.Int32
	rt := gaTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(`{"code":-107,"msg":"RC_NO_AUTH_ERR","userInfo":null,"extInfo":null}`)),
		}, nil
	})

	const sid = "ga-test-session-001"
	sess := &qr.Session{
		ID:            sid,
		Product:       "gameassist",
		AuthorizeCode: "synthetic-one-time-code",
		State:         "12.345678",
		ClientGUID:    "aaaaaaaa000040008000000000000001",
		CreatedAt:     time.Now(),
		HTTPClient:    &http.Client{Transport: rt, Timeout: 3 * time.Second},
	}
	login := &qrLoginSession{Session: sess, Client: qr.NewClientWithTransport(time.Second, rt)}
	app := &App{qrSessions: map[string]*qrLoginSession{sid: login}}

	for attempt := 1; attempt <= 2; attempt++ {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/account-link/tok/qr/"+sid+"/confirm", strings.NewReader("{}"))
		app.confirmMultiAccountLinkQR(w, r, "tok", login)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("attempt %d status = %d, body=%s", attempt, w.Code, w.Body.String())
		}
		var body struct {
			Msg  string `json:"msg"`
			Data struct {
				UpstreamHTTPStatus int  `json:"upstream_http_status"`
				UpstreamCode       int  `json:"upstream_code"`
				Retryable          bool `json:"retryable"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.Msg, "code=-107") || body.Data.UpstreamCode != -107 || body.Data.UpstreamHTTPStatus != 403 || body.Data.Retryable {
			t.Fatalf("unexpected refusal envelope: %+v", body)
		}
		if strings.Contains(w.Body.String(), "synthetic-one-time-code") {
			t.Fatal("response leaked OAuth code")
		}
	}

	if login.callbackRejected != true {
		t.Fatal("terminal multi-link callback failure did not mark session callbackRejected")
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("one-time OAuth code replayed: upstream exchange calls = %d, want 1", got)
	}
}
