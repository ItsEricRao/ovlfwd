package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// API 走公网明文 HTTP，所以不直接传口令：每个请求用口令对"方法、路径、时间戳、请求体摘要"做 HMAC-SHA256，
// 服务端核对签名，并拒绝时间差超过 maxSkew 的请求。截获的请求在 maxSkew 内重放也只会得到同样的结果
// （写入同一版本会因版本号不更新而被拒）。
const maxSkew = 60 * time.Second

func authMAC(token, method, path string, ts int64, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, []byte(token))
	fmt.Fprintf(m, "%s\n%s\n%d\n%x", method, path, ts, sum)
	return hex.EncodeToString(m.Sum(nil))
}

func Sign(token string, req *http.Request, body []byte, now time.Time) {
	ts := now.Unix()
	req.Header.Set("Authorization", fmt.Sprintf("OVL1 %d %s", ts, authMAC(token, req.Method, req.URL.Path, ts, body)))
}

func Verify(token string, r *http.Request, body []byte, now time.Time) error {
	f := strings.Fields(r.Header.Get("Authorization"))
	if len(f) != 3 || f[0] != "OVL1" {
		return fmt.Errorf("缺少签名")
	}
	ts, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return fmt.Errorf("时间戳不对")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > maxSkew || d < -maxSkew {
		return fmt.Errorf("时间差 %v 超过 %v（检查两边的时钟）", d.Round(time.Second), maxSkew)
	}
	want := authMAC(token, r.Method, r.URL.Path, ts, body)
	if !hmac.Equal([]byte(want), []byte(f[2])) {
		return fmt.Errorf("签名不对")
	}
	return nil
}
