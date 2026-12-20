package gameassist

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestExchangeCodeWithDeviceSendsDeviceCookies(t *testing.T) {
	var gotCookies map[string]string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotCookies = map[string]string{}
		for _, c := range r.Cookies() {
			gotCookies[c.Name] = c.Value
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"openId":"synthetic","accessToken":"synthetic"}`))}, nil
	})}
	const (
		syntheticGUID  = "aaaaaaaa000040008000000000000001"
		syntheticQimei = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	if _, err := ExchangeCodeWithDevice(context.Background(), client, "code", "12.34",
		syntheticGUID, syntheticQimei); err != nil {
		t.Fatal(err)
	}
	if gotCookies["guid"] != syntheticGUID ||
		gotCookies["qimei36"] != syntheticQimei {
		t.Fatalf("device cookies missing: %v", gotCookies)
	}
}

func TestExchangeCodeHTTPErrorCarriesGatewayCode(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"code":-107,"msg":"RC_NO_AUTH_ERR","userInfo":null,"extInfo":null}`))}, nil
	})}
	_, err := ExchangeCodeWithDevice(context.Background(), client, "code", "12.34", "guid", "qimei")
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "code=-107") {
		t.Fatalf("unexpected error: %v", err)
	}
}
