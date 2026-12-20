package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuth(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"revision":2}`)
	mk := func(token string, at time.Time, b []byte) *http.Request {
		r := httptest.NewRequest("PUT", "http://x/v1/services", bytes.NewReader(b))
		Sign(token, r, b, at)
		return r
	}
	if err := Verify("secret", mk("secret", now, body), body, now.Add(10*time.Second)); err != nil {
		t.Fatalf("正确签名应通过：%v", err)
	}
	cases := map[string]error{
		"口令不对":  Verify("secret", mk("other", now, body), body, now),
		"请求体被改": Verify("secret", mk("secret", now, body), []byte(`{"revision":3}`), now),
		"过期":    Verify("secret", mk("secret", now, body), body, now.Add(2*time.Minute)),
		"没有签名":  Verify("secret", httptest.NewRequest("GET", "http://x/v1/state", nil), nil, now),
	}
	for what, err := range cases {
		if err == nil {
			t.Errorf("%s：应该被拒", what)
		}
	}
	// 路径也在签名里：拿 GET /v1/state 的签名去请求 /v1/ruleset 不行
	r := httptest.NewRequest("GET", "http://x/v1/state", nil)
	Sign("secret", r, nil, now)
	r2 := httptest.NewRequest("GET", "http://x/v1/ruleset", nil)
	r2.Header.Set("Authorization", r.Header.Get("Authorization"))
	if Verify("secret", r2, nil, now) == nil {
		t.Error("换路径应该被拒")
	}
}
